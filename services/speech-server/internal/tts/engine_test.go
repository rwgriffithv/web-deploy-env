package tts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
)

func TestEngineSynthesizesOpus(t *testing.T) {
	dir := os.Getenv("SPEECH_TTS_MODEL_DIR")
	voice := os.Getenv("SPEECH_TTS_VOICE_ID")
	if voice == "" {
		voice = "en_US-ljspeech-medium"
	}
	if dir == "" {
		t.Skip("SPEECH_TTS_MODEL_DIR is not set")
	}
	if _, err := os.Stat(filepath.Join(dir, voice+".onnx")); err != nil {
		t.Skipf("TTS model is not available: %v", err)
	}
	if !audio.OpusAvailable {
		t.Skip("libopus is not available in this build")
	}
	engine, err := New(Config{
		ModelDir:         dir,
		VoiceID:          voice,
		Threads:          1,
		SentenceMaxChars: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	var payloads [][]byte
	var bytes int
	err = engine.Synthesize(context.Background(),
		"Hello from the speech server. This is a second sentence.",
		1.0, func(payload []byte) error {
			payloads = append(payloads, append([]byte(nil), payload...))
			bytes += len(payload)
			return nil
		})
	if errors.Is(err, audio.ErrOpusUnavailable) {
		t.Skip("libopus is not available in this build")
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(payloads) < 2 || bytes == 0 {
		t.Fatalf("frames = %d, bytes = %d", len(payloads), bytes)
	}
	// A 20 ms frame count bounds the full utterance; a callback-only
	// fragment would be much shorter than this text.
	if duration := time.Duration(len(payloads)) * 20 * time.Millisecond; duration < 2*time.Second || duration > 12*time.Second {
		t.Fatalf("streamed duration = %s for %d frames", duration, len(payloads))
	}
	decoder, err := audio.NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	for i, packet := range payloads {
		samples, duration, err := decoder.Decode(packet)
		if err != nil {
			t.Fatalf("decode frame %d: %v", i, err)
		}
		if duration != 20*time.Millisecond ||
			len(samples) != audio.SynthesisOpusFrameSamples {
			t.Fatalf("frame %d = %d samples in %s", i, len(samples), duration)
		}
	}
}

func TestPhonemizerVoice(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    string
		wantErr bool
	}{
		{name: "explicit", body: `{"espeak":{"voice":"en-us"}}`, want: "en-us"},
		{name: "trimmed", body: `{"espeak":{"voice":" en "}}`, want: "en"},
		{name: "default", body: `{}`, want: "en"},
		{name: "path", body: `{"espeak":{"voice":"../en"}}`, wantErr: true},
		{name: "backslash", body: `{"espeak":{"voice":"en\\us"}}`, wantErr: true},
		{name: "nul", body: `{"espeak":{"voice":"en\u0000"}}`, wantErr: true},
		{name: "too long", body: `{"espeak":{"voice":"` + strings.Repeat("a", 33) + `"}}`, wantErr: true},
		{name: "malformed", body: `{`, wantErr: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "voice.onnx.json")
			if err := os.WriteFile(path, []byte(test.body), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := phonemizerVoice(path)
			if test.wantErr {
				if err == nil {
					t.Fatalf("voice = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("voice = %q, want %q", got, test.want)
			}
		})
	}
}
