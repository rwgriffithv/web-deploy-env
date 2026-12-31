package variants

import (
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

func TestValidFormat(t *testing.T) {
	for _, value := range []string{"avif", "webp", "jpg"} {
		if !ValidFormat(value) {
			t.Fatalf("%q should be valid", value)
		}
	}
	for _, value := range []string{"", "jpeg", "png", "AVIF"} {
		if ValidFormat(value) {
			t.Fatalf("%q should be invalid", value)
		}
	}
}

func TestCanSanitize(t *testing.T) {
	for _, mime := range []string{"image/jpeg", "image/png", "image/webp", "image/avif"} {
		if !CanSanitize(mime) {
			t.Fatalf("%q should be sanitizable", mime)
		}
	}
	for _, mime := range []string{"image/gif", "application/pdf", "text/plain"} {
		if CanSanitize(mime) {
			t.Fatalf("%q should not be sanitizable", mime)
		}
	}
}

func writePNG(t *testing.T, width, height int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	path := filepath.Join(t.TempDir(), "sample.png")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDimensions(t *testing.T) {
	processor := NewProcessor()
	path := writePNG(t, 64, 48)
	dimensions, err := processor.Dimensions(path, 50_000_000)
	if err != nil {
		t.Fatalf("dimensions: %v", err)
	}
	if dimensions.Width != 64 || dimensions.Height != 48 {
		t.Fatalf("dimensions = %+v", dimensions)
	}
	var apiErr *apierr.Error
	_, err = processor.Dimensions(path, 100)
	if !errors.As(err, &apiErr) || apiErr.Status != 422 || apiErr.Message != "image_too_large" {
		t.Fatalf("pixel cap error = %v", err)
	}
}

func TestTransformOutputModesHaveNoWorldBits(t *testing.T) {
	if !Available() {
		t.Skip("native image pipeline is unavailable")
	}
	processor := NewProcessor()
	dir := t.TempDir()
	path := writePNG(t, 16, 16)
	clean := filepath.Join(dir, "sanitized.png")
	if _, err := processor.Sanitize(path, clean, "image/png", 1_000_000); err != nil {
		t.Fatalf("sanitize: %v", err)
	}
	info, err := os.Stat(clean)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("sanitize output mode = %o has world bits", info.Mode().Perm())
	}
	variant := filepath.Join(dir, "variant.webp")
	if _, err := processor.Generate(path, variant, 8, FormatWebP, 1_000_000); err != nil {
		t.Fatalf("generate: %v", err)
	}
	info, err = os.Stat(variant)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o007 != 0 {
		t.Fatalf("generate output mode = %o has world bits", info.Mode().Perm())
	}
}

func TestTransformsRequireNativePipeline(t *testing.T) {
	if Available() {
		t.Skip("native image pipeline is available")
	}
	processor := NewProcessor()
	path := writePNG(t, 4, 4)
	var apiErr *apierr.Error
	if _, err := processor.Sanitize(path, path+".out", "image/png", 1_000_000); !errors.As(err, &apiErr) || apiErr.Status != 503 {
		t.Fatalf("sanitize error = %v", err)
	}
	if _, err := processor.Generate(path, path+".out", 2, FormatWebP, 1_000_000); !errors.As(err, &apiErr) || apiErr.Status != 503 {
		t.Fatalf("generate error = %v", err)
	}
}
