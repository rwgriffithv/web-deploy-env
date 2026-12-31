package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	sampleHash  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sampleToken = "0123456789abcdef0123456789abcdef"
)

func newStorage(t *testing.T) *FileStorage {
	t.Helper()
	dir := t.TempDir()
	storage := New(filepath.Join(dir, "data"), filepath.Join(dir, "tmp"))
	if err := storage.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	return storage
}

func TestIsValidHash(t *testing.T) {
	if !IsValidHash(sampleHash) {
		t.Fatal("valid hash rejected")
	}
	for _, invalid := range []string{"not-a-hash", "../" + sampleHash, strings.ToUpper(sampleHash)} {
		if IsValidHash(invalid) {
			t.Fatalf("invalid hash accepted: %q", invalid)
		}
	}
}

func TestTokenUniquePathsAndValidation(t *testing.T) {
	storage := newStorage(t)
	original, err := storage.OriginalTokenPath(sampleHash, "png", sampleToken)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.ToSlash(filepath.Join("originals", "aa", "aa", sampleHash+"."+sampleToken+".png"))
	if original != want {
		t.Fatalf("original path = %q, want %q", original, want)
	}
	staged, published, err := storage.DerivativeTokenPaths(sampleHash, "thumb", "avif", sampleToken)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(staged, ".staged") || !strings.Contains(published, sampleToken) ||
		!strings.HasPrefix(published, "derivatives/aa/aa/"+sampleHash+"/") {
		t.Fatalf("derivative token paths = %q %q", staged, published)
	}
	for _, candidate := range []struct{ hash, ext, token string }{
		{"../../etc/passwd", "png", sampleToken},
		{sampleHash, "../png", sampleToken},
		{sampleHash, "png", "../escape"},
	} {
		if _, err := storage.OriginalTokenPath(candidate.hash, candidate.ext, candidate.token); err == nil {
			t.Fatalf("invalid token path accepted: %+v", candidate)
		}
	}
}

func TestHashFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	hash, err := HashFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(hash) != 64 || hash != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" {
		t.Fatalf("unexpected hash: %s", hash)
	}
}

func TestPublishTempAndRemove(t *testing.T) {
	storage := newStorage(t)
	temp := storage.CreateTempPath(".bin")
	if err := os.WriteFile(temp, []byte("bytes"), 0o660); err != nil {
		t.Fatal(err)
	}
	rel, err := storage.OriginalTokenPath(sampleHash, "bin", sampleToken)
	if err != nil {
		t.Fatal(err)
	}
	destination, err := storage.AbsDataPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.PublishTemp(temp, rel); err != nil {
		t.Fatal(err)
	}
	if !storage.Exists(destination) || storage.Exists(temp) {
		t.Fatal("publish did not rename temp to destination")
	}
	if err := storage.Remove(destination); err != nil {
		t.Fatal(err)
	}
	if storage.Exists(destination) {
		t.Fatal("destination should be removed")
	}
}

func TestCommitScratchTempAndPublishStaged(t *testing.T) {
	storage := newStorage(t)
	uploadID := "0123456789abcdef0123456789abcdef"
	token := "fedcba9876543210fedcba9876543210"
	tempRel, err := storage.UploadTempRel(uploadID, token)
	if err != nil {
		t.Fatal(err)
	}
	tempAbs, _ := storage.AbsTmpPath(tempRel)
	if err := os.MkdirAll(filepath.Dir(tempAbs), 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tempAbs, []byte("chunk"), 0o660); err != nil {
		t.Fatal(err)
	}
	committedRel, err := storage.UploadScratchRel(uploadID, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.CommitScratchTemp(tempAbs, committedRel); err != nil {
		t.Fatal(err)
	}
	committedAbs, _ := storage.AbsTmpPath(committedRel)
	if !storage.Exists(committedAbs) || storage.Exists(tempAbs) {
		t.Fatal("commit scratch did not rename token file")
	}
	stagedRel, publishedRel, err := storage.DerivativeTokenPaths(sampleHash, "thumb", "webp", token)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.PublishTemp(committedAbs, stagedRel); err != nil {
		t.Fatal(err)
	}
	stagedAbs, _ := storage.AbsDataPath(stagedRel)
	publishedAbs, _ := storage.AbsDataPath(publishedRel)
	if err := storage.PublishStaged(stagedAbs, publishedAbs); err != nil {
		t.Fatal(err)
	}
	if !storage.Exists(publishedAbs) || storage.Exists(stagedAbs) {
		t.Fatal("publish staged did not rename to published path")
	}
}

func TestRemoveStaleTempFilesAndProtection(t *testing.T) {
	storage := newStorage(t)
	stale := storage.CreateTempPath(".upload")
	active := storage.CreateTempPath(".upload")
	for _, file := range []string{stale, active} {
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	removed, failed, err := storage.RemoveStaleTempFiles(time.Now().Add(-24*time.Hour), nil)
	if err != nil || removed != 1 || failed != 0 {
		t.Fatalf("removed=%d failed=%d err=%v", removed, failed, err)
	}
	if !storage.Exists(active) || storage.Exists(stale) {
		t.Fatal("unexpected stale temp removal result")
	}
	// Protected name must survive.
	protected := storage.CreateTempPath(".upload")
	if err := os.WriteFile(protected, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(protected, old, old); err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(protected)
	removed, _, err = storage.RemoveStaleTempFiles(time.Now().Add(-24*time.Hour), func(rel string) bool {
		return rel == name
	})
	if err != nil || removed != 0 || !storage.Exists(protected) {
		t.Fatalf("protected removal: removed=%d err=%v", removed, err)
	}
}

func TestAbsPathRejectsEscapes(t *testing.T) {
	storage := newStorage(t)
	for _, candidate := range []string{"../outside", "/etc/passwd", "..", "."} {
		if _, err := storage.AbsPath(candidate); err == nil {
			t.Fatalf("abs path accepted escape %q", candidate)
		}
		if _, err := storage.AbsTmpPath(candidate); err == nil {
			t.Fatalf("tmp path accepted escape %q", candidate)
		}
	}
}

func TestRemoveFileAndSyncPrunesHashDirectories(t *testing.T) {
	storage := newStorage(t)
	rel, err := storage.OriginalTokenPath(sampleHash, "png", sampleToken)
	if err != nil {
		t.Fatal(err)
	}
	destination, _ := storage.AbsDataPath(rel)
	if err := os.MkdirAll(filepath.Dir(destination), 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("x"), 0o660); err != nil {
		t.Fatal(err)
	}
	if err := storage.RemoveFileAndSync(destination); err != nil {
		t.Fatal(err)
	}
	if storage.Exists(destination) {
		t.Fatal("file should be removed")
	}
	if _, err := os.Stat(filepath.Join(storage.BaseDir(), "originals", "aa")); !os.IsNotExist(err) {
		t.Fatalf("empty hash directories should be pruned, err = %v", err)
	}
}

func TestOwnedPathModesHaveNoWorldBits(t *testing.T) {
	storage := newStorage(t)
	for _, dir := range []string{
		filepath.Join(storage.BaseDir(), "originals"),
		filepath.Join(storage.BaseDir(), "derivatives"),
		storage.TmpDir(),
	} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Fatalf("%s mode = %o has world bits", dir, info.Mode().Perm())
		}
	}
	temp := storage.CreateTempPath(".bin")
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("bytes")); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	rel, _ := storage.OriginalTokenPath(sampleHash, "bin", sampleToken)
	if err := storage.PublishTemp(temp, rel); err != nil {
		t.Fatal(err)
	}
	destination, _ := storage.AbsDataPath(rel)
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("original mode = %o has world bits", info.Mode().Perm())
	}
}

func TestVerifyPublishFilesystemProbe(t *testing.T) {
	storage := newStorage(t)
	probe, err := storage.VerifyPublishFilesystem()
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if probe.ModTime.IsZero() || probe.Device == 0 {
		t.Fatalf("probe = %+v", probe)
	}
}
