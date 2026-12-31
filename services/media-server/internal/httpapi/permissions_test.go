package httpapi

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOwnedPathModesHaveNoWorldBits(t *testing.T) {
	e := newEnv(t)
	for _, dir := range []string{
		e.server.storage.TmpDir(),
		filepath.Join(e.server.storage.BaseDir(), "originals"),
		filepath.Join(e.server.storage.BaseDir(), "derivatives"),
		filepath.Join(e.server.storage.TmpDir(), "uploads"),
		filepath.Join(e.server.storage.TmpDir(), "work"),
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
}
