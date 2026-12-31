package session

import (
	"errors"
	"math"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

const (
	// confirmationSilencePad flushes the ASR stream after the captured
	// utterance so trailing frames are decoded.
	confirmationSilencePad = 300 * time.Millisecond
	// confirmationFeedChunk bounds one ASR feed so the timeout and shutdown
	// checks run regularly.
	confirmationFeedChunk = 100 * time.Millisecond
	// confirmationPhraseMargin is added to the longest phrase estimate when
	// sizing the pre-hit ring.
	confirmationPhraseMargin = 500 * time.Millisecond
	// confirmationBudgetWindow is the sliding window of the per-session
	// confirmation budget.
	confirmationBudgetWindow = 10 * time.Second
	// confirmationResultQueue buffers one result per in-flight decode plus
	// late results from canceled decodes.
	confirmationResultQueue = 8
	// silentFramePeak is the peak absolute sample below which a post-hit frame
	// counts as silence for ending the confirmation window. 0.01 is about
	// -40 dBFS.
	silentFramePeak = 0.01
)

// errConfirmationTimeout marks a decode that exceeded the pinned timeout. It
// stays internal: the result is dropped and the transcript discarded.
var errConfirmationTimeout = errors.New("confirmation decode timed out")

// sampleRing is the fixed-capacity pre-hit buffer for one interrupt session.
// It is owned by the Run goroutine.
type sampleRing struct {
	buf  []float32
	pos  int
	full bool
}

// newSampleRing allocates a ring of capacity samples. A non-positive capacity
// returns nil, and every method is nil-safe.
func newSampleRing(capacity int) *sampleRing {
	if capacity <= 0 {
		return nil
	}
	return &sampleRing{buf: make([]float32, capacity)}
}

// capacity returns the ring size in 16 kHz samples.
func (r *sampleRing) capacity() int {
	if r == nil {
		return 0
	}
	return len(r.buf)
}

// write appends samples, overwriting the oldest audio once the ring is full.
func (r *sampleRing) write(samples []float32) {
	if r == nil || len(r.buf) == 0 {
		return
	}
	for len(samples) > 0 {
		n := copy(r.buf[r.pos:], samples)
		samples = samples[n:]
		r.pos += n
		if r.pos == len(r.buf) {
			r.pos = 0
			r.full = true
		}
	}
}

// appendTo appends the buffered audio oldest-first to dst.
func (r *sampleRing) appendTo(dst []float32) []float32 {
	if r == nil {
		return dst
	}
	if !r.full {
		return append(dst, r.buf[:r.pos]...)
	}
	dst = append(dst, r.buf[r.pos:]...)
	return append(dst, r.buf[:r.pos]...)
}

// reset discards the buffered audio.
func (r *sampleRing) reset() {
	if r == nil {
		return
	}
	r.pos = 0
	r.full = false
}

// ringCapacitySamples sizes the pre-hit buffer: the larger of the setting and
// the profile's longest phrase plus a margin, capped at the 10 s phrase limit.
func ringCapacitySamples(settingMs int, profile phrases.Profile) int {
	capacity := time.Duration(settingMs) * time.Millisecond
	if longest := profile.LongestPhraseDuration() + confirmationPhraseMargin; longest > capacity {
		capacity = longest
	}
	if capacity > phrases.MaxPhraseDuration {
		capacity = phrases.MaxPhraseDuration
	}
	if capacity <= 0 {
		return 0
	}
	return int(capacity * audio.EngineSampleRate / time.Second)
}

// confirmResult is one finished confirmation decode. It carries the generation
// it started in so a late result can be dropped after reset, gap, mode switch,
// or close.
type confirmResult struct {
	generation uint64
	hit        phraseHit
	audioMs    int64
	text       string
	err        error
}

// confirmPhrase starts the bounded post-hit window for one phrase hit. The
// monitor is reset in finalizeWindow, so the hit frame remains part of the
// capture and no duplicate detection can start a second window. A hit during
// an open window or an in-flight decode is suppressed, and the budget is
// charged only when a window starts.
func (s *Session) confirmPhrase(hit phraseHit) {
	if s.confirming {
		return
	}
	if s.decodePending {
		// Never queue a second decode behind the first; drop the pre-hit
		// audio so it cannot leak into a later confirmation.
		s.resetMonitor()
		s.ring.reset()
		return
	}
	now := time.Now()
	cutoff := now.Add(-confirmationBudgetWindow)
	kept := s.confirmTimes[:0]
	for _, at := range s.confirmTimes {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	s.confirmTimes = kept
	if len(s.confirmTimes) >= s.confirmBudget {
		s.confirmBudgetSuppressed.Add(1)
		s.resetMonitor()
		s.ring.reset()
		return
	}
	s.confirmTimes = append(s.confirmTimes, now)
	s.confirming = true
	s.windowHit = hit
	s.windowAudioMs = s.audioMs
	s.windowDeadline = now.Add(s.confirmWindow)
	s.postHitSamples = 0
	s.silentSamples = 0
	s.capture = s.ring.appendTo(nil)
}

// appendWindow adds one post-hit frame to the capture and tracks contiguous
// silence. The frame that fired the hit is already in the ring snapshot.
func (s *Session) appendWindow(samples []float32) {
	s.capture = append(s.capture, samples...)
	s.postHitSamples += len(samples)
	if frameSilent(samples) {
		s.silentSamples += len(samples)
		return
	}
	s.silentSamples = 0
}

// frameSilent reports whether every sample in the frame is below the silence
// peak.
func frameSilent(samples []float32) bool {
	for _, sample := range samples {
		if math.Abs(float64(sample)) >= silentFramePeak {
			return false
		}
	}
	return true
}

// windowComplete reports whether the post-hit window reached its maximum
// length or enough contiguous silence.
func (s *Session) windowComplete() bool {
	if s.postHitSamples >= int(s.confirmWindow*audio.EngineSampleRate/time.Second) {
		return true
	}
	return s.silentSamples >= int(s.confirmSilence*audio.EngineSampleRate/time.Second)
}

// finalizeWindow closes the window, resets the monitor, clears the ring so
// post-hit audio is never replayed into the reset stream, and starts one
// bounded ASR decode.
func (s *Session) finalizeWindow() {
	s.confirming = false
	capture := s.capture
	s.capture = nil
	hit := s.windowHit
	audioMs := s.windowAudioMs
	s.windowHit = phraseHit{}
	s.resetMonitor()
	s.ring.reset()
	s.startConfirmationDecode(hit, audioMs, capture)
}

// startConfirmationDecode runs one bounded ASR decode off the Run goroutine.
// The goroutine owns its ASR stream and the captured sample copy; the result is
// tagged with the generation it started in.
func (s *Session) startConfirmationDecode(hit phraseHit, audioMs int64, capture []float32) {
	generation := s.generation
	timeout := s.confirmTimeout
	s.decodePending = true
	s.decodeGeneration = generation
	s.confirmWG.Add(1)
	go func() {
		defer s.confirmWG.Done()
		stream, err := s.factory.newASR()
		if err != nil {
			s.deliverConfirmation(confirmResult{generation: generation, hit: hit, audioMs: audioMs, err: err})
			return
		}
		defer stream.Close()

		pad := int(confirmationSilencePad * audio.EngineSampleRate / time.Second)
		samples := make([]float32, 0, len(capture)+pad)
		samples = append(samples, capture...)
		samples = append(samples, make([]float32, pad)...)
		chunk := int(confirmationFeedChunk * audio.EngineSampleRate / time.Second)

		started := time.Now()
		for offset := 0; offset < len(samples); offset += chunk {
			end := offset + chunk
			if end > len(samples) {
				end = len(samples)
			}
			if err := stream.AcceptWaveform(samples[offset:end]); err != nil {
				s.deliverConfirmation(confirmResult{generation: generation, hit: hit, audioMs: audioMs, err: err})
				return
			}
			// Drain each bounded chunk so the shared ASR engine mutex is not
			// held for the whole capture while the monitor needs it.
			_ = stream.Decode()
			if time.Since(started) > timeout {
				s.deliverConfirmation(confirmResult{generation: generation, hit: hit, audioMs: audioMs, err: errConfirmationTimeout})
				return
			}
			select {
			case <-s.done:
				return
			default:
			}
		}
		text := stream.Decode()
		if time.Since(started) > timeout {
			s.deliverConfirmation(confirmResult{generation: generation, hit: hit, audioMs: audioMs, err: errConfirmationTimeout})
			return
		}
		s.deliverConfirmation(confirmResult{generation: generation, hit: hit, audioMs: audioMs, text: text})
	}()
}

// deliverConfirmation hands a result to the Run goroutine. A closed session
// drops it instead of blocking the goroutine.
func (s *Session) deliverConfirmation(result confirmResult) {
	select {
	case s.confirmResults <- result:
	case <-s.done:
	}
}

// handleConfirmationResult accepts one decode result only when it belongs to
// the current generation and the decode is still active. The transcript is
// matched and then discarded: it is never logged, stored, or emitted.
func (s *Session) handleConfirmationResult(result confirmResult) bool {
	if !s.decodePending || result.generation != s.generation || result.generation != s.decodeGeneration {
		return true
	}
	s.decodePending = false
	if result.err != nil || result.text == "" {
		if errors.Is(result.err, errConfirmationTimeout) {
			s.confirmTimeouts.Add(1)
		} else {
			s.confirmRejected.Add(1)
		}
		return true
	}
	if !phrases.ContainsPhrase(result.hit.phrase, result.text) {
		s.confirmRejected.Add(1)
		return true
	}
	s.confirmAccepted.Add(1)
	return s.emit(protocol.NewPhrase(s.interruptProfile.Profile.ID, result.hit.id, result.hit.phrase, result.audioMs))
}

// cancelConfirmation drops an open window and any pending decode. Callers
// advance the generation first, so a late result is stale.
func (s *Session) cancelConfirmation() {
	s.confirming = false
	s.capture = nil
	s.postHitSamples = 0
	s.silentSamples = 0
	s.windowHit = phraseHit{}
	s.windowAudioMs = 0
	s.windowDeadline = time.Time{}
	s.decodePending = false
	s.ring.reset()
}
