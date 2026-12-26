//go:build cgo

package variants

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestEncodeAVIFBufferReportsVipsErrorDetail(t *testing.T) {
	Startup()
	dir := t.TempDir()

	t.Run("invalid input", func(t *testing.T) {
		err := encodeAVIFBuffer([]byte("not a png"), filepath.Join(dir, "invalid.avif"), 50)
		if err == nil {
			t.Fatal("expected an AVIF encode error")
		}
		if message := err.Error(); !strings.Contains(message, "libvips heifsave failed:") ||
			strings.Contains(message, "failed with code") {
			t.Fatalf("encode error = %q, want libvips detail", message)
		}
	})

	t.Run("unwritable target", func(t *testing.T) {
		source := writePNG(t, 4, 4)
		pngBytes, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "existing-directory")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		err = encodeAVIFBuffer(pngBytes, target, 50)
		if err == nil {
			t.Fatal("expected an AVIF encode error")
		}
		if message := err.Error(); !strings.Contains(message, "libvips heifsave failed:") ||
			strings.Contains(message, "failed with code") {
			t.Fatalf("encode error = %q, want libvips detail", message)
		}
	})

	t.Run("valid encode", func(t *testing.T) {
		source := writePNG(t, 16, 16)
		pngBytes, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "valid.avif")
		if err := encodeAVIFBuffer(pngBytes, target, 50); err != nil {
			t.Fatalf("encode valid AVIF: %v", err)
		}
		info, err := os.Stat(target)
		if err != nil || info.Size() == 0 {
			t.Fatalf("encoded AVIF stat = %v, err = %v", info, err)
		}
	})
}

func TestAVIFOutputHasNoWorldBitsWithUmask007(t *testing.T) {
	if os.Getenv("MEDIA_AVIF_UMASK_HELPER") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestAVIFOutputHasNoWorldBitsWithUmask007$")
		cmd.Env = append(os.Environ(), "MEDIA_AVIF_UMASK_HELPER=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("umask helper failed: %v\n%s", err, output)
		}
		return
	}
	syscall.Umask(0o007)
	Startup()
	source := writePNG(t, 16, 16)
	pngBytes, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "valid.avif")
	if err := encodeAVIFBuffer(pngBytes, target, 50); err != nil {
		t.Fatalf("encode valid AVIF: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("encoded AVIF mode = %o has world bits", info.Mode().Perm())
	}
}
