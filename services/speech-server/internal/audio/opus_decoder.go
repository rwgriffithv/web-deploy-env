//go:build cgo && nolibopusfile

package audio

import (
	"errors"
	"fmt"
	"time"

	"gopkg.in/hraban/opus.v2"
)

// OpusDecoder decodes 48 kHz mono Opus packets. Opus decoding carries state
// across packets, so a decoder belongs to exactly one session and must never be
// shared.
type OpusDecoder struct {
	decoder *opus.Decoder
	pcm     []float32
}

// NewOpusDecoder creates a per-session 48 kHz mono decoder.
func NewOpusDecoder() (*OpusDecoder, error) {
	decoder, err := opus.NewDecoder(OpusSampleRate, 1)
	if err != nil {
		return nil, fmt.Errorf("audio: create opus decoder: %w", err)
	}
	maxSamples := OpusSampleRate / 1000 * int(MaxPacketDuration/time.Millisecond)
	return &OpusDecoder{decoder: decoder, pcm: make([]float32, maxSamples)}, nil
}

// Decode decodes one Opus packet into mono float32 samples at 48 kHz and
// returns the measured packet duration. Packets outside 10-120 ms and packets
// libopus rejects are errors.
func (d *OpusDecoder) Decode(packet []byte) ([]float32, time.Duration, error) {
	expected, err := PacketDuration(packet)
	if err != nil {
		return nil, 0, err
	}
	n, err := d.decoder.DecodeFloat32(packet, d.pcm)
	if err != nil {
		if errors.Is(err, opus.ErrBufferTooSmall) {
			return nil, 0, fmt.Errorf("%w: %v", ErrPacketTooLong, err)
		}
		return nil, 0, fmt.Errorf("%w: %v", ErrMalformedPacket, err)
	}
	if n <= 0 {
		return nil, 0, fmt.Errorf("%w: decoded no samples", ErrMalformedPacket)
	}
	duration := time.Duration(n) * time.Second / OpusSampleRate
	if duration != expected {
		return nil, 0, fmt.Errorf("%w: header says %s, decoded %s", ErrMalformedPacket, expected, duration)
	}
	// The decoder buffer is reused by the next packet, so hand the caller its
	// own copy. A session decodes serially, but callers may retain samples in a
	// ring buffer or a confirmation window.
	samples := make([]float32, n)
	copy(samples, d.pcm[:n])
	return samples, duration, nil
}
