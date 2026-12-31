//go:build !cgo || !nolibopusfile

package audio

import "time"

// OpusDecoder is unavailable unless the binary is built with cgo and the
// nolibopusfile tag, which is the production build. The stub keeps pure-Go
// packages and the default test command buildable without libopus headers.
type OpusDecoder struct{}

// NewOpusDecoder reports that this build has no Opus decoder.
func NewOpusDecoder() (*OpusDecoder, error) { return nil, ErrOpusUnavailable }

// Decode reports that this build has no Opus decoder.
func (d *OpusDecoder) Decode(packet []byte) ([]float32, time.Duration, error) {
	return nil, 0, ErrOpusUnavailable
}
