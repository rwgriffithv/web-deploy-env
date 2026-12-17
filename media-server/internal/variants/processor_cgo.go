//go:build cgo

package variants

import (
	"fmt"
	"os"
	"sync"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/derivatives"
)

var startupOnce sync.Once

func newProcessor() Processor {
	startup()
	return &vipsProcessor{}
}

func available() bool { return true }

func startup() {
	startupOnce.Do(func() {
		// libvips defaults are deliberate: concurrency 1 keeps native memory
		// bounded because our own semaphore already bounds parallel transforms.
		if err := vips.Startup(nil); err != nil {
			panic(fmt.Sprintf("libvips startup: %v", err))
		}
	})
}

func shutdown() { vips.Shutdown() }

type vipsProcessor struct{}

func loadImage(path string) (*vips.ImageRef, error) {
	image, err := vips.NewImageFromFile(path)
	if err != nil {
		return nil, apierr.New(415, "invalid_image")
	}
	return image, nil
}

func checkPixels(image *vips.ImageRef, maxPixels int) error {
	if image.Width() <= 0 || image.Height() <= 0 {
		return apierr.New(415, "invalid_image")
	}
	if maxPixels > 0 && image.Width()*image.Height() > maxPixels {
		return apierr.New(422, "image_too_large")
	}
	return nil
}

func (vipsProcessor) Dimensions(path string, maxPixels int) (Dimensions, error) {
	image, err := loadImage(path)
	if err != nil {
		return Dimensions{}, err
	}
	defer image.Close()
	if err := checkPixels(image, maxPixels); err != nil {
		return Dimensions{}, err
	}
	return Dimensions{Width: image.Width(), Height: image.Height()}, nil
}

func exportParams(format Format) *vips.ExportParams {
	switch format {
	case FormatAVIF:
		// AVIF cannot be expressed through govips' HEIF exporter (it writes
		// HEVC), so the caller uses the libvips heifsave bridge instead.
		return nil
	case FormatWebP:
		params := vips.NewDefaultWEBPExportParams()
		params.Quality = derivatives.QualityFor(FormatWebP, false)
		return params
	case FormatJPEG:
		params := vips.NewDefaultJPEGExportParams()
		params.Quality = derivatives.QualityFor(FormatJPEG, false)
		params.Interlaced = false
		return params
	default:
		return nil
	}
}

func (vipsProcessor) Sanitize(inputPath, outputPath, mime string, maxPixels int) (SanitizeResult, error) {
	image, err := loadImage(inputPath)
	if err != nil {
		return SanitizeResult{}, err
	}
	defer image.Close()
	if err := image.AutoRotate(); err != nil {
		return SanitizeResult{}, fmt.Errorf("rotate image: %w", err)
	}
	if err := image.RemoveMetadata(); err != nil {
		return SanitizeResult{}, fmt.Errorf("strip metadata: %w", err)
	}
	if err := checkPixels(image, maxPixels); err != nil {
		return SanitizeResult{}, err
	}

	var (
		ext   string
		bytes []byte
	)
	switch mime {
	case "image/jpeg":
		ext = "jpg"
		params := vips.NewDefaultJPEGExportParams()
		params.Quality = derivatives.QualityFor(FormatJPEG, false)
		params.Interlaced = false
		bytes, _, err = image.Export(params)
	case "image/png":
		ext = "png"
		params := vips.NewDefaultPNGExportParams()
		params.Compression = 9
		bytes, _, err = image.Export(params)
	case "image/webp":
		ext = "webp"
		params := vips.NewDefaultWEBPExportParams()
		params.Quality = derivatives.QualityFor(FormatWebP, false)
		bytes, _, err = image.Export(params)
	case "image/avif":
		ext = "avif"
		var png []byte
		png, _, err = image.Export(vips.NewDefaultPNGExportParams())
		if err == nil {
			err = encodeAVIFBuffer(png, outputPath, derivatives.QualityFor(FormatAVIF, false))
		}
		if err != nil {
			return SanitizeResult{}, fmt.Errorf("sanitize avif: %w", err)
		}
		return SanitizeResult{
			Dimensions: Dimensions{Width: image.Width(), Height: image.Height()},
			Ext:        ext,
		}, nil
	default:
		return SanitizeResult{}, apierr.New(415, "unsupported_image")
	}
	if err != nil {
		return SanitizeResult{}, fmt.Errorf("sanitize image: %w", err)
	}
	if err := os.WriteFile(outputPath, bytes, 0o644); err != nil {
		return SanitizeResult{}, err
	}
	return SanitizeResult{
		Dimensions: Dimensions{Width: image.Width(), Height: image.Height()},
		Ext:        ext,
	}, nil
}

func (vipsProcessor) Generate(sourcePath, outputPath string, width int, format Format, maxPixels int) (GenerateResult, error) {
	return generateImage(sourcePath, outputPath, width, format, maxPixels, false)
}

func (vipsProcessor) GeneratePoster(sourcePath, outputPath string, width int, format Format, maxPixels int) (GenerateResult, error) {
	return generateImage(sourcePath, outputPath, width, format, maxPixels, true)
}

func generateImage(sourcePath, outputPath string, width int, format Format, maxPixels int, poster bool) (GenerateResult, error) {
	image, err := loadImage(sourcePath)
	if err != nil {
		return GenerateResult{}, err
	}
	defer image.Close()
	if err := image.AutoRotate(); err != nil {
		return GenerateResult{}, fmt.Errorf("rotate image: %w", err)
	}
	if err := checkPixels(image, maxPixels); err != nil {
		return GenerateResult{}, err
	}
	if width > 0 && image.Width() > width {
		scale := float64(width) / float64(image.Width())
		if err := image.Resize(scale, vips.KernelLanczos3); err != nil {
			return GenerateResult{}, fmt.Errorf("resize image: %w", err)
		}
	}

	if format == FormatJPEG && image.HasAlpha() {
		if err := image.Flatten(&vips.Color{R: 255, G: 255, B: 255}); err != nil {
			return GenerateResult{}, fmt.Errorf("flatten image: %w", err)
		}
	}

	var bytes []byte
	if format == FormatAVIF {
		var png []byte
		png, _, err = image.Export(vips.NewDefaultPNGExportParams())
		if err == nil {
			err = encodeAVIFBuffer(png, outputPath, derivatives.QualityFor(format, poster))
		}
		if err != nil {
			return GenerateResult{}, fmt.Errorf("generate avif: %w", err)
		}
	} else {
		params := exportParams(format)
		if params == nil {
			return GenerateResult{}, apierr.New(415, "unsupported_variant_format")
		}
		if format == FormatWebP {
			params.Quality = derivatives.QualityFor(format, poster)
		} else if format == FormatJPEG {
			params.Quality = derivatives.QualityFor(format, poster)
		}
		bytes, _, err = image.Export(params)
		if err != nil {
			return GenerateResult{}, fmt.Errorf("encode variant: %w", err)
		}
		if err := os.WriteFile(outputPath, bytes, 0o644); err != nil {
			return GenerateResult{}, err
		}
	}

	info, err := os.Stat(outputPath)
	if err != nil {
		return GenerateResult{}, err
	}
	return GenerateResult{
		Dimensions: Dimensions{Width: image.Width(), Height: image.Height()},
		Size:       info.Size(),
	}, nil
}
