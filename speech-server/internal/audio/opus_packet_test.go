package audio

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestPacketDurationFixtures(t *testing.T) {
	cases := map[string]time.Duration{
		"tone_10ms_48k_mono.opus":  10 * time.Millisecond,
		"tone_20ms_48k_mono.opus":  20 * time.Millisecond,
		"tone_60ms_48k_mono.opus":  60 * time.Millisecond,
		"tone_120ms_48k_mono.opus": 120 * time.Millisecond,
	}
	for name, want := range cases {
		packet, err := os.ReadFile("../../testdata/audio/" + name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := PacketDuration(packet)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want {
			t.Fatalf("%s duration = %s, want %s", name, got, want)
		}
	}
}

func TestPacketDurationRejectsOutOfBounds(t *testing.T) {
	cases := []struct {
		name string
		file string
		want error
	}{
		{"short", "tone_5ms_48k_mono.opus", ErrPacketTooShort},
		{"long", "tone_180ms_48k_mono.opus", ErrPacketTooLong},
	}
	for _, tc := range cases {
		packet, err := os.ReadFile("../../testdata/audio/" + tc.file)
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if _, err := PacketDuration(packet); !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if _, err := PacketDuration(nil); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("empty packet: err = %v, want %v", err, ErrMalformedPacket)
	}
}
