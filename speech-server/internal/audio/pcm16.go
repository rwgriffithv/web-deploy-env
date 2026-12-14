package audio

import (
	"encoding/binary"
	"fmt"
)

// DecodePCM16 validates one PCM16 fallback frame and converts it to mono
// float32 samples in [-1,1). Exactly 20 ms at 16 kHz mono (640 bytes) is
// required.
func DecodePCM16(frame []byte) ([]float32, error) {
	if len(frame) != PCM16FrameBytes {
		return nil, fmt.Errorf("%w: got %d bytes, want %d", ErrInvalidPCM16Frame, len(frame), PCM16FrameBytes)
	}
	samples := make([]float32, len(frame)/2)
	for i := range samples {
		value := int16(binary.LittleEndian.Uint16(frame[2*i:]))
		samples[i] = float32(value) / 32768
	}
	return samples, nil
}
