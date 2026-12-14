//go:build cgo && nolibopusfile

package audio

import (
	"fmt"

	"gopkg.in/hraban/opus.v2"
)

// OpusAvailable reports whether this build includes the Opus encoder.
const OpusAvailable = true

// OpusEncoder encodes 20 ms mono frames at 48 kHz. Opus encoding carries state
// across packets, so an encoder belongs to exactly one synthesis request and
// must never be shared.
type OpusEncoder struct {
	encoder *opus.Encoder
	packet  []byte
}

// NewOpusEncoder creates a 48 kHz mono voice encoder at the pinned bitrate and
// complexity.
func NewOpusEncoder() (*OpusEncoder, error) {
	encoder, err := opus.NewEncoder(SynthesisOpusSampleRate, 1, opus.AppVoIP)
	if err != nil {
		return nil, fmt.Errorf("audio: create opus encoder: %w", err)
	}
	if err := encoder.SetBitrate(SynthesisOpusBitrate); err != nil {
		return nil, fmt.Errorf("audio: set opus bitrate: %w", err)
	}
	if err := encoder.SetComplexity(SynthesisOpusComplexity); err != nil {
		return nil, fmt.Errorf("audio: set opus complexity: %w", err)
	}
	if err := encoder.SetMaxBandwidth(opus.Fullband); err != nil {
		return nil, fmt.Errorf("audio: set opus bandwidth: %w", err)
	}
	return &OpusEncoder{
		encoder: encoder,
		packet:  make([]byte, 4000),
	}, nil
}

// Encode encodes exactly one 20 ms frame and returns a new packet slice.
func (e *OpusEncoder) Encode(samples []float32) ([]byte, error) {
	if len(samples) != SynthesisOpusFrameSamples {
		return nil, fmt.Errorf("audio: opus frame has %d samples, want %d",
			len(samples), SynthesisOpusFrameSamples)
	}
	n, err := e.encoder.EncodeFloat32(samples, e.packet)
	if err != nil {
		return nil, fmt.Errorf("audio: encode opus frame: %w", err)
	}
	packet := make([]byte, n)
	copy(packet, e.packet[:n])
	return packet, nil
}
