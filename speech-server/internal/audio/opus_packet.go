package audio

import (
	"fmt"
	"time"
)

// PacketDuration computes an Opus packet's duration from its TOC and frame
// count (RFC 6716 section 3.1). It validates the 10-120 ms bounds without
// decoding, so the session input queue can account for queued audio even in
// builds without the cgo decoder.
func PacketDuration(packet []byte) (time.Duration, error) {
	if len(packet) == 0 {
		return 0, fmt.Errorf("%w: empty packet", ErrMalformedPacket)
	}
	config := packet[0] >> 3
	frames := 0
	switch packet[0] & 0x3 {
	case 0:
		frames = 1
	case 1, 2:
		frames = 2
	case 3:
		if len(packet) < 2 {
			return 0, fmt.Errorf("%w: truncated code 3 packet", ErrMalformedPacket)
		}
		frames = int(packet[1] & 0x3F)
		if frames == 0 {
			return 0, fmt.Errorf("%w: code 3 packet has no frames", ErrMalformedPacket)
		}
	}
	total := frameDuration(config) * time.Duration(frames)
	if total < MinPacketDuration {
		return 0, fmt.Errorf("%w: got %s", ErrPacketTooShort, total)
	}
	if total > MaxPacketDuration {
		return 0, fmt.Errorf("%w: got %s", ErrPacketTooLong, total)
	}
	return total, nil
}

// frameDuration returns the duration of one frame for a TOC config value.
func frameDuration(config byte) time.Duration {
	ms := func(value float64) time.Duration {
		return time.Duration(value * float64(time.Millisecond))
	}
	switch {
	case config < 12: // SILK: 10, 20, 40, 60 ms
		return ms([]float64{10, 20, 40, 60}[config%4])
	case config < 16: // Hybrid: 10 or 20 ms
		return ms([]float64{10, 20}[config%2])
	default: // CELT: 2.5, 5, 10, 20 ms
		return ms([]float64{2.5, 5, 10, 20}[(config-16)%4])
	}
}
