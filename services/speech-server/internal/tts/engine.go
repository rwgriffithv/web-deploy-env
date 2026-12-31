// Package tts owns the Piper/VITS synthesis engine: model warm-up,
// phonemization, sentence chunking, resampling, and 20 ms Opus frames.
// The HTTP handler owns auth, limits, and the framed response.
package tts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	piper_phonemize "github.com/csukuangfj/piper-phonemize-go-linux"
	sherpa "github.com/k2-fsa/sherpa-onnx-go/v2/sherpa_onnx"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/models"
)

// Sink receives one transport audio frame: one Opus packet.
type Sink func(payload []byte) error

var (
	// ErrSynthesis reports a model or phonemizer failure.
	ErrSynthesis = errors.New("tts synthesis failed")
	// ErrClosed reports use after Close.
	ErrClosed = errors.New("tts engine closed")
)

// Config is the process-level TTS configuration.
type Config struct {
	ModelDir         string
	VoiceID          string
	Threads          int
	SentenceMaxChars int
}

// Engine loads one Piper/VITS voice and serializes synthesis. sherpa-onnx
// OfflineTts is not safe for concurrent generation, so every request holds mu.
type Engine struct {
	mu              sync.Mutex
	tts             *sherpa.OfflineTts
	phonemizerVoice string
	sentenceMax     int
	closed          bool
}

// New validates the model files, initializes espeak-ng, loads the model, and
// runs one warm-up synthesis. A failure is fatal to the caller: the release
// service must not report healthy without TTS.
func New(cfg Config) (*Engine, error) {
	paths, err := models.ValidateTTS(cfg.ModelDir, cfg.VoiceID)
	if err != nil {
		return nil, err
	}
	if cfg.Threads < 1 {
		return nil, fmt.Errorf("tts: threads must be at least 1")
	}
	if cfg.SentenceMaxChars < 1 {
		return nil, fmt.Errorf("tts: sentence max chars must be at least 1")
	}
	if code := piper_phonemize.Initialize(paths.DataDir); code < 0 {
		return nil, fmt.Errorf("%w: espeak-ng initialization failed", ErrSynthesis)
	}
	voice, err := phonemizerVoice(paths.Config)
	if err != nil {
		return nil, err
	}
	tts := sherpa.NewOfflineTts(&sherpa.OfflineTtsConfig{
		Model: sherpa.OfflineTtsModelConfig{
			Vits: sherpa.OfflineTtsVitsModelConfig{
				Model:  paths.Model,
				Tokens: paths.Tokens,
			},
			NumThreads: cfg.Threads,
		},
	})
	if tts == nil {
		return nil, fmt.Errorf("%w: load model", ErrSynthesis)
	}
	if rate := tts.SampleRate(); rate != audio.SynthesisInputSampleRate {
		sherpa.DeleteOfflineTts(tts)
		return nil, fmt.Errorf("%w: model sample rate %d, want %d",
			ErrSynthesis, rate, audio.SynthesisInputSampleRate)
	}
	if speakers := tts.NumSpeakers(); speakers != 1 {
		sherpa.DeleteOfflineTts(tts)
		return nil, fmt.Errorf("%w: model has %d speakers, want 1",
			ErrSynthesis, speakers)
	}
	engine := &Engine{
		tts:             tts,
		phonemizerVoice: voice,
		sentenceMax:     cfg.SentenceMaxChars,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := engine.generateChunk(ctx, "Hello.", 1.0); err != nil {
		sherpa.DeleteOfflineTts(tts)
		return nil, fmt.Errorf("%w: warm-up: %v", ErrSynthesis, err)
	}
	return engine, nil
}

func phonemizerVoice(configPath string) (string, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("tts: read model config: %w", err)
	}
	var meta struct {
		Espeak struct {
			Voice string `json:"voice"`
		} `json:"espeak"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", fmt.Errorf("tts: parse model config: %w", err)
	}
	voice := strings.TrimSpace(meta.Espeak.Voice)
	if voice == "" {
		voice = "en"
	}
	if strings.ContainsAny(voice, "/\\\x00") || len(voice) > 32 {
		return "", fmt.Errorf("tts: invalid espeak voice %q", voice)
	}
	return voice, nil
}

// Close releases the native model. It is idempotent.
func (e *Engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	e.closed = true
	if e.tts != nil {
		sherpa.DeleteOfflineTts(e.tts)
		e.tts = nil
	}
}

// Synthesize streams one request. It splits the text into sentence-sized
// chunks, synthesizes each chunk, resamples to 48 kHz Opus, and calls sink for
// every 20 ms frame. Cancellation is checked in the native generation callback
// and between chunks.
func (e *Engine) Synthesize(ctx context.Context, text string, speed float64, sink Sink) error {
	if sink == nil {
		return errors.New("tts: sink is required")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.tts == nil {
		return ErrClosed
	}
	chunks := SplitText(text, e.sentenceMax)
	if len(chunks) == 0 {
		return fmt.Errorf("%w: empty text", ErrSynthesis)
	}
	resampler, err := audio.NewSynthesisResampler()
	if err != nil {
		return err
	}
	encoder, err := audio.NewOpusEncoder()
	if err != nil {
		return err
	}
	frames := newFrameBuffer(audio.SynthesisOpusFrameSamples)
	emitFrame := func(samples []float32) error {
		packet, err := encoder.Encode(samples)
		if err != nil {
			return err
		}
		return sink(packet)
	}
	writeSamples := func(samples []float32) error {
		return frames.Write(samples, emitFrame)
	}
	for _, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		samples, err := e.generateChunk(ctx, chunk, speed)
		if err != nil {
			return err
		}
		if err := writeSamples(resampler.Process(samples)); err != nil {
			return err
		}
	}
	if err := writeSamples(resampler.Flush()); err != nil {
		return err
	}
	return frames.Flush(emitFrame)
}

// generateChunk phonemizes one chunk and runs the native generator. The
// callback stops generation when the request is canceled.
func (e *Engine) generateChunk(ctx context.Context, text string, speed float64) ([]float32, error) {
	result := piper_phonemize.Phonemize(text, e.phonemizerVoice)
	if result == nil {
		return nil, fmt.Errorf("%w: phonemize", ErrSynthesis)
	}
	defer piper_phonemize.DeletePhonemizeResult(result)
	codepoints := make([][]int32, 0, result.GetNumSentences())
	for i := 0; i < result.GetNumSentences(); i++ {
		phonemes := result.GetPhonemes(i)
		if len(phonemes) == 0 {
			continue
		}
		sentence := make([]int32, len(phonemes))
		for j, phoneme := range phonemes {
			sentence[j] = int32(phoneme)
		}
		codepoints = append(codepoints, sentence)
	}
	if len(codepoints) == 0 {
		return nil, fmt.Errorf("%w: no phonemes", ErrSynthesis)
	}
	// The callback is used only to stop native generation when the request
	// is canceled. The returned GeneratedAudio is the complete chunk, so it
	// is not duplicated into a second slice.
	generated := e.tts.GenerateWithConfig("", &sherpa.GenerationConfig{
		Speed:             float32(speed),
		PhonemeCodepoints: codepoints,
	}, func([]float32, float32) bool {
		return ctx.Err() == nil
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if generated == nil || len(generated.Samples) == 0 {
		return nil, fmt.Errorf("%w: no audio", ErrSynthesis)
	}
	return generated.Samples, nil
}
