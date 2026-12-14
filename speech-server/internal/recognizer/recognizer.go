// Package recognizer wraps the sherpa-onnx streaming keyword spotter and
// online ASR recognizer. The engines are shared process-wide and are not
// documented as reentrant, so every call into one engine is serialized by a
// per-engine mutex; sessions own only their streams.
package recognizer

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/v2/sherpa_onnx"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/models"
)

const (
	// SampleRate is the fixed input sample rate of both engines. Callers
	// resample browser audio to this rate before feeding a stream.
	SampleRate = 16000
	// featureDim is the feature dimension of the pinned KWS/ASR models.
	featureDim = 80
	// warmUpSamples is 0.5 s of silence fed to each engine at startup.
	warmUpSamples = SampleRate / 2
	// sentinelKeyword reserves the shared spotter's only default keyword. The
	// spotter requires a keyword at creation, and every session stream replaces
	// the default list with its profile's compiled keywords via
	// NewKeywordStreamWithKeywords.
	sentinelKeyword = "<sos/eos> @sos_eos :3.0 #0.1"
	// sentinelScore and sentinelThreshold are the pinned model defaults. They
	// apply only to the sentinel; compiled profile lines carry their own live
	// score and threshold.
	sentinelScore     = 3.0
	sentinelThreshold = 0.1
)

// ErrStreamClosed reports an operation on a stream that was already closed.
var ErrStreamClosed = errors.New("recognizer stream closed")

// ErrEngineClosed reports stream creation after Engine.Close.
var ErrEngineClosed = errors.New("recognizer engine closed")

// ErrNoKeywords reports an empty compiled keyword line.
var ErrNoKeywords = errors.New("compiled keywords are empty")

// Config is the native engine configuration. KWS and ASR are validated model
// layouts from internal/models. Endpoint rules and thread/beam counts come from
// the process environment and are fixed for the engine's lifetime.
type Config struct {
	KWS models.Paths
	ASR models.Paths

	ModelThreads      int
	KWSMaxActivePaths int

	ASREndpointRule1 time.Duration
	ASREndpointRule2 time.Duration
	ASREndpointRule3 time.Duration
}

// validate checks that the required model file paths are present and that the
// native tuning values are usable. It performs no I/O; models.ValidateKWS/ASR
// own file existence checks.
func (c Config) validate() error {
	if err := validatePaths("kws", models.KWSModelFiles, c.KWS); err != nil {
		return err
	}
	if err := validatePaths("asr", models.ASRModelFiles, c.ASR); err != nil {
		return err
	}
	if c.ModelThreads <= 0 {
		return fmt.Errorf("model threads must be positive, got %d", c.ModelThreads)
	}
	if c.KWSMaxActivePaths <= 0 {
		return fmt.Errorf("KWS max active paths must be positive, got %d", c.KWSMaxActivePaths)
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

// Engine owns the shared KWS spotter and ASR recognizer. Close must be called
// after every stream created from it has been closed.
type Engine struct {
	spotterMu sync.Mutex
	spotter   *sherpa.KeywordSpotter

	asrMu      sync.Mutex
	recognizer *sherpa.OnlineRecognizer
}

// New validates the configuration, loads both engines, enables ASR endpoint
// detection, and warms each engine with a short silent buffer. A load failure
// is returned as an error; a partially loaded engine is freed.
func New(config Config) (*Engine, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	spotter := sherpa.NewKeywordSpotter(&sherpa.KeywordSpotterConfig{
		FeatConfig: sherpa.FeatureConfig{SampleRate: SampleRate, FeatureDim: featureDim},
		ModelConfig: sherpa.OnlineModelConfig{
			Transducer: sherpa.OnlineTransducerModelConfig{
				Encoder: config.KWS.Files["encoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx"],
				Decoder: config.KWS.Files["decoder-epoch-12-avg-2-chunk-16-left-64.onnx"],
				Joiner:  config.KWS.Files["joiner-epoch-12-avg-2-chunk-16-left-64.int8.onnx"],
			},
			Tokens:     config.KWS.Files["tokens.txt"],
			NumThreads: config.ModelThreads,
			Provider:   "cpu",
		},
		MaxActivePaths:    config.KWSMaxActivePaths,
		KeywordsBuf:       sentinelKeyword,
		KeywordsBufSize:   len(sentinelKeyword),
		KeywordsScore:     sentinelScore,
		KeywordsThreshold: sentinelThreshold,
	})
	if spotter == nil {
		return nil, fmt.Errorf("load KWS keyword spotter from %q: sherpa-onnx returned nil", config.KWS.Dir)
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
		sherpa.DeleteKeywordSpotter(spotter)
		return nil, fmt.Errorf("load ASR online recognizer from %q: sherpa-onnx returned nil", config.ASR.Dir)
	}
	engine := &Engine{spotter: spotter, recognizer: recognizer}
	engine.warmUp()
	return engine, nil
}

// seconds converts a duration to the float seconds the sherpa config expects.
func seconds(value time.Duration) float32 {
	return float32(value.Seconds())
}

// warmUp feeds silence through both engines so the first real stream does not
// pay lazy initialization costs. A warm-up that cannot run is fatal: the
// process cannot serve recognition without a working engine.
func (e *Engine) warmUp() {
	silence := make([]float32, warmUpSamples)

	e.spotterMu.Lock()
	stream := sherpa.NewKeywordStream(e.spotter)
	stream.AcceptWaveform(SampleRate, silence)
	for e.spotter.IsReady(stream) {
		e.spotter.Decode(stream)
	}
	e.spotter.GetResult(stream)
	e.spotter.Reset(stream)
	sherpa.DeleteOnlineStream(stream)
	e.spotterMu.Unlock()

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

// NewKWSStream creates a keyword stream that uses compiledKeywords instead of
// the spotter's sentinel default. compiledKeywords is the "/"-joined buffer
// produced by keywords.CompileBuffer.
func (e *Engine) NewKWSStream(compiledKeywords string) (*KWSStream, error) {
	if strings.TrimSpace(compiledKeywords) == "" {
		return nil, ErrNoKeywords
	}
	e.spotterMu.Lock()
	defer e.spotterMu.Unlock()
	if e.spotter == nil {
		return nil, ErrEngineClosed
	}
	return &KWSStream{
		engine: e,
		stream: sherpa.NewKeywordStreamWithKeywords(e.spotter, compiledKeywords),
	}, nil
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

// Close frees both engines. It is idempotent. Streams must be closed first.
func (e *Engine) Close() {
	e.spotterMu.Lock()
	if e.spotter != nil {
		sherpa.DeleteKeywordSpotter(e.spotter)
		e.spotter = nil
	}
	e.spotterMu.Unlock()

	e.asrMu.Lock()
	if e.recognizer != nil {
		sherpa.DeleteOnlineRecognizer(e.recognizer)
		e.recognizer = nil
	}
	e.asrMu.Unlock()
}

// KWSStream is one session's keyword stream. It is not shared between
// sessions; its mutex only makes Close safe against an in-flight call.
type KWSStream struct {
	mu     sync.Mutex
	engine *Engine
	stream *sherpa.OnlineStream
}

// AcceptWaveform feeds 16 kHz mono float32 samples. An empty slice is ignored
// because the C binding indexes samples[0].
func (s *KWSStream) AcceptWaveform(samples []float32) error {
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

// Decode drains every ready frame and returns the current keyword result since
// the last Reset. A non-empty keyword means the spotter fired; the caller must
// Reset the stream after handling the hit. Decode is a no-op on a closed
// stream.
func (s *KWSStream) Decode() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return "", false
	}
	engine := s.engine
	engine.spotterMu.Lock()
	defer engine.spotterMu.Unlock()
	if engine.spotter == nil {
		return "", false
	}
	for engine.spotter.IsReady(s.stream) {
		engine.spotter.Decode(s.stream)
	}
	result := engine.spotter.GetResult(s.stream)
	if result.Keyword == "" {
		return "", false
	}
	return result.Keyword, true
}

// Reset clears the keyword result and decoder state after a hit or a gap.
func (s *KWSStream) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return
	}
	engine := s.engine
	engine.spotterMu.Lock()
	defer engine.spotterMu.Unlock()
	if engine.spotter != nil {
		engine.spotter.Reset(s.stream)
	}
}

// Close frees the stream. It is idempotent.
func (s *KWSStream) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stream == nil {
		return
	}
	engine := s.engine
	engine.spotterMu.Lock()
	sherpa.DeleteOnlineStream(s.stream)
	engine.spotterMu.Unlock()
	s.stream = nil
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
