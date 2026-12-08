// Package poster extracts one still frame from an uploaded video so the media
// service can serve it as a poster while the video itself loads. Video decoding
// is the only part that needs an external tool; the interface keeps ingest
// independent of ffmpeg and testable without it.
package poster

import (
	"context"
	"errors"
	"time"
)

const (
	// VariantName is the derivative row name used for video posters. It is
	// reserved from the image variant namespace so the two cannot collide.
	VariantName = "poster"
	// Format is the encoded poster format.
	Format = "webp"
	// FileName is the public/private read path segment for a poster.
	FileName = VariantName + "." + Format
)

var (
	// ErrUnavailable means the extraction tool is not installed. Callers turn
	// this into a 503 rather than blaming the uploaded video.
	ErrUnavailable = errors.New("poster extraction unavailable")
	// ErrDecode means the input is not a decodable video frame or the encoder
	// failed. Callers reject the upload: extraction is also video validation.
	ErrDecode = errors.New("video frame extraction failed")
)

// Request describes one extraction. Width is the maximum output width (never
// enlarged); Quality is the encoder quality (1-100); Seek is the preferred
// frame offset and may be clamped by the extractor to the video's duration.
type Request struct {
	SourcePath string
	OutputPath string
	Width      int
	Quality    int
	Seek       time.Duration
}

// Result reports the stored poster's dimensions and size.
type Result struct {
	Width  int
	Height int
	Size   int64
}

// Extractor produces a poster image from a local video file.
type Extractor interface {
	Extract(ctx context.Context, request Request) (Result, error)
}

// Available reports whether the default extractor's tools are installed.
func Available() bool { return NewFFmpeg().Available() }
