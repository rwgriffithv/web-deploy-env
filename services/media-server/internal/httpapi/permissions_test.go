package httpapi

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOwnedPathModesHaveNoWorldBits(t *testing.T) {
	e := newEnv(t)
	for _, dir := range []string{
		e.server.storage.TmpDir(),
		filepath.Join(e.server.storage.BaseDir(), "originals"),
		filepath.Join(e.server.storage.BaseDir(), "derivatives"),
		filepath.Dir(e.cfg.DBPath),
		e.cfg.TusDir,
	} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Fatalf("%s mode = %o has world bits", dir, info.Mode().Perm())
		}
	}

	response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "document")
	if response.StatusCode != 200 {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	found := false
	err := filepath.WalkDir(filepath.Join(e.server.storage.BaseDir(), "originals"), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o007 != 0 {
				t.Errorf("%s mode = %o has world bits", path, info.Mode().Perm())
			}
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("uploaded original not found")
	}
}

func TestTusAndSQLiteFilesHaveNoWorldBitsWithUmask007(t *testing.T) {
	if os.Getenv("MEDIA_UMASK_HELPER") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTusAndSQLiteFilesHaveNoWorldBitsWithUmask007$")
		cmd.Env = append(os.Environ(), "MEDIA_UMASK_HELPER=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("umask helper failed: %v\n%s", err, output)
		}
		return
	}
	syscall.Umask(0o007)
	e := newEnv(t)

	for _, dir := range []string{
		filepath.Join(e.server.storage.BaseDir(), "originals"),
		filepath.Join(e.server.storage.BaseDir(), "derivatives"),
		e.server.storage.TmpDir(),
		filepath.Dir(e.cfg.DBPath),
		e.cfg.TusDir,
	} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if perm := info.Mode().Perm(); perm != 0o770 {
			t.Fatalf("%s mode = %o, want 0770", dir, perm)
		}
	}

	grant := e.uploadToken(1024*1024, "public", "")
	response, location := e.tusCreate(t, grant, len(samplePDF), nil)
	if response.StatusCode != 201 {
		t.Fatalf("tus create = %d", response.StatusCode)
	}
	if location == "" {
		t.Fatal("tus create returned no location")
	}
	entries, err := os.ReadDir(e.cfg.TusDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("tus create wrote no files")
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Fatalf("tus file %s mode = %o has world bits", entry.Name(), info.Mode().Perm())
		}
	}

	dbDir := filepath.Dir(e.cfg.DBPath)
	dbEntries, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, entry := range dbEntries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Fatalf("sqlite file %s mode = %o has world bits", entry.Name(), info.Mode().Perm())
		}
		seen[entry.Name()] = true
	}
	for _, name := range []string{"media.db", "media.db-wal", "media.db-shm"} {
		if !seen[name] {
			t.Fatalf("missing sqlite file %s in %v", name, dbEntries)
		}
	}

	response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "document")
	if response.StatusCode != 200 {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	originalMode := os.FileMode(0)
	err = filepath.WalkDir(filepath.Join(e.server.storage.BaseDir(), "originals"), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != filepath.Join(e.server.storage.BaseDir(), "originals") {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o007 != 0 {
				t.Errorf("original directory %s mode = %o has world bits", path, info.Mode().Perm())
			}
		}
		if !entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			originalMode = info.Mode().Perm()
			if originalMode&0o007 != 0 {
				t.Errorf("original file %s mode = %o has world bits", path, originalMode)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if originalMode != 0o660 {
		t.Fatalf("original mode = %o, want 0660", originalMode)
	}
}
