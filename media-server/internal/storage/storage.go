// Package storage owns the content-addressed media files on disk.
package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func IsValidHash(hash string) bool {
	return hashPattern.MatchString(hash)
}

func assertValidHash(hash string) error {
	if !IsValidHash(hash) {
		return errors.New("invalid hash")
	}
	return nil
}

type FileStorage struct {
	baseDir        string
	originalsDir   string
	derivativesDir string
	tmpDir         string
}

func New(baseDir string) *FileStorage {
	return &FileStorage{
		baseDir:        baseDir,
		originalsDir:   filepath.Join(baseDir, "originals"),
		derivativesDir: filepath.Join(baseDir, "derivatives"),
		tmpDir:         filepath.Join(baseDir, "tmp"),
	}
}

func (s *FileStorage) BaseDir() string { return s.baseDir }
func (s *FileStorage) TmpDir() string  { return s.tmpDir }

func (s *FileStorage) Init() error {
	for _, dir := range []string{s.originalsDir, s.derivativesDir, s.tmpDir} {
		if err := os.MkdirAll(dir, 0o770); err != nil {
			return err
		}
	}
	return nil
}

func (s *FileStorage) OriginalPath(hash, ext string) (string, error) {
	if err := assertValidHash(hash); err != nil {
		return "", err
	}
	return filepath.Join(s.originalsDir, hash[0:2], hash[2:4], hash+"."+ext), nil
}

// DerivativePath resolves a derivative file under the fixed filename layout.
// Callers pass variant and format from the derivatives allowlist, never a
// user-supplied path.
func (s *FileStorage) DerivativePath(hash, variant, format string) (string, error) {
	if err := assertValidHash(hash); err != nil {
		return "", err
	}
	return filepath.Join(s.derivativesDir, hash[0:2], hash[2:4], hash, variant+"."+format), nil
}

// OriginalRelPath is the outbox form of OriginalPath: relative to the media
// root so the records survive a volume mount change.
func (s *FileStorage) OriginalRelPath(hash, ext string) (string, error) {
	path, err := s.OriginalPath(hash, ext)
	if err != nil {
		return "", err
	}
	return filepath.Rel(s.baseDir, path)
}

// DerivativeRelPath is the outbox form of DerivativePath.
func (s *FileStorage) DerivativeRelPath(hash, variant, format string) (string, error) {
	path, err := s.DerivativePath(hash, variant, format)
	if err != nil {
		return "", err
	}
	return filepath.Rel(s.baseDir, path)
}

// AbsPath resolves an outbox path and rejects escapes from the media root.
func (s *FileStorage) AbsPath(relative string) (string, error) {
	if filepath.IsAbs(relative) {
		return "", errors.New("deletion path must be relative")
	}
	cleaned := filepath.Clean(relative)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errors.New("deletion path escapes media root")
	}
	return filepath.Join(s.baseDir, cleaned), nil
}

func (s *FileStorage) Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// PutFromTemp moves a completed file into place and makes the rename durable
// before the caller commits metadata.
func (s *FileStorage) PutFromTemp(tempPath, destPath string) error {
	if err := syncFile(tempPath); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o770); err != nil {
		return err
	}
	if err := os.Rename(tempPath, destPath); err != nil {
		if !errors.Is(err, os.ErrInvalid) && !isCrossDevice(err) {
			return err
		}
		if copyErr := s.copyAcrossDevices(tempPath, destPath); copyErr != nil {
			return copyErr
		}
		if removeErr := os.Remove(tempPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return removeErr
		}
	}
	// The completion time, not the uploader's write time, is what the
	// filesystem reconciler treats as "finished". Best effort: the bytes are
	// already in place and the mtime is already recent, so a timestamp failure
	// must not reject an otherwise durable upload.
	now := time.Now()
	_ = os.Chtimes(destPath, now, now)
	return syncDir(filepath.Dir(destPath))
}

func (s *FileStorage) copyAcrossDevices(source, destination string) error {
	temp := destination + ".incoming"
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o660)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(temp)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(temp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, destination); err != nil {
		_ = os.Remove(temp)
		return err
	}
	return nil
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
// empty hash directories. It is the outbox worker's durable unlink.
func (s *FileStorage) RemoveFileAndSync(path string) error {
	if err := s.Remove(path); err != nil {
		return err
	}
	parent := filepath.Dir(path)
	if err := syncDir(parent); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.removeEmptyHashDirs(parent)
	return nil
}

// removeEmptyHashDirs removes empty aa/bb directories below originals or
// derivatives, best effort.
func (s *FileStorage) removeEmptyHashDirs(dir string) {
	for {
		if dir == s.originalsDir || dir == s.derivativesDir || dir == s.baseDir || dir == "." {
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
	ModTime    time.Time
	Derivative bool
}

// WalkStoredFiles streams content-addressed originals and derivatives. The
// callback may remove the current file.
func (s *FileStorage) WalkStoredFiles(ctx context.Context, visit func(StoredFile) error) error {
	for _, root := range []struct {
		dir        string
		derivative bool
	}{
		{s.originalsDir, false},
		{s.derivativesDir, true},
	} {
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
			return visit(StoredFile{Path: path, ModTime: info.ModTime(), Derivative: root.derivative})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *FileStorage) CreateTempPath(suffix string) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return filepath.Join(s.tmpDir, hex.EncodeToString(buf)+suffix)
}

// RemoveStaleTempFiles clears interrupted writes, skipping the tus directory.
// It reports both removals and failures so maintenance can surface partial
// progress.
func (s *FileStorage) RemoveStaleTempFiles(maxAge time.Duration) (removed int, failed int, err error) {
	entries, err := os.ReadDir(s.tmpDir)
	if err != nil {
		return 0, 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.Name() == "tus" {
			continue
		}
		fullPath := filepath.Join(s.tmpDir, entry.Name())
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
