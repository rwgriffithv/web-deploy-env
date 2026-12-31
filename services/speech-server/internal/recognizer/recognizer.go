// Package recognizer wraps the sherpa-onnx online ASR recognizer. The engine is
// shared process-wide and is not documented as reentrant, so every call into it
// is serialized by an engine mutex; sessions own only their streams.
package recognizer

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/v2/sherpa_onnx"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/models"
)

const (
	// SampleRate is the fixed input sample rate of the engine. Callers resample
	// browser audio to this rate before feeding a stream.
	SampleRate = 16000
	// featureDim is the feature dimension of the pinned ASR model.
	featureDim = 80
	// warmUpSamples is 0.5 s of silence fed to the engine at startup.
	warmUpSamples = SampleRate / 2
)

// ErrStreamClosed reports an operation on a stream that was already closed.
var ErrStreamClosed = errors.New("recognizer stream closed")

// ErrEngineClosed reports stream creation after Engine.Close.
var ErrEngineClosed = errors.New("recognizer engine closed")

// Config is the native engine configuration. ASR is a validated model layout
// from internal/models. Endpoint rules and thread counts come from the process
// environment and are fixed for the engine's lifetime.
type Config struct {
	ASR models.Paths

	ModelThreads     int
	ASREndpointRule1 time.Duration
	ASREndpointRule2 time.Duration
	ASREndpointRule3 time.Duration
}

// validate checks that the required model file paths are present and that the
// native tuning values are usable. It performs no I/O; models.ValidateASR owns
// file existence checks.
func (c Config) validate() error {
	if err := validatePaths("asr", models.ASRModelFiles, c.ASR); err != nil {
		return err
	}
	if c.ModelThreads <= 0 {
		return fmt.Errorf("model threads must be positive, got %d", c.ModelThreads)
	}
	if c.ASREndpointRule1 < 0 || c.ASREndpointRule2 < 0 || c.ASREndpointRule3 < 0 {
		return errors.New("ASR endpoint rules must not be negative")
	}
	return nil
}

func validatePaths(role string, required []string, paths models.Paths) error {
	for _, name := range required {
		if strings.TrimSpace(paths.Files[name]) == "" {
			return fmt.Errorf("%s model path %q is missing", role, name)
		}
	}
	return nil
}

// Engine owns the shared ASR recognizer. Close must be called after every
// stream created from it has been closed.
type Engine struct {
	asrMu      sync.Mutex
	recognizer *sherpa.OnlineRecognizer
}

// New validates the configuration, loads the engine, enables ASR endpoint
// detection, and warms it with a short silent buffer. A load failure is
// returned as an error; a partially loaded engine is freed.
func New(config Config) (*Engine, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	recognizer := sherpa.NewOnlineRecognizer(&sherpa.OnlineRecognizerConfig{
		FeatConfig: sherpa.FeatureConfig{SampleRate: SampleRate, FeatureDim: featureDim},
		ModelConfig: sherpa.OnlineModelConfig{
			Transducer: sherpa.OnlineTransducerModelConfig{
				Encoder: config.ASR.Files["encoder-epoch-99-avg-1.int8.onnx"],
				Decoder: config.ASR.Files["decoder-epoch-99-avg-1.onnx"],
				Joiner:  config.ASR.Files["joiner-epoch-99-avg-1.int8.onnx"],
			},
			Tokens:     config.ASR.Files["tokens.txt"],
			NumThreads: config.ModelThreads,
			Provider:   "cpu",
		},
		DecodingMethod:          "greedy_search",
		EnableEndpoint:          1,
		Rule1MinTrailingSilence: seconds(config.ASREndpointRule1),
		Rule2MinTrailingSilence: seconds(config.ASREndpointRule2),
		Rule3MinUtteranceLength: seconds(config.ASREndpointRule3),
	})
	if recognizer == nil {
		return nil, fmt.Errorf("load ASR online recognizer from %q: sherpa-onnx returned nil", config.ASR.Dir)
	}
	engine := &Engine{recognizer: recognizer}
	engine.warmUp()
	return engine, nil
}

// seconds converts a duration to the float seconds the sherpa config expects.
func seconds(value time.Duration) float32 {
	return float32(value.Seconds())
}

// warmUp feeds silence through the engine so the first real stream does not
// pay lazy initialization costs. A warm-up that cannot run is fatal: the
// process cannot serve recognition without a working engine.
func (e *Engine) warmUp() {
	silence := make([]float32, warmUpSamples)

	e.asrMu.Lock()
	onlineStream := sherpa.NewOnlineStream(e.recognizer)
	onlineStream.AcceptWaveform(SampleRate, silence)
	for e.recognizer.IsReady(onlineStream) {
		e.recognizer.Decode(onlineStream)
	}
	e.recognizer.GetResult(onlineStream)
	e.recognizer.Reset(onlineStream)
	sherpa.DeleteOnlineStream(onlineStream)
	e.asrMu.Unlock()
}

// NewASRStream creates an online ASR stream with endpoint detection enabled by
// the engine configuration.
func (e *Engine) NewASRStream() (*ASRStream, error) {
	e.asrMu.Lock()
	defer e.asrMu.Unlock()
	if e.recognizer == nil {
		return nil, ErrEngineClosed
	}
	return &ASRStream{engine: e, stream: sherpa.NewOnlineStream(e.recognizer)}, nil
}

// Close frees the engine. It is idempotent. Streams must be closed first.
func (e *Engine) Close() {
	e.asrMu.Lock()
	if e.recognizer != nil {
		sherpa.DeleteOnlineRecognizer(e.recognizer)
		e.recognizer = nil
	}
	e.asrMu.Unlock()
}

// ASRStream is one session's online ASR stream. It is not shared between
// sessions; its mutex only makes Close safe against an in-flight call.
type ASRStream struct {
	mu     sync.Mutex
	engine *Engine
	stream *sherpa.OnlineStream
}

// AcceptWaveform feeds 16 kHz mono float32 samples. An empty slice is ignored
// because the C binding indexes samples[0].
func (s *ASRStream) AcceptWaveform(samples []float32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return ErrStreamClosed
	}
	if len(samples) == 0 {
		return nil
	}
	s.stream.AcceptWaveform(SampleRate, samples)
	return nil
}

// Decode drains every ready frame and returns the current hypothesis. The text
// is the engine's raw output; the protocol layer owns transport hygiene.
func (s *ASRStream) Decode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return ""
	}
	engine := s.engine
	engine.asrMu.Lock()
	defer engine.asrMu.Unlock()
	if engine.recognizer == nil {
		return ""
	}
	for engine.recognizer.IsReady(s.stream) {
		engine.recognizer.Decode(s.stream)
	}
	result := engine.recognizer.GetResult(s.stream)
	if result == nil {
		return ""
	}
	return result.Text
}

// IsEndpoint reports whether the engine detected an utterance endpoint on this
// stream.
func (s *ASRStream) IsEndpoint() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return false
	}
	engine := s.engine
	engine.asrMu.Lock()
	defer engine.asrMu.Unlock()
	if engine.recognizer == nil {
		return false
	}
	return engine.recognizer.IsEndpoint(s.stream)
}

// Reset clears the hypothesis and endpoint state for a new segment.
func (s *ASRStream) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return
	}
	engine := s.engine
	engine.asrMu.Lock()
	defer engine.asrMu.Unlock()
	if engine.recognizer != nil {
		engine.recognizer.Reset(s.stream)
	}
}

// Close frees the stream. It is idempotent.
func (s *ASRStream) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return
	}
	engine := s.engine
	engine.asrMu.Lock()
	sherpa.DeleteOnlineStream(s.stream)
	engine.asrMu.Unlock()
	s.stream = nil
}
