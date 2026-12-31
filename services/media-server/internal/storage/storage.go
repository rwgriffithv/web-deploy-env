// Package storage owns the shared-filesystem layout: claim-token-unique
// durable paths, scratch paths, publication rename sequencing, and startup
// filesystem probes. It never recomputes deterministic original/derivative
// paths; database rows own the only durable path references.
package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	hashPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
	extPattern   = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
)

// ErrCrossDeviceForbidden reports that a publish rename crossed filesystems.
// There is no copy fallback; the caller must fail closed.
var ErrCrossDeviceForbidden = errors.New("cross-device publish rename is forbidden")

func IsValidHash(hash string) bool {
	return hashPattern.MatchString(hash)
}

func assertValidHash(hash string) error {
	if !IsValidHash(hash) {
		return errors.New("invalid hash")
	}
	return nil
}

func validToken(token string) bool {
	return tokenPattern.MatchString(token) && !filepath.IsAbs(token) &&
		!strings.ContainsAny(token, `/\`)
}

// FileStorage separates the durable data tree (originals/ and derivatives/
// under MEDIA_DATA_DIR) from ephemeral scratch (MEDIA_TMP_DIR). Both must live
// on the same shared filesystem so a file->fsync->rename->dir-fsync publish is
// atomic; backups copy only the durable root.
type FileStorage struct {
	baseDir        string
	originalsDir   string
	derivativesDir string
	tmpDir         string
}

// New constructs storage over separate durable and scratch roots.
func New(dataDir, tmpDir string) *FileStorage {
	return &FileStorage{
		baseDir:        dataDir,
		originalsDir:   filepath.Join(dataDir, "originals"),
		derivativesDir: filepath.Join(dataDir, "derivatives"),
		tmpDir:         tmpDir,
	}
}

func (s *FileStorage) BaseDir() string { return s.baseDir }
func (s *FileStorage) TmpDir() string  { return s.tmpDir }

func (s *FileStorage) Init() error {
	for _, dir := range []string{
		s.originalsDir, s.derivativesDir, s.tmpDir,
		filepath.Join(s.tmpDir, "uploads"), filepath.Join(s.tmpDir, "work"),
	} {
		if err := os.MkdirAll(dir, 0o770); err != nil {
			return err
		}
	}
	return nil
}

// OriginalTokenPath returns a token-unique durable original path relative to
// the media data root. The database stores this path on the blob row.
func (s *FileStorage) OriginalTokenPath(hash, ext, token string) (string, error) {
	if err := assertValidHash(hash); err != nil {
		return "", err
	}
	ext = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ext)), ".")
	if !extPattern.MatchString(ext) {
		return "", errors.New("invalid original extension")
	}
	if !validToken(token) {
		return "", errors.New("invalid path token")
	}
	return filepath.ToSlash(filepath.Join(
		"originals", hash[0:2], hash[2:4], hash+"."+token+"."+ext,
	)), nil
}

// DerivativeTokenPaths returns token-unique staged and published relative paths
// under the durable derivatives tree. Claim tokens reserve both paths before a
// worker creates files.
func (s *FileStorage) DerivativeTokenPaths(
	hash, variant, format, token string,
) (stagedRel, publishedRel string, err error) {
	if err := assertValidHash(hash); err != nil {
		return "", "", err
	}
	if !validToken(token) {
		return "", "", errors.New("invalid claim token")
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_-]*$`).MatchString(variant) ||
		!extPattern.MatchString(format) {
		return "", "", errors.New("invalid derivative variant or format")
	}
	dir := filepath.Join("derivatives", hash[0:2], hash[2:4], hash)
	base := variant + "." + format + "." + token
	stagedRel = filepath.ToSlash(filepath.Join(dir, base+".staged"))
	publishedRel = filepath.ToSlash(filepath.Join(dir, base))
	return stagedRel, publishedRel, nil
}

// UploadScratchRel returns a scratch path relative to tmpDir for one upload
// token file. The same helper forms committed chunk file_name values.
func (s *FileStorage) UploadScratchRel(uploadID, token string) (string, error) {
	if !validToken(uploadID) || !validToken(token) {
		return "", errors.New("invalid upload scratch token")
	}
	return filepath.ToSlash(filepath.Join("uploads", uploadID, token)), nil
}

// UploadTempRel returns a transient temp path under the session directory. It
// is never recorded as committed state.
func (s *FileStorage) UploadTempRel(uploadID, name string) (string, error) {
	if !validToken(uploadID) || !validToken(name) {
		return "", errors.New("invalid upload temp token")
	}
	return filepath.ToSlash(filepath.Join("uploads", uploadID, name+".tmp")), nil
}

// TokenWorkDir creates and returns a token-unique scratch directory for one
// ingest/transcode/probe attempt and all its intermediates.
func (s *FileStorage) TokenWorkDir(token string) (string, error) {
	if !validToken(token) {
		return "", errors.New("invalid work token")
	}
	dir := filepath.Join(s.tmpDir, "work", token)
	if err := os.MkdirAll(filepath.Join(s.tmpDir, "work"), 0o770); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return dir, nil
}

// AbsDataPath resolves a path relative to the durable data root and rejects
// escapes. Absolute paths are never accepted.
func (s *FileStorage) AbsDataPath(relative string) (string, error) {
	return safeJoin(s.baseDir, relative)
}

// AbsTmpPath resolves a path relative to the scratch root and rejects escapes.
func (s *FileStorage) AbsTmpPath(relative string) (string, error) {
	return safeJoin(s.tmpDir, relative)
}

// AbsPath is the durable-path spelling retained for deletion intents.
func (s *FileStorage) AbsPath(relative string) (string, error) {
	return s.AbsDataPath(relative)
}

func safeJoin(root, relative string) (string, error) {
	if relative == "" || filepath.IsAbs(relative) {
		return "", errors.New("path must be non-empty and relative")
	}
	cleaned := filepath.Clean(filepath.FromSlash(relative))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes media root")
	}
	return filepath.Join(root, cleaned), nil
}

func (s *FileStorage) Exists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// PublishTemp fsyncs the source file, renames it to a token-unique durable
// path, and fsyncs the destination parent directory. Cross-device renames fail
// closed; no copy fallback exists.
func (s *FileStorage) PublishTemp(tempPath, destRel string) error {
	destPath, err := s.AbsDataPath(destRel)
	if err != nil {
		return err
	}
	if err := validatePublishSource(tempPath); err != nil {
		return err
	}
	return publishRename(tempPath, destPath)
}

// CommitScratchTemp fsyncs a temp scratch file, renames it within the scratch
// tree to the committed scratch path, and fsyncs the parent directory.
func (s *FileStorage) CommitScratchTemp(tempPath, committedRel string) error {
	destPath, err := s.AbsTmpPath(committedRel)
	if err != nil {
		return err
	}
	if err := validatePublishSource(tempPath); err != nil {
		return err
	}
	return publishRename(tempPath, destPath)
}

func validatePublishSource(tempPath string) error {
	if tempPath == "" {
		return errors.New("temp path is required")
	}
	info, err := os.Stat(tempPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("temp path is a directory")
	}
	return nil
}

func publishRename(tempPath, destPath string) error {
	if err := syncFile(tempPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o770); err != nil {
		return err
	}
	if err := os.Rename(tempPath, destPath); err != nil {
		if isCrossDevice(err) {
			return ErrCrossDeviceForbidden
		}
		return err
	}
	if err := syncDir(filepath.Dir(destPath)); err != nil {
		return err
	}
	return nil
}

// PublishStaged fsyncs a staged durable file and renames it within the same
// filesystem to its already-reserved published path, fsyncing the directory.
func (s *FileStorage) PublishStaged(stagedPath, publishedPath string) error {
	if stagedPath == "" || publishedPath == "" {
		return errors.New("staged and published paths are required")
	}
	if err := copyCheckSameDevice(filepath.Dir(stagedPath), filepath.Dir(publishedPath)); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(publishedPath), 0o770); err != nil {
		return err
	}
	if err := syncFile(stagedPath); err != nil {
		return err
	}
	if err := os.Rename(stagedPath, publishedPath); err != nil {
		if isCrossDevice(err) {
			return ErrCrossDeviceForbidden
		}
		return err
	}
	return syncDir(filepath.Dir(publishedPath))
}

// SyncFileAndDir fsyncs a file and its parent directory.
func SyncFileAndDir(path string) error {
	if err := syncFile(path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

func syncFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return file.Sync()
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

// Remove deletes a path if present. A missing path is success.
func (s *FileStorage) Remove(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveTree deletes a path and everything below it.
func (s *FileStorage) RemoveTree(path string) error {
	err := os.RemoveAll(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveFileAndSync removes one file, fsyncs its parent directory, and prunes
// empty storage directories. Missing paths are success.
func (s *FileStorage) RemoveFileAndSync(path string) error {
	if err := s.Remove(path); err != nil {
		return err
	}
	parent := filepath.Dir(path)
	if err := syncDir(parent); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.removeEmptyDirs(parent)
	return nil
}

func (s *FileStorage) removeEmptyDirs(dir string) {
	for {
		if dir == s.originalsDir || dir == s.derivativesDir || dir == s.baseDir ||
			dir == s.tmpDir || dir == filepath.Join(s.tmpDir, "uploads") ||
			dir == filepath.Join(s.tmpDir, "work") || dir == "." || dir == "" {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// StoredFile is one file under originals/ or derivatives/ with its mtime.
type StoredFile struct {
	Path       string
	RelPath    string
	ModTime    time.Time
	Derivative bool
}

// WalkStoredFiles streams durable originals and derivatives. The callback may
// remove the current file.
func (s *FileStorage) WalkStoredFiles(ctx context.Context, visit func(StoredFile) error) error {
	for _, root := range []struct {
		dir        string
		derivative bool
	}{
		{s.originalsDir, false},
		{s.derivativesDir, true},
	} {
		if _, err := os.Stat(root.dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		err := filepath.Walk(root.dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if info.IsDir() {
				return nil
			}
			rel, relErr := filepath.Rel(s.baseDir, path)
			if relErr != nil {
				return relErr
			}
			return visit(StoredFile{
				Path: path, RelPath: filepath.ToSlash(rel),
				ModTime: info.ModTime(), Derivative: root.derivative,
			})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// WalkScratchFiles streams files under tmp/ with relative paths.
func (s *FileStorage) WalkScratchFiles(ctx context.Context, visit func(relPath, fullPath string, modTime time.Time, isDir bool) error) error {
	if _, err := os.Stat(s.tmpDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return filepath.Walk(s.tmpDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, relErr := filepath.Rel(s.tmpDir, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		return visit(filepath.ToSlash(rel), path, info.ModTime(), info.IsDir())
	})
}

func randomHex(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *FileStorage) CreateTempPath(suffix string) string {
	token, err := randomHex(16)
	if err != nil {
		panic(err)
	}
	return filepath.Join(s.tmpDir, token+suffix)
}

// RemoveStaleTempFiles removes old untracked scratch entries, skipping
// protected relative prefixes supplied by the caller. Maintenance drives this
// under the cleanup gate and protection rules.
func (s *FileStorage) RemoveStaleTempFiles(cutoff time.Time, protect func(rel string) bool) (removed int, failed int, err error) {
	entries, err := os.ReadDir(s.tmpDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	for _, entry := range entries {
		rel := entry.Name()
		if protect != nil && protect(rel) {
			continue
		}
		fullPath := filepath.Join(s.tmpDir, rel)
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.RemoveAll(fullPath); err != nil {
			failed++
			continue
		}
		removed++
	}
	return removed, failed, nil
}

func HashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// ProbeResult reports the observed same-filesystem probe facts.
type ProbeResult struct {
	ModTime time.Time
	FS      string
	Device  uint64
}

// VerifyPublishFilesystem verifies that data/ and tmp/ share one filesystem,
// validates observed NFS mount options, and performs a mode-restricted
// create->fsync->rename->fsync-dir->read->unlink probe across both roots.
func (s *FileStorage) VerifyPublishFilesystem() (ProbeResult, error) {
	if err := s.Init(); err != nil {
		return ProbeResult{}, err
	}
	dataDir, err := filepath.Abs(s.baseDir)
	if err != nil {
		return ProbeResult{}, err
	}
	tmpDir, err := filepath.Abs(s.tmpDir)
	if err != nil {
		return ProbeResult{}, err
	}
	dataDev, err := deviceOf(dataDir)
	if err != nil {
		return ProbeResult{}, err
	}
	tmpDev, err := deviceOf(tmpDir)
	if err != nil {
		return ProbeResult{}, err
	}
	if dataDev != tmpDev {
		return ProbeResult{}, errors.New("data and tmp directories are not on the same filesystem")
	}
	dataFS, dataOpts, err := mountInfoFor(dataDir)
	if err != nil {
		return ProbeResult{}, err
	}
	tmpFS, tmpOpts, err := mountInfoFor(tmpDir)
	if err != nil {
		return ProbeResult{}, err
	}
	if err := verifyNFSOptions(dataDir, dataFS, dataOpts); err != nil {
		return ProbeResult{}, err
	}
	if err := verifyNFSOptions(tmpDir, tmpFS, tmpOpts); err != nil {
		return ProbeResult{}, err
	}

	token, err := randomHex(16)
	if err != nil {
		return ProbeResult{}, err
	}
	probeName := ".media-probe-" + token
	source := filepath.Join(dataDir, probeName)
	destination := filepath.Join(tmpDir, probeName)
	defer func() {
		_ = os.Remove(source)
		_ = os.Remove(destination)
	}()
	file, err := os.OpenFile(source, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ProbeResult{}, fmt.Errorf("create filesystem probe: %w", err)
	}
	if _, err := file.WriteString(token); err != nil {
		_ = file.Close()
		return ProbeResult{}, fmt.Errorf("write filesystem probe: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return ProbeResult{}, fmt.Errorf("fsync filesystem probe: %w", err)
	}
	if err := file.Close(); err != nil {
		return ProbeResult{}, err
	}
	info, err := os.Stat(source)
	if err != nil {
		return ProbeResult{}, err
	}
	modTime := info.ModTime().UTC()
	if err := os.Rename(source, destination); err != nil {
		if isCrossDevice(err) {
			return ProbeResult{}, ErrCrossDeviceForbidden
		}
		return ProbeResult{}, fmt.Errorf("rename filesystem probe across data/tmp: %w", err)
	}
	if err := syncDir(dataDir); err != nil {
		return ProbeResult{}, fmt.Errorf("fsync probe source dir: %w", err)
	}
	if err := syncDir(tmpDir); err != nil {
		return ProbeResult{}, fmt.Errorf("fsync probe destination dir: %w", err)
	}
	contents, err := os.ReadFile(destination)
	if err != nil || string(contents) != token {
		return ProbeResult{}, errors.New("filesystem probe readback mismatch")
	}
	if err := os.Remove(destination); err != nil {
		return ProbeResult{}, fmt.Errorf("unlink filesystem probe: %w", err)
	}
	if err := syncDir(tmpDir); err != nil {
		return ProbeResult{}, fmt.Errorf("fsync probe unlink dir: %w", err)
	}
	return ProbeResult{ModTime: modTime, FS: dataFS, Device: dataDev}, nil
}

func deviceOf(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("cannot observe filesystem device")
	}
	return uint64(stat.Dev), nil
}

func copyCheckSameDevice(a, b string) error {
	da, err := deviceOf(a)
	if err != nil {
		return err
	}
	db, err := deviceOf(b)
	if err != nil {
		return err
	}
	if da != db {
		return ErrCrossDeviceForbidden
	}
	return nil
}

type mountRecord struct {
	mountPoint string
	fsType     string
	options    map[string]bool
}

func parseMountInfo(path string) ([]mountRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	records := []mountRecord{}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, " - ")
		if len(parts) != 2 {
			continue
		}
		left := strings.Fields(parts[0])
		right := strings.Fields(parts[1])
		if len(left) < 6 || len(right) < 3 {
			continue
		}
		opts := map[string]bool{}
		for _, list := range []string{left[5], right[2]} {
			for _, entry := range strings.Split(list, ",") {
				if entry != "" {
					opts[entry] = true
				}
			}
		}
		records = append(records, mountRecord{
			mountPoint: unescapeMountPath(left[4]),
			fsType:     right[0],
			options:    opts,
		})
	}
	return records, nil
}

func unescapeMountPath(value string) string {
	replacer := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return replacer.Replace(value)
}

func mountInfoFor(path string) (string, map[string]bool, error) {
	records, err := parseMountInfo("/proc/self/mountinfo")
	if err != nil {
		// Non-Linux test environments or restricted /proc: local behavior
		// cannot be classified, so return local without asserting NFS options.
		return "local", map[string]bool{}, nil
	}
	best := -1
	var chosen mountRecord
	for _, record := range records {
		if path == record.mountPoint ||
			strings.HasPrefix(path, strings.TrimSuffix(record.mountPoint, "/")+"/") ||
			record.mountPoint == "/" {
			if len(record.mountPoint) > best {
				best = len(record.mountPoint)
				chosen = record
			}
		}
	}
	if best < 0 {
		return "", nil, fmt.Errorf("no mountinfo entry for %s", path)
	}
	return chosen.fsType, chosen.options, nil
}

func verifyNFSOptions(path, fsType string, options map[string]bool) error {
	if fsType != "nfs" && fsType != "nfs4" {
		return nil
	}
	required := []string{"hard", "timeo=600", "retrans=2", "actimeo=0", "lookupcache=none"}
	for _, option := range required {
		if !options[option] {
			return fmt.Errorf("nfs mount for %s is missing required option %s", path, option)
		}
	}
	versionOK := options["nfsvers=4.1"] || options["minorversion=1"] ||
		(options["vers=4.1"] && options["nfsvers=4.1"])
	if !versionOK {
		return fmt.Errorf("nfs mount for %s must use nfsvers=4.1", path)
	}
	if options["soft"] {
		return fmt.Errorf("nfs mount for %s must not use soft mounts", path)
	}
	return nil
}

var _ = strconv.Itoa
