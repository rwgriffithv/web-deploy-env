// Package variants owns image decoding, sanitizing, and derivative
// generation. The libvips-backed implementation is compiled only with cgo;
// without it the service still builds and runs, but image transforms report
// 503 image_pipeline_unavailable.
package variants

import (
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
)

type Format = derivatives.ImageFormat

const (
	FormatAVIF Format = derivatives.FormatAVIF
	FormatWebP Format = derivatives.FormatWebP
	FormatJPEG Format = derivatives.FormatJPEG
)

func ValidFormat(value string) bool { return derivatives.ValidImageFormat(value) }

type Dimensions struct {
	Width  int
	Height int
}

type SanitizeResult struct {
	Dimensions
	Ext string
}

type GenerateResult struct {
	Dimensions
	Size int64
}

// Processor is the image engine. Implementations must honor maxPixels before
// committing to a full decode and must never enlarge an image.
type Processor interface {
	// Dimensions reads image metadata and rejects images over maxPixels.
	Dimensions(path string, maxPixels int) (Dimensions, error)
	// Sanitize re-encodes an image into outputPath, stripping metadata and
	// honoring EXIF orientation, and reports the resulting dimensions.
	Sanitize(inputPath, outputPath, mime string, maxPixels int) (SanitizeResult, error)
	// Generate writes one derivative at the requested width, preserving the
	// aspect ratio and never enlarging, in the requested format.
	Generate(sourcePath, outputPath string, width int, format Format, maxPixels int) (GenerateResult, error)
	// GeneratePoster writes one poster format using the poster quality profile.
	GeneratePoster(sourcePath, outputPath string, width int, format Format, maxPixels int) (GenerateResult, error)
}

// NewProcessor returns the engine for this build.
func NewProcessor() Processor { return newProcessor() }

// Available reports whether this build can process images at all.
func Available() bool { return available() }

// Startup initializes the native engine once. It is a no-op without cgo.
func Startup() { startup() }

// Shutdown releases native resources. It is a no-op without cgo.
func Shutdown() { shutdown() }

// CanSanitize reports whether a MIME type is a raster image the sanitizer
// re-encodes (stripping EXIF/GPS).
func CanSanitize(mime string) bool {
	switch mime {
	case "image/jpeg", "image/png", "image/webp", "image/avif":
		return true
	default:
		return false
	}
}

var ErrPipelineUnavailable = apierr.New(503, "image_pipeline_unavailable")
