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
	variant, err := storage.DerivativePath(sampleHash, "thumb", "avif")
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
	removed, failed, err := storage.RemoveStaleTempFiles(time.Now().Add(-24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 || failed != 0 {
		t.Fatalf("removed = %d, failed = %d, want 1/0", removed, failed)
	}
	if !storage.Exists(active) || !storage.Exists(tusFile) {
		t.Fatal("active or tus file was removed")
	}
}

func TestRelPathsAndAbsPathRejectEscapes(t *testing.T) {
	storage := newStorage(t)
	original, err := storage.OriginalRelPath(sampleHash, "png")
	if err != nil {
		t.Fatal(err)
	}
	absolute, err := storage.AbsPath(original)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := storage.OriginalPath(sampleHash, "png")
	if absolute != want {
		t.Fatalf("abs path = %q, want %q", absolute, want)
	}
	variant, err := storage.DerivativeRelPath(sampleHash, "lg", "webp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storage.AbsPath(variant); err != nil {
		t.Fatalf("variant rel path should resolve: %v", err)
	}
	for _, candidate := range []string{"../outside", "/etc/passwd", "..", "."} {
		if _, err := storage.AbsPath(candidate); err == nil {
			t.Fatalf("abs path accepted escape %q", candidate)
		}
	}
}

func TestRemoveFileAndSyncPrunesHashDirectories(t *testing.T) {
	storage := newStorage(t)
	destination, err := storage.OriginalPath(sampleHash, "png")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("x"), 0o644); err != nil {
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
	destination, err := storage.OriginalPath(sampleHash, "bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.PutFromTemp(temp, destination); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("original mode = %o has world bits", info.Mode().Perm())
	}
	for _, dir := range []string{
		filepath.Dir(destination),
		filepath.Dir(filepath.Dir(destination)),
	} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Fatalf("shard directory %s mode = %o has world bits", dir, info.Mode().Perm())
		}
	}

	source := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(source, []byte("copy"), 0o660); err != nil {
		t.Fatal(err)
	}
	copyDir := filepath.Join(t.TempDir(), "nested")
	if err := os.MkdirAll(copyDir, 0o770); err != nil {
		t.Fatal(err)
	}
	copyDestination := filepath.Join(copyDir, "copy")
	if err := storage.copyAcrossDevices(source, copyDestination); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(copyDestination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("copied file mode = %o has world bits", info.Mode().Perm())
	}
}

func TestHashLocksAreReentrantPerShard(t *testing.T) {
	locks := NewHashLocks()
	unlock := locks.Lock(sampleHash)
	done := make(chan struct{})
	go func() {
		next := locks.Lock(sampleHash)
		next()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the same hash lock was acquired concurrently")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the waiting lock was not released")
	}
}
