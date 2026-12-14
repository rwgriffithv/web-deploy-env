//go:build cgo && nolibopusfile

package audio

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestOpusDecodeFixtureDurationAndLevel(t *testing.T) {
	decoder, err := NewOpusDecoder()
	if err != nil {
		t.Fatalf("NewOpusDecoder: %v", err)
	}
	samples, duration, err := decoder.Decode(readFixture(t, "tone_20ms_48k_mono.opus"))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if duration != 20*time.Millisecond {
		t.Fatalf("duration = %s, want 20ms", duration)
	}
	if len(samples) != OpusSampleRate/1000*20 {
		t.Fatalf("got %d samples, want %d", len(samples), OpusSampleRate/1000*20)
	}
	level := rms(samples)
	if level < 0.1 || level > 0.5 {
		t.Fatalf("decoded RMS = %.4f, want a 0.4-amplitude tone", level)
	}
}

func TestOpusDecodeFramingBoundaries(t *testing.T) {
	tests := []struct {
		fixture  string
		duration time.Duration
	}{
		{"tone_10ms_48k_mono.opus", 10 * time.Millisecond},
		{"tone_20ms_48k_mono.opus", 20 * time.Millisecond},
		{"tone_60ms_48k_mono.opus", 60 * time.Millisecond},
		{"tone_120ms_48k_mono.opus", 120 * time.Millisecond},
	}
	for _, test := range tests {
		t.Run(test.fixture, func(t *testing.T) {
			decoder, err := NewOpusDecoder()
			if err != nil {
				t.Fatalf("NewOpusDecoder: %v", err)
			}
			samples, duration, err := decoder.Decode(readFixture(t, test.fixture))
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if duration != test.duration {
				t.Fatalf("duration = %s, want %s", duration, test.duration)
			}
			want := OpusSampleRate / 1000 * int(test.duration/time.Millisecond)
			if len(samples) != want {
				t.Fatalf("got %d samples, want %d", len(samples), want)
			}
		})
	}
}

func TestOpusDecodeRejectsOutOfBoundsDuration(t *testing.T) {
	decoder, err := NewOpusDecoder()
	if err != nil {
		t.Fatalf("NewOpusDecoder: %v", err)
	}
	if _, _, err := decoder.Decode(readFixture(t, "tone_5ms_48k_mono.opus")); !errors.Is(err, ErrPacketTooShort) {
		t.Fatalf("5ms packet: err = %v, want ErrPacketTooShort", err)
	}
	if _, _, err := decoder.Decode(readFixture(t, "tone_180ms_48k_mono.opus")); !errors.Is(err, ErrPacketTooLong) {
		t.Fatalf("180ms packet: err = %v, want ErrPacketTooLong", err)
	}
}

func TestOpusDecodeRejectsMalformedPacket(t *testing.T) {
	decoder, err := NewOpusDecoder()
	if err != nil {
		t.Fatalf("NewOpusDecoder: %v", err)
	}
	tests := map[string][]byte{
		"empty":           nil,
		"truncated-code3": {0x03},
		"zero-frames":     {0x03, 0x00},
		"length-overrun":  {0x03, 0x82, 0xFD, 0x00},
	}
	for name, packet := range tests {
		t.Run(name, func(t *testing.T) {
			if _, _, err := decoder.Decode(packet); !errors.Is(err, ErrMalformedPacket) {
				t.Fatalf("err = %v, want ErrMalformedPacket", err)
			}
		})
	}
}
