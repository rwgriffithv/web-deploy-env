package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sampleHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func newStorage(t *testing.T) *FileStorage {
	t.Helper()
	dir := t.TempDir()
	storage := New(dir)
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

func TestShardedPaths(t *testing.T) {
	storage := newStorage(t)
	original, err := storage.OriginalPath(sampleHash, "png")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(storage.BaseDir(), "originals", "aa", "aa", sampleHash+".png")
	if original != want {
		t.Fatalf("original path = %q, want %q", original, want)
	}
	variant, err := storage.VariantPath(sampleHash, "thumb", "avif")
	if err != nil {
		t.Fatal(err)
	}
	want = filepath.Join(storage.BaseDir(), "derivatives", "aa", "aa", sampleHash, "thumb.avif")
	if variant != want {
		t.Fatalf("variant path = %q, want %q", variant, want)
	}
	if _, err := storage.OriginalPath("../../etc/passwd", "png"); err == nil {
		t.Fatal("expected invalid hash error")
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

func TestPutFromTempAndRemove(t *testing.T) {
	storage := newStorage(t)
	temp := storage.CreateTempPath(".bin")
	if err := os.WriteFile(temp, []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	destination, err := storage.OriginalPath(sampleHash, "bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.PutFromTemp(temp, destination); err != nil {
		t.Fatal(err)
	}
	if !storage.Exists(destination) {
		t.Fatal("destination missing")
	}
	if storage.Exists(temp) {
		t.Fatal("temp should be moved")
	}
	if err := storage.Remove(destination); err != nil {
		t.Fatal(err)
	}
	if storage.Exists(destination) {
		t.Fatal("destination should be removed")
	}
}

func TestRemoveStaleTempFilesSkipsTus(t *testing.T) {
	storage := newStorage(t)
	stale := storage.CreateTempPath(".upload")
	active := storage.CreateTempPath(".upload")
	for _, file := range []string{stale, active} {
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(storage.TmpDir(), "tus"), 0o755); err != nil {
		t.Fatal(err)
	}
	tusFile := filepath.Join(storage.TmpDir(), "tus", "upload-1")
	if err := os.WriteFile(tusFile, []byte("in progress"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, file := range []string{stale, tusFile} {
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := storage.RemoveStaleTempFiles(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if !storage.Exists(active) || !storage.Exists(tusFile) {
		t.Fatal("active or tus file was removed")
	}
}
