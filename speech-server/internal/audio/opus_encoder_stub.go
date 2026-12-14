//go:build !cgo || !nolibopusfile

package audio

// OpusAvailable reports whether this build includes the Opus encoder.
const OpusAvailable = false

// OpusEncoder is unavailable unless the binary is built with cgo and the
// nolibopusfile tag, which is the production build. The stub keeps pure-Go
// packages and the default test command buildable without libopus headers.
type OpusEncoder struct{}

// NewOpusEncoder reports that this build has no Opus encoder.
func NewOpusEncoder() (*OpusEncoder, error) { return nil, ErrOpusUnavailable }

// Encode reports that this build has no Opus encoder.
func (e *OpusEncoder) Encode([]float32) ([]byte, error) { return nil, ErrOpusUnavailable }
