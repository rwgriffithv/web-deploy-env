// Package storage owns the content-addressed media files on disk.
package storage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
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
		if err := os.MkdirAll(dir, 0o755); err != nil {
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

func (s *FileStorage) VariantPath(hash, variant, format string) (string, error) {
	if err := assertValidHash(hash); err != nil {
		return "", err
	}
	return filepath.Join(s.derivativesDir, hash[0:2], hash[2:4], hash, variant+"."+format), nil
}

func (s *FileStorage) Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// PutFromTemp moves a completed file into place, crossing filesystems only
// when required.
func (s *FileStorage) PutFromTemp(tempPath, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tempPath, destPath); err != nil {
		if !errors.Is(err, os.ErrInvalid) && !isCrossDevice(err) {
			return err
		}
		if copyErr := copyFile(tempPath, destPath); copyErr != nil {
			return copyErr
		}
		return os.Remove(tempPath)
	}
	return nil
}

func isCrossDevice(err error) bool {
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return linkErr.Err.Error() == "invalid cross-device link"
	}
	return false
}

func copyFile(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func (s *FileStorage) Remove(path string) error {
	return os.RemoveAll(path)
}

// StoredFile is one file under originals/ or derivatives/ with its mtime.
type StoredFile struct {
	Path    string
	ModTime time.Time
}

// StoredFiles lists content-addressed originals and derivatives. Callers
// validate the filename-derived hash before using it.
func (s *FileStorage) StoredFiles() ([]StoredFile, error) {
	files := []StoredFile{}
	for _, root := range []string{s.originalsDir, s.derivativesDir} {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			files = append(files, StoredFile{Path: path, ModTime: info.ModTime()})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (s *FileStorage) CreateTempPath(suffix string) string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return filepath.Join(s.tmpDir, hex.EncodeToString(buf)+suffix)
}

// RemoveStaleTempFiles clears interrupted writes, skipping the tus directory.
func (s *FileStorage) RemoveStaleTempFiles(maxAge time.Duration) (int, error) {
	entries, err := os.ReadDir(s.tmpDir)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, entry := range entries {
		if entry.Name() == "tus" {
			continue
		}
		fullPath := filepath.Join(s.tmpDir, entry.Name())
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.RemoveAll(fullPath); err == nil {
			removed++
		}
	}
	return removed, nil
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
