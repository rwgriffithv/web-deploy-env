// Package audio owns the speech server's audio primitives: Opus decoding,
// PCM16 conversion, framing validation, and the 48 kHz -> 16 kHz resampler used
// before the recognition engines. All state is per session; the package has no
// global mutable state.
package audio

import (
	"errors"
	"time"
)

const (
	// OpusSampleRate is the sample rate of Opus input from the browser.
	OpusSampleRate = 48000
	// PCM16SampleRate is the sample rate of the PCM16 fallback input.
	PCM16SampleRate = 16000
	// EngineSampleRate is the sample rate the recognition engines consume.
	EngineSampleRate = 16000

	// PCM16FrameDuration is the only accepted PCM16 frame duration.
	PCM16FrameDuration = 20 * time.Millisecond
	// PCM16FrameBytes is one 20 ms mono frame at 16 kHz: 320 samples * 2.
	PCM16FrameBytes = PCM16SampleRate / 1000 * 20 * 2

	// MinPacketDuration and MaxPacketDuration bound one Opus packet. The
	// server measures the decoded duration; it never trusts a length field.
	MinPacketDuration = 10 * time.Millisecond
	MaxPacketDuration = 120 * time.Millisecond
)

var (
	// ErrMalformedPacket marks an empty, truncated, or otherwise invalid Opus
	// packet.
	ErrMalformedPacket = errors.New("malformed opus packet")
	// ErrPacketTooShort marks a valid Opus packet shorter than 10 ms.
	ErrPacketTooShort = errors.New("opus packet shorter than 10 ms")
	// ErrPacketTooLong marks a packet longer than 120 ms.
	ErrPacketTooLong = errors.New("opus packet longer than 120 ms")
	// ErrInvalidPCM16Frame marks a PCM16 frame that is not exactly 20 ms.
	ErrInvalidPCM16Frame = errors.New("invalid pcm16 frame")
	// ErrOpusUnavailable is returned by builds without cgo or without the
	// nolibopusfile tag. Production builds use both.
	ErrOpusUnavailable = errors.New("opus decoding unavailable: build with cgo and -tags nolibopusfile")
)
