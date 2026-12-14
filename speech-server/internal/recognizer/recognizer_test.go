package recognizer

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/models"
)

func validPaths(role string, required []string) models.Paths {
	files := make(map[string]string, len(required))
	for _, name := range required {
		files[name] = filepath.Join("/fake", role, name)
	}
	return models.Paths{Dir: filepath.Join("/fake", role), Files: files}
}

func validConfig() Config {
	return Config{
		KWS:               validPaths("kws", models.KWSModelFiles),
		ASR:               validPaths("asr", models.ASRModelFiles),
		ModelThreads:      1,
		KWSMaxActivePaths: 4,
		ASREndpointRule1:  2400 * time.Millisecond,
		ASREndpointRule2:  1200 * time.Millisecond,
		ASREndpointRule3:  20 * time.Second,
	}
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{
			name:   "missing kws paths",
			mutate: func(c *Config) { c.KWS = models.Paths{} },
			want:   "kws model path",
		},
		{
			name: "missing kws file entry",
			mutate: func(c *Config) {
				delete(c.KWS.Files, "tokens.txt")
			},
			want: "kws model path \"tokens.txt\"",
		},
		{
			name:   "missing asr paths",
			mutate: func(c *Config) { c.ASR = models.Paths{} },
			want:   "asr model path",
		},
		{
			name:   "zero model threads",
			mutate: func(c *Config) { c.ModelThreads = 0 },
			want:   "model threads must be positive",
		},
		{
			name:   "zero kws active paths",
			mutate: func(c *Config) { c.KWSMaxActivePaths = 0 },
			want:   "KWS max active paths must be positive",
		},
		{
			name:   "negative endpoint rule",
			mutate: func(c *Config) { c.ASREndpointRule2 = -time.Millisecond },
			want:   "ASR endpoint rules must not be negative",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := validConfig()
			tc.mutate(&config)
			engine, err := New(config)
			if err == nil {
				engine.Close()
				t.Fatal("New succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestEngineWithoutModels(t *testing.T) {
	var engine Engine
	if _, err := engine.NewKWSStream(""); !errors.Is(err, ErrNoKeywords) {
		t.Errorf("NewKWSStream(empty) error = %v, want ErrNoKeywords", err)
	}
	if _, err := engine.NewKWSStream("▁HE LL O @hello :3.0 #0.1"); !errors.Is(err, ErrEngineClosed) {
		t.Errorf("NewKWSStream(line) error = %v, want ErrEngineClosed", err)
	}
	if _, err := engine.NewASRStream(); !errors.Is(err, ErrEngineClosed) {
		t.Errorf("NewASRStream() error = %v, want ErrEngineClosed", err)
	}
	var kwsStream KWSStream
	if err := kwsStream.AcceptWaveform([]float32{0}); !errors.Is(err, ErrStreamClosed) {
		t.Errorf("closed KWS AcceptWaveform error = %v, want ErrStreamClosed", err)
	}
	if keyword, hit := kwsStream.Decode(); hit || keyword != "" {
		t.Errorf("closed KWS Decode = (%q, %v), want (\"\", false)", keyword, hit)
	}
	kwsStream.Reset()
	kwsStream.Close()
	var asrStream ASRStream
	if err := asrStream.AcceptWaveform([]float32{0}); !errors.Is(err, ErrStreamClosed) {
		t.Errorf("closed ASR AcceptWaveform error = %v, want ErrStreamClosed", err)
	}
	if text := asrStream.Decode(); text != "" {
		t.Errorf("closed ASR Decode = %q, want empty", text)
	}
	if asrStream.IsEndpoint() {
		t.Error("closed ASR IsEndpoint = true, want false")
	}
	asrStream.Reset()
	asrStream.Close()
	engine.Close()
	engine.Close()
}

// readWAV reads a 16 kHz mono 16-bit PCM WAV file and converts it to float32
// samples in [-1, 1). The model test WAVs use this format.
func readWAV(t *testing.T, path string) []float32 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read WAV %q: %v", path, err)
	}
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		t.Fatalf("%q is not a RIFF/WAVE file", path)
	}
	var (
		format     uint16
		channels   uint16
		sampleRate uint32
		bits       uint16
		samples    []float32
	)
	for offset := 12; offset+8 <= len(data); {
		id := string(data[offset : offset+4])
		size := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		body := data[offset+8:]
		if size > len(body) {
			t.Fatalf("WAV %q chunk %q size %d exceeds file", path, id, size)
		}
		switch id {
		case "fmt ":
			if size < 16 {
				t.Fatalf("WAV %q fmt chunk is too short", path)
			}
			format = binary.LittleEndian.Uint16(body[0:2])
			channels = binary.LittleEndian.Uint16(body[2:4])
			sampleRate = binary.LittleEndian.Uint32(body[4:8])
			bits = binary.LittleEndian.Uint16(body[14:16])
		case "data":
			if format != 1 || channels != 1 || bits != 16 || int(sampleRate) != SampleRate {
				t.Fatalf("WAV %q must be 16 kHz mono 16-bit PCM (format=%d channels=%d rate=%d bits=%d)",
					path, format, channels, sampleRate, bits)
			}
			samples = make([]float32, size/2)
			for i := range samples {
				samples[i] = float32(int16(binary.LittleEndian.Uint16(body[2*i:]))) / 32768
			}
		}
		offset += 8 + size + size%2
	}
	if samples == nil {
		t.Fatalf("WAV %q has no data chunk", path)
	}
	return samples
}

func modelEngine(t *testing.T) (*Engine, models.Paths, models.Paths) {
	t.Helper()
	kwsDir := os.Getenv("SPEECH_KWS_MODEL_DIR")
	asrDir := os.Getenv("SPEECH_ASR_MODEL_DIR")
	if kwsDir == "" || asrDir == "" {
		t.Skip("SPEECH_KWS_MODEL_DIR and SPEECH_ASR_MODEL_DIR are not set")
	}
	kwsPaths, err := models.ValidateKWS(kwsDir)
	if err != nil {
		t.Fatalf("validate KWS model: %v", err)
	}
	asrPaths, err := models.ValidateASR(asrDir)
	if err != nil {
		t.Fatalf("validate ASR model: %v", err)
	}
	engine, err := New(Config{
		KWS:               kwsPaths,
		ASR:               asrPaths,
		ModelThreads:      1,
		KWSMaxActivePaths: 4,
		ASREndpointRule1:  2400 * time.Millisecond,
		ASREndpointRule2:  1200 * time.Millisecond,
		ASREndpointRule3:  20 * time.Second,
	})
	if err != nil {
		t.Fatalf("load engines: %v", err)
	}
	t.Cleanup(engine.Close)
	return engine, kwsPaths, asrPaths
}

func TestModelBackedStreams(t *testing.T) {
	engine, kwsPaths, asrPaths := modelEngine(t)

	t.Run("kws", func(t *testing.T) {
		compiler, err := keywords.NewCompiler(kwsPaths.Files["bpe.model"], kwsPaths.Files["tokens.txt"])
		if err != nil {
			t.Fatalf("load keyword compiler: %v", err)
		}
		buffer, err := compiler.Compile(keywords.Profile{
			ID:       "test",
			Label:    "Test",
			Purpose:  "command",
			Match:    keywords.MatchStandalone,
			Confirm:  keywords.ConfirmNone,
			Enabled:  true,
			Keywords: []string{"light up"},
		}, 3.0, 0.1)
		if err != nil {
			t.Fatalf("compile keyword profile: %v", err)
		}
		stream, err := engine.NewKWSStream(buffer.String())
		if err != nil {
			t.Fatalf("create KWS stream: %v", err)
		}
		defer stream.Close()
		if err := stream.AcceptWaveform(nil); err != nil {
			t.Fatalf("accept empty samples: %v", err)
		}

		wavPath := filepath.Join(kwsPaths.Dir, "test_wavs", "0.wav")
		if _, err := os.Stat(wavPath); err != nil {
			t.Skipf("KWS test WAV unavailable: %v", err)
		}
		samples := readWAV(t, wavPath)
		var hit string
		for offset := 0; offset < len(samples) && hit == ""; offset += 1600 {
			end := min(offset+1600, len(samples))
			if err := stream.AcceptWaveform(samples[offset:end]); err != nil {
				t.Fatalf("feed KWS samples: %v", err)
			}
			keyword, detected := stream.Decode()
			if detected {
				hit = keyword
			}
		}
		if hit == "" {
			t.Fatal("no keyword hit for \"light up\" in the KWS test WAV")
		}
		if strings.Contains(strings.ToLower(hit), "sos") || strings.Contains(strings.ToLower(hit), "eos") {
			t.Errorf("detected sentinel keyword %q instead of a profile keyword", hit)
		}
		t.Logf("detected keyword %q", hit)
		stream.Reset()
		if keyword, detected := stream.Decode(); detected || keyword != "" {
			t.Errorf("after Reset Decode = (%q, %v), want (\"\", false)", keyword, detected)
		}
	})

	t.Run("asr", func(t *testing.T) {
		stream, err := engine.NewASRStream()
		if err != nil {
			t.Fatalf("create ASR stream: %v", err)
		}
		defer stream.Close()
		if err := stream.AcceptWaveform(nil); err != nil {
			t.Fatalf("accept empty samples: %v", err)
		}

		wavPath := filepath.Join(asrPaths.Dir, "test_wavs", "0.wav")
		if _, err := os.Stat(wavPath); err != nil {
			t.Skipf("ASR test WAV unavailable: %v", err)
		}
		samples := readWAV(t, wavPath)
		var text string
		for offset := 0; offset < len(samples); offset += 3200 {
			end := min(offset+3200, len(samples))
			if err := stream.AcceptWaveform(samples[offset:end]); err != nil {
				t.Fatalf("feed ASR samples: %v", err)
			}
			if decoded := stream.Decode(); decoded != "" {
				text = decoded
			}
		}
		if text == "" {
			t.Fatal("ASR returned no text for the test WAV")
		}
		t.Logf("ASR text %q", text)

		silence := make([]float32, SampleRate)
		endpoint := false
		for range 4 {
			if err := stream.AcceptWaveform(silence); err != nil {
				t.Fatalf("feed silence: %v", err)
			}
			stream.Decode()
			if stream.IsEndpoint() {
				endpoint = true
				break
			}
		}
		if !endpoint {
			t.Error("ASR did not report an endpoint after trailing silence")
		}
		stream.Reset()
		if stream.IsEndpoint() {
			t.Error("ASR IsEndpoint = true after Reset")
		}
		if decoded := stream.Decode(); decoded != "" {
			t.Errorf("ASR Decode after Reset = %q, want empty", decoded)
		}
	})
}
