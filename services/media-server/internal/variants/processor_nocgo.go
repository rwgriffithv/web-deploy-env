//go:build !cgo

package variants

import (
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"

	_ "golang.org/x/image/webp"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

func newProcessor() Processor { return fallbackProcessor{} }

func available() bool { return false }

func startup() {}

func shutdown() {}

// fallbackProcessor keeps the service buildable without a C toolchain. It can
// read standard raster dimensions but cannot transform images.
type fallbackProcessor struct{}

func (fallbackProcessor) Dimensions(path string, maxPixels int) (Dimensions, error) {
	file, err := os.Open(path)
	if err != nil {
		return Dimensions{}, err
	}
	defer func() { _ = file.Close() }()
	cfg, _, err := image.DecodeConfig(file)
	if err != nil {
		return Dimensions{}, ErrPipelineUnavailable
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return Dimensions{}, ErrPipelineUnavailable
	}
	if maxPixels > 0 && cfg.Width*cfg.Height > maxPixels {
		return Dimensions{}, apierr.New(422, "image_too_large")
	}
	return Dimensions{Width: cfg.Width, Height: cfg.Height}, nil
}

func (fallbackProcessor) Sanitize(string, string, string, int) (SanitizeResult, error) {
	return SanitizeResult{}, ErrPipelineUnavailable
}

func (fallbackProcessor) Generate(string, string, int, Format, int) (GenerateResult, error) {
	return GenerateResult{}, ErrPipelineUnavailable
}

func (fallbackProcessor) GeneratePoster(string, string, int, Format, int) (GenerateResult, error) {
	return GenerateResult{}, ErrPipelineUnavailable
}
