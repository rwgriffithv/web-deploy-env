// Package session owns one recognition connection: its capability grants, one
// active recognition mode, the ordered input queue, the audio pipeline, and the
// STT/interrupt/phrases stream lifecycle. It emits protocol events and never
// logs or stores audio or transcript text. The Manager is the only
// process-global state.
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/recognizer"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
)

const (
	// eventQueueSize bounds the events waiting for the WebSocket writer. A
	// full event queue closes the session with queue_overflow.
	eventQueueSize = 64
	// maxQueueEntries caps the input queue regardless of settings.
	maxQueueEntries = 4096
	// minQueueEntries keeps the queue usable for very small audio budgets.
	minQueueEntries = 4
	// monitorIntervalSamples is 100 ms of 16 kHz audio. The monitor decodes
	// after this much audio rather than on a wall clock so bursty input and
	// tests see the same cadence as realtime capture.
	monitorIntervalSamples = audio.EngineSampleRate / 10
)

// Options configures one session. Grants are already verified by authcap; New
// re-checks the cross-grant rules (shared identity, one purpose each, mode and
// profile authorization) because those involve more than one token.
type Options struct {
	// ID is the session identifier reported in ready events.
	ID string
	// Subject is the shared capability subject (user:<id>).
	Subject string
	// Grants are the verified stream capabilities: one speech_stt, one
	// speech_interrupt, and/or one speech_phrases.
	Grants []*authcap.StreamGrant
	// JTIs are the presented token identifiers. They must match the grants.
	JTIs []string
	// Registry is the process-local active-session registry used by unit
	// tests and single-process fallbacks.
	Registry *authcap.Registry
	// Claims is the shared PostgreSQL capability claim store. Production
	// replicas must set Claims so active JTI ownership is cross-replica.
	Claims *store.Store
	// Settings is the live policy store.
	Settings *settings.Store
	// Engine is the shared recognizer. It is required unless a test injects
	// factory.
	Engine *recognizer.Engine
	// Manager enforces the global and per-subject session caps.
	Manager *Manager
	// InterruptProfile is the pinned snapshot for a presented
	// speech_interrupt grant. The handshake resolves existence, enabled state,
	// and validity before session creation.
	InterruptProfile *ProfileSnapshot
	// PhrasesProfile is the pinned snapshot for a presented speech_phrases
	// grant. The handshake resolves existence, enabled state, and validity
	// before session creation.
	PhrasesProfile *ProfileSnapshot
	// Start is the validated client hello.
	Start protocol.StartMessage

	// factory is a test seam. Production leaves it nil so Engine is used.
	factory streamFactory
}

// Session is one recognition connection. New prepares it, Run owns the
// ordered decode loop, Submit feeds it, and Close releases it. Events is closed
// after Run returns.
type Session struct {
	id      string
	subject string
	jtis    []string

	registry    *authcap.Registry
	claims      *store.Store
	claimOwner  string
	claimToken  string
	sessionKey  string
	claimsJTI   []string
	lastRenewal atomic.Int64
	manager     *Manager
	factory     streamFactory

	sttGrant         *authcap.StreamGrant
	interruptGrant   *authcap.StreamGrant
	phrasesGrant     *authcap.StreamGrant
	interruptProfile *ProfileSnapshot
	phrasesProfile   *ProfileSnapshot
	modes            []protocol.Mode

	start                   protocol.StartMessage
	inputs                  chan Input
	events                  chan protocol.ServerEvent
	done                    chan struct{}
	lastActivity            atomic.Int64
	maxFrameBytes           int
	maxQueuedAudio          int64
	queuedAudioMs           atomic.Int64
	monitorCandidates       atomic.Int64
	confirmAccepted         atomic.Int64
	confirmRejected         atomic.Int64
	confirmTimeouts         atomic.Int64
	confirmBudgetSuppressed atomic.Int64
	monitorDecodeMax        atomic.Int64
	modeSwitchLimit         int
	partialInterval         time.Duration
	idleTimeout             time.Duration
	durationCap             time.Duration
	durationCode            protocol.ErrorCode
	startedAt               time.Time

	// Confirmation policy is pinned at creation like the limits above.
	confirmTimeout time.Duration
	confirmWindow  time.Duration
	confirmSilence time.Duration
	confirmBudget  int
	confirmResults chan confirmResult
	// confirmWG tracks decode goroutines so release waits for them after done
	// is closed.
	confirmWG sync.WaitGroup

	mu          sync.Mutex
	state       lifecycle
	runDone     chan struct{}
	stopOnce    sync.Once
	releaseOnce sync.Once

	// Fields below belong to the Run goroutine after Run starts.
	mode             protocol.Mode
	asr              asrStream
	opus             *audio.OpusDecoder
	resampler        *audio.Resampler48to16
	audioMs          int64
	lastPartial      string
	lastPartialAt    time.Time
	monitorPending   int
	pendingMonitor   string
	generation       uint64
	switchTimes      []time.Time
	runStart         time.Time
	durationDeadline time.Time

	// Pre-hit ring and confirmation window state. Only the Run goroutine
	// touches these after Run starts; the ring is nil only when the session
	// has no pinned interrupt profile. Phrases mode never touches them.
	ring             *sampleRing
	confirming       bool
	capture          []float32
	postHitSamples   int
	silentSamples    int
	windowHit        phraseHit
	windowAudioMs    int64
	windowDeadline   time.Time
	decodePending    bool
	decodeGeneration uint64
	confirmTimes     []time.Time
}

// MonitorStats is the non-sensitive interrupt accounting for one session. It
// never contains audio or transcript text.
type MonitorStats struct {
	Candidates              int64
	ConfirmAccepted         int64
	ConfirmRejected         int64
	ConfirmTimeouts         int64
	ConfirmBudgetSuppressed int64
	MaxDecodeMs             int64
}

// Stats returns a snapshot of the session's interrupt counters.
func (s *Session) Stats() MonitorStats {
	return MonitorStats{
		Candidates:              s.monitorCandidates.Load(),
		ConfirmAccepted:         s.confirmAccepted.Load(),
		ConfirmRejected:         s.confirmRejected.Load(),
		ConfirmTimeouts:         s.confirmTimeouts.Load(),
		ConfirmBudgetSuppressed: s.confirmBudgetSuppressed.Load(),
		MaxDecodeMs:             s.monitorDecodeMax.Load() / int64(time.Millisecond),
	}
}

// lifecycle tracks who owns the events channel and the resource release.
type lifecycle uint8

const (
	lifecycleNew lifecycle = iota
	lifecycleRunning
	lifecycleFinished
	lifecycleClosed
)

// New validates the start message against the grants, claims every JTI, and
// prepares the audio pipeline and the initial engine stream. A failure after
// the registry claim releases everything before returning.
func New(options Options) (*Session, error) {
	if err := options.validate(); err != nil {
		return nil, err
	}
	now := time.Now()
	grants, streams, err := validateGrants(options, now)
	if err != nil {
		return nil, err
	}
	if err := validateStart(options, streams); err != nil {
		return nil, err
	}
	interruptProfile := pinProfile(options.InterruptProfile)
	phrasesProfile := pinProfile(options.PhrasesProfile)
	if err := validatePinnedProfile(streams.interrupt, interruptProfile); err != nil {
		return nil, err
	}
	if err := validatePinnedProfile(streams.phrases, phrasesProfile); err != nil {
		return nil, err
	}

	factory := options.factory
	if factory == nil {
		factory = recognizerFactory{engine: options.Engine}
	}

	var opusDecoder *audio.OpusDecoder
	var resampler *audio.Resampler48to16
	if options.Start.Codec == protocol.CodecOpus {
		decoder, err := audio.NewOpusDecoder()
		if err != nil {
			return nil, coded(protocol.ErrorCodeUnsupportedCodec, "opus decoding is unavailable in this build: %w", err)
		}
		opusDecoder = decoder
		resampler = audio.NewResampler48to16()
	}

	if err := options.Manager.Acquire(options.Subject); err != nil {
		return nil, err
	}
	claimOwner, claimToken, err := newClaimIdentity()
	if err != nil {
		options.Manager.Release(options.Subject)
		return nil, coded(protocol.ErrorCodeBadMessage, "claim identity: %w", err)
	}
	sessionKey := options.ID
	if options.Claims != nil {
		result, claimErr := options.Claims.ClaimSession(context.Background(), store.ClaimRequest{
			JTIs:       uniqueStrings(options.JTIs),
			Subject:    options.Subject,
			Owner:      claimOwner,
			ClaimToken: claimToken,
			SessionKey: sessionKey,
			GlobalMax:  options.Settings.Int("max_sessions"),
			SubjectMax: options.Settings.Int("max_sessions_per_subject"),
			LeaseTTL:   30 * time.Second,
		})
		if claimErr != nil {
			options.Manager.Release(options.Subject)
			return nil, coded(protocol.ErrorCodeBadMessage, "claim capabilities: %w", claimErr)
		}
		if result.InUse {
			options.Manager.Release(options.Subject)
			return nil, coded(protocol.ErrorCodeCapabilityInUse, "a presented capability is active in another session")
		}
		if result.SessionLimit {
			options.Manager.Release(options.Subject)
			return nil, coded(protocol.ErrorCodeSessionLimit, "active session limit reached")
		}
		if options.Registry != nil {
			_ = options.Registry.Claim(options.JTIs)
		}
	} else if err := options.Registry.Claim(options.JTIs); err != nil {
		options.Manager.Release(options.Subject)
		if errors.Is(err, authcap.ErrInUse) {
			return nil, coded(protocol.ErrorCodeCapabilityInUse, "a presented capability is active in another session")
		}
		return nil, coded(protocol.ErrorCodeBadMessage, "claim capabilities: %w", err)
	}

	s := &Session{
		id:               options.ID,
		subject:          options.Subject,
		jtis:             uniqueStrings(options.JTIs),
		registry:         options.Registry,
		claims:           options.Claims,
		claimOwner:       claimOwner,
		claimToken:       claimToken,
		sessionKey:       sessionKey,
		claimsJTI:        uniqueStrings(options.JTIs),
		manager:          options.Manager,
		factory:          factory,
		sttGrant:         streams.stt,
		interruptGrant:   streams.interrupt,
		phrasesGrant:     streams.phrases,
		interruptProfile: interruptProfile,
		phrasesProfile:   phrasesProfile,
		modes:            grantedModes(streams),
		start:            options.Start,
		inputs:           make(chan Input, inputQueueSize(options.Settings)),
		events:           make(chan protocol.ServerEvent, eventQueueSize),
		done:             make(chan struct{}),
		maxFrameBytes:    options.Settings.Int("max_frame_bytes"),
		maxQueuedAudio:   int64(options.Settings.Int("max_queued_audio_ms")),
		modeSwitchLimit:  options.Settings.Int("mode_switches_per_minute"),
		partialInterval:  time.Duration(options.Settings.Int("asr_partial_interval_ms")) * time.Millisecond,
		idleTimeout:      time.Duration(options.Settings.Int("idle_timeout_seconds")) * time.Second,
		startedAt:        now,
		state:            lifecycleNew,
		opus:             opusDecoder,
		resampler:        resampler,

		confirmTimeout: time.Duration(options.Settings.Int("interrupt_confirm_timeout_ms")) * time.Millisecond,
		confirmWindow:  time.Duration(options.Settings.Int("interrupt_confirm_window_ms")) * time.Millisecond,
		confirmSilence: time.Duration(options.Settings.Int("interrupt_confirm_silence_ms")) * time.Millisecond,
		confirmBudget:  options.Settings.Int("interrupt_confirm_budget_per_10s"),
		confirmResults: make(chan confirmResult, confirmationResultQueue),
	}
	if s.interruptGrant != nil && s.interruptProfile != nil {
		s.ring = newSampleRing(ringCapacitySamples(options.Settings.Int("interrupt_ring_buffer_ms"), s.interruptProfile.Profile))
	}
	s.durationCap = authcap.SessionCap(grants, options.Settings.Int("max_session_seconds"), now)
	if s.durationCap <= 0 {
		s.release()
		return nil, coded(protocol.ErrorCodeCapabilityExpired, "the presented capabilities have expired")
	}
	s.durationCode = durationErrorCode(grants, options.Settings.Int("max_session_seconds"), now)

	if err := s.createStream(s.start.Mode); err != nil {
		s.release()
		return nil, err
	}
	return s, nil
}

// validate checks the process wiring every session needs.
func (o Options) validate() error {
	if o.ID == "" {
		return coded(protocol.ErrorCodeBadMessage, "session id is required")
	}
	if o.Subject == "" {
		return coded(protocol.ErrorCodeBadMessage, "subject is required")
	}
	if len(o.Grants) == 0 {
		return coded(protocol.ErrorCodePurposeNotAllowed, "at least one stream capability is required")
	}
	if o.Registry == nil && o.Claims == nil {
		return coded(protocol.ErrorCodeBadMessage, "active-session registry or claims store is required")
	}
	if o.Settings == nil {
		return coded(protocol.ErrorCodeBadMessage, "settings store is required")
	}
	if o.Manager == nil {
		return coded(protocol.ErrorCodeBadMessage, "session manager is required")
	}
	if o.factory == nil && o.Engine == nil {
		return coded(protocol.ErrorCodeBadMessage, "recognizer engine is required")
	}
	if o.Start.Type != protocol.TypeStart || o.Start.Version != protocol.Version {
		return coded(protocol.ErrorCodeBadMessage, "start message type or version is invalid")
	}
	if !o.Start.Mode.Valid() {
		return coded(protocol.ErrorCodeBadMessage, "invalid mode %q", o.Start.Mode)
	}
	if !o.Start.Codec.Valid() {
		return coded(protocol.ErrorCodeUnsupportedCodec, "unsupported codec %q", o.Start.Codec)
	}
	wantRate := protocol.PCM16SampleRate
	if o.Start.Codec == protocol.CodecOpus {
		wantRate = protocol.OpusSampleRate
	}
	if o.Start.SampleRate != wantRate {
		return coded(protocol.ErrorCodeUnsupportedCodec, "%s requires sampleRate %d, got %d", o.Start.Codec, wantRate, o.Start.SampleRate)
	}
	if o.Start.FrameMs <= 0 {
		return coded(protocol.ErrorCodeBadMessage, "frameMs must be positive")
	}
	return nil
}

// streamGrantSet holds the at-most-one stream grant per recognition purpose.
type streamGrantSet struct {
	stt       *authcap.StreamGrant
	interrupt *authcap.StreamGrant
	phrases   *authcap.StreamGrant
}

// validateGrants enforces one STT, at most one interrupt, and at most one
// phrases grant, stream purposes, session-minted tokens, unexpired tokens, and
// shared subject/client/session. Different phrase_profile claims are valid.
func validateGrants(options Options, now time.Time) ([]*authcap.StreamGrant, streamGrantSet, error) {
	grants := make([]*authcap.StreamGrant, 0, len(options.Grants))
	var streams streamGrantSet
	for _, grant := range options.Grants {
		if grant == nil {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "nil capability grant")
		}
		if !authcontract.IsStreamPurpose(grant.Purpose) {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "purpose %q is not accepted on the recognition endpoint", grant.Purpose)
		}
		if !grant.SessionMinted() {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "purpose %q was not minted for a signed-in session", grant.Purpose)
		}
		if !strings.HasPrefix(grant.Subject, "user:") {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "purpose %q does not carry a user subject", grant.Purpose)
		}
		if grant.MaxSessionSeconds <= 0 {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodeBadMessage, "purpose %q has no positive max_session_seconds", grant.Purpose)
		}
		if grant.JTI == "" {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodeBadMessage, "purpose %q has no JTI", grant.Purpose)
		}
		if !now.Before(time.Unix(grant.ExpiresAt, 0)) {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodeCapabilityExpired, "purpose %q expired", grant.Purpose)
		}
		switch grant.Purpose {
		case authcontract.PurposeSTT:
			if streams.stt != nil {
				return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "duplicate purpose %q", grant.Purpose)
			}
			streams.stt = grant
		case authcontract.PurposeInterrupt:
			if streams.interrupt != nil {
				return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "duplicate purpose %q", grant.Purpose)
			}
			streams.interrupt = grant
		case authcontract.PurposePhrases:
			if streams.phrases != nil {
				return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "duplicate purpose %q", grant.Purpose)
			}
			streams.phrases = grant
		}
		grants = append(grants, grant)
	}
	first := grants[0]
	for _, grant := range grants[1:] {
		if grant.Subject != first.Subject || grant.ClientID != first.ClientID || grant.SessionID != first.SessionID {
			return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "capabilities must share subject, client, and auth session")
		}
	}
	if options.Subject != first.Subject {
		return nil, streamGrantSet{}, coded(protocol.ErrorCodePurposeNotAllowed, "capability subject does not match the session subject")
	}
	if err := validateJTIs(options.JTIs, grants); err != nil {
		return nil, streamGrantSet{}, err
	}
	return grants, streams, nil
}

// validateJTIs requires the presented JTI list to be exactly the grants' JTIs.
func validateJTIs(jtis []string, grants []*authcap.StreamGrant) error {
	presented := make(map[string]struct{}, len(jtis))
	for _, jti := range jtis {
		if jti == "" {
			return coded(protocol.ErrorCodeBadMessage, "empty JTI")
		}
		presented[jti] = struct{}{}
	}
	for _, grant := range grants {
		if _, ok := presented[grant.JTI]; !ok {
			return coded(protocol.ErrorCodeBadMessage, "JTI for purpose %q was not presented", grant.Purpose)
		}
		delete(presented, grant.JTI)
	}
	if len(presented) != 0 {
		return coded(protocol.ErrorCodeBadMessage, "presented JTI does not belong to a verified capability")
	}
	return nil
}

// validateStart enforces mode/grant selection plus the active mode's start
// profile rules. Snapshot existence, enabled state, and validity belong to the
// handshake; validatePinnedProfile is only a defensive consistency check.
func validateStart(options Options, streams streamGrantSet) error {
	switch options.Start.Mode {
	case protocol.ModeSTT:
		if streams.stt == nil {
			return coded(protocol.ErrorCodeModeNotAllowed, "stt mode requires a speech_stt capability")
		}
		if _, hasProfile := options.Start.PhraseProfileID(); hasProfile {
			return coded(protocol.ErrorCodePhraseProfileNotAllowed, "phraseProfile is not allowed in stt mode")
		}
	case protocol.ModeInterrupt:
		if streams.interrupt == nil {
			return coded(protocol.ErrorCodeModeNotAllowed, "interrupt mode requires a speech_interrupt capability")
		}
		profileID, hasProfile := options.Start.PhraseProfileID()
		if !hasProfile {
			return coded(protocol.ErrorCodePhraseProfileRequired, "phraseProfile is required in interrupt mode")
		}
		if profileID != streams.interrupt.PhraseProfile {
			return coded(protocol.ErrorCodeProfileMismatch, "phraseProfile does not match the speech_interrupt claim")
		}
	case protocol.ModePhrases:
		if streams.phrases == nil {
			return coded(protocol.ErrorCodeModeNotAllowed, "phrases mode requires a speech_phrases capability")
		}
		profileID, hasProfile := options.Start.PhraseProfileID()
		if !hasProfile {
			return coded(protocol.ErrorCodePhraseProfileRequired, "phraseProfile is required in phrases mode")
		}
		if profileID != streams.phrases.PhraseProfile {
			return coded(protocol.ErrorCodeProfileMismatch, "phraseProfile does not match the speech_phrases claim")
		}
	default:
		return coded(protocol.ErrorCodeBadMessage, "invalid mode %q", options.Start.Mode)
	}
	return nil
}

// validatePinnedProfile is a defensive session-layer check. The handshake has
// already resolved each phrase-bearing grant's snapshot and its errors.
func validatePinnedProfile(grant *authcap.StreamGrant, pinned *ProfileSnapshot) error {
	if grant == nil {
		return nil
	}
	if pinned == nil || pinned.Profile.ID != grant.PhraseProfile {
		return coded(protocol.ErrorCodeUnknownPhraseProfile, "phrase profile %q was not pinned", grant.PhraseProfile)
	}
	if err := pinned.Profile.ValidateForSession(); err != nil {
		if errors.Is(err, phrases.ErrProfileDisabled) {
			return coded(protocol.ErrorCodeProfileDisabled, "phrase profile %q is disabled", grant.PhraseProfile)
		}
		return coded(protocol.ErrorCodeUnknownPhraseProfile, "phrase profile %q is invalid", grant.PhraseProfile)
	}
	return nil
}

// grantedModes returns the modes the grants authorize in canonical order.
func grantedModes(streams streamGrantSet) []protocol.Mode {
	modes := make([]protocol.Mode, 0, 3)
	if streams.stt != nil {
		modes = append(modes, protocol.ModeSTT)
	}
	if streams.interrupt != nil {
		modes = append(modes, protocol.ModeInterrupt)
	}
	if streams.phrases != nil {
		modes = append(modes, protocol.ModePhrases)
	}
	return modes
}

// durationErrorCode distinguishes the session-duration setting from token
// expiry so the close event is accurate.
func durationErrorCode(grants []*authcap.StreamGrant, maxSessionSeconds int, now time.Time) protocol.ErrorCode {
	claimCap := time.Duration(maxSessionSeconds) * time.Second
	for _, grant := range grants {
		if claim := time.Duration(grant.MaxSessionSeconds) * time.Second; claim < claimCap {
			claimCap = claim
		}
	}
	expiryCap := time.Duration(1<<62 - 1)
	for _, grant := range grants {
		if expiry := time.Unix(grant.ExpiresAt, 0).Sub(now); expiry < expiryCap {
			expiryCap = expiry
		}
	}
	if expiryCap <= claimCap {
		return protocol.ErrorCodeCapabilityExpired
	}
	return protocol.ErrorCodeDurationLimit
}

// inputQueueSize sizes the channel for the smallest legal frame. The channel
// is not the audio budget: Submit enforces max_queued_audio_ms using each
// frame's measured duration, and this capacity only ensures the time budget can
// be reached even when the client sends 10 ms Opus packets.
func inputQueueSize(policy *settings.Store) int {
	entries := policy.Int("max_queued_audio_ms") / int(audio.MinPacketDuration/time.Millisecond)
	if entries < minQueueEntries {
		entries = minQueueEntries
	}
	if entries > maxQueueEntries {
		entries = maxQueueEntries
	}
	return entries
}

func uniqueStrings(values []string) []string {
	unique := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

// Events returns the server event stream. The channel closes after Run
// returns or after Close when Run never started.
func (s *Session) Events() <-chan protocol.ServerEvent { return s.events }

// ID returns the session identifier.
func (s *Session) ID() string { return s.id }

// Submit enqueues one input without blocking. It returns ErrQueueFull when the
// bounded queue is full (the HTTP layer closes with queue_overflow), ErrClosed
// after the session stopped, or a coded validation error.
func (s *Session) Submit(input Input) error {
	select {
	case <-s.done:
		return ErrClosed
	default:
	}
	if err := input.validate(s.start.Codec, s.maxFrameBytes); err != nil {
		return err
	}
	if input.Kind == InputAudio {
		duration, err := s.audioDuration(input.Audio)
		if err != nil {
			return err
		}
		// Account for the real frame duration, not the largest legal packet:
		// a 20 ms Opus stream otherwise gets only a fraction of the configured
		// audio budget and overflows on a decoder that is even slightly behind
		// real time.
		input.audioMs = int64((duration + time.Millisecond - 1) / time.Millisecond)
		if !s.reserveAudio(input.audioMs) {
			return ErrQueueFull
		}
	}
	select {
	case s.inputs <- input:
		// Idle activity is timed at submission, so a ping queued behind a
		// long decode still keeps the session alive.
		s.lastActivity.Store(time.Now().UnixNano())
		return nil
	case <-s.done:
		s.queuedAudioMs.Add(-input.audioMs)
		return ErrClosed
	default:
		s.queuedAudioMs.Add(-input.audioMs)
		return ErrQueueFull
	}
}

// audioDuration returns the frame's real duration. PCM16 frames are fixed at
// 20 ms by validation; Opus frames are measured from the packet header.
func (s *Session) audioDuration(frame []byte) (time.Duration, error) {
	if s.start.Codec == protocol.CodecPCM16 {
		return audio.PCM16FrameDuration, nil
	}
	duration, err := audio.PacketDuration(frame)
	if err != nil {
		return 0, coded(protocol.ErrorCodeBadMessage, "audio frame: %v", err)
	}
	return duration, nil
}

// reserveAudio admits a frame when the queued audio budget allows it. The
// reservation is released when the decoder dequeues the frame.
func (s *Session) reserveAudio(ms int64) bool {
	for {
		current := s.queuedAudioMs.Load()
		if current+ms > s.maxQueuedAudio {
			return false
		}
		if s.queuedAudioMs.CompareAndSwap(current, current+ms) {
			return true
		}
	}
}

// Run consumes inputs in order until the context is canceled, the session is
// closed, or a fatal protocol error occurs. It emits ready first, then drives
// exactly one active engine stream. It never emits a final for pending text
// discarded by reset, gap, mode switch, or close.
func (s *Session) Run(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.state != lifecycleNew {
		s.mu.Unlock()
		return
	}
	s.state = lifecycleRunning
	s.runDone = make(chan struct{})
	runDone := s.runDone
	s.mu.Unlock()

	runCtx, cancelRun := context.WithCancel(ctx)
	s.lastRenewal.Store(time.Now().UnixNano())
	var hbDone chan struct{}
	if s.claims != nil {
		hbDone = make(chan struct{})
		go s.heartbeatClaims(runCtx, cancelRun, hbDone)
	}
	s.loop(runCtx)
	if hbDone != nil {
		cancelRun()
		<-hbDone
	}
	cancelRun()

	s.stop()
	s.release()
	close(s.events)
	s.mu.Lock()
	s.state = lifecycleFinished
	s.mu.Unlock()
	close(runDone)
}

// Close stops the session and waits for Run to release its resources. It is
// idempotent. When Run never started, Close releases and closes Events itself.
func (s *Session) Close() {
	s.stop()
	s.mu.Lock()
	switch s.state {
	case lifecycleNew:
		s.state = lifecycleClosed
		s.mu.Unlock()
		s.release()
		close(s.events)
		return
	case lifecycleRunning:
		runDone := s.runDone
		s.mu.Unlock()
		<-runDone
		return
	default:
		s.mu.Unlock()
		return
	}
}

// stop closes the internal cancellation channel exactly once.
func (s *Session) stop() {
	s.stopOnce.Do(func() { close(s.done) })
}

// release frees the active stream, the claimed JTIs, and the manager slot
// exactly once.
func (s *Session) release() {
	s.releaseOnce.Do(func() {
		// Invalidate any generation-tagged work (an open confirmation window
		// or an in-flight decode) before the streams go away.
		s.generation++
		s.cancelConfirmation()
		s.destroyStream()
		// A decode goroutine selects on done when it delivers its result, so
		// closing the session unblocks it. done is closed before release on
		// every path where a decode can exist.
		s.confirmWG.Wait()
		if s.claims != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = s.claims.ReleaseClaim(ctx, s.claimsJTI, s.claimOwner, s.claimToken)
			cancel()
		}
		if s.registry != nil {
			s.registry.Release(s.jtis)
		}
		s.manager.Release(s.subject)
	})
}

// loop is the ordered decoder: control and audio inputs share one queue, so
// mode changes and resets never overtake earlier audio.
func (s *Session) loop(ctx context.Context) {
	s.runStart = time.Now()
	s.durationDeadline = s.startedAt.Add(s.durationCap)
	if !s.emit(s.readyEvent()) {
		return
	}
	for {
		now := time.Now()
		if !now.Before(s.durationDeadline) {
			s.fail(s.durationCode)
			return
		}
		idleDeadline := s.idleDeadline()
		if !now.Before(idleDeadline) {
			s.fail(protocol.ErrorCodeIdleTimeout)
			return
		}
		wait := s.durationDeadline.Sub(now)
		if idle := idleDeadline.Sub(now); idle < wait {
			wait = idle
		}
		if s.confirming {
			if window := s.windowDeadline.Sub(now); window < wait {
				wait = window
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.done:
			timer.Stop()
			return
		case <-timer.C:
			// The audio-derived checks run per frame; the timer bounds a
			// window whose client stopped sending audio.
			if s.confirming && !time.Now().Before(s.windowDeadline) {
				s.finalizeWindow()
			}
			continue
		case input, ok := <-s.inputs:
			timer.Stop()
			if !ok {
				return
			}
			// The frame is no longer queued once the decoder picks it up.
			if input.audioMs > 0 {
				s.queuedAudioMs.Add(-input.audioMs)
			}
			if !s.handle(input) {
				return
			}
		case result := <-s.confirmResults:
			timer.Stop()
			if !s.handleConfirmationResult(result) {
				return
			}
		}
	}
}

// idleDeadline is the last submitted frame (or Run start, whichever is later)
// plus the idle timeout. Submission-time tracking keeps a ping that queued
// behind a long decode from being treated as idle.
func (s *Session) idleDeadline() time.Time {
	base := s.runStart
	if last := s.lastActivity.Load(); last != 0 {
		if at := time.Unix(0, last); at.After(base) {
			base = at
		}
	}
	return base.Add(s.idleTimeout)
}

// handle processes one ordered input.
func (s *Session) handle(input Input) bool {
	switch input.Kind {
	case InputAudio:
		return s.handleAudio(input.Audio)
	case InputMode:
		return s.handleMode(input.Mode)
	case InputReset:
		s.resetSegment()
		return s.emitReady()
	case InputGap:
		s.resetSegment()
		return s.emitReady()
	case InputPing:
		serverMs := int64(0)
		if !input.SubmittedAt.IsZero() {
			serverMs = time.Since(input.SubmittedAt).Milliseconds()
		}
		return s.emit(protocol.NewPong(input.PingID, serverMs))
	default:
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
}

// handleAudio decodes one frame and feeds only the active stream.
func (s *Session) handleAudio(frame []byte) bool {
	samples, err := s.decodeAudio(frame)
	if err != nil {
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
	s.audioMs += int64(len(samples)) * 1000 / audio.EngineSampleRate
	switch s.mode {
	case protocol.ModeSTT:
		return s.handleTranscriptAudio(samples, false)
	case protocol.ModePhrases:
		return s.handleTranscriptAudio(samples, true)
	case protocol.ModeInterrupt:
		return s.handleInterruptAudio(samples)
	default:
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
}

// decodeAudio produces 16 kHz mono samples: PCM16 is already at 16 kHz, Opus
// decodes at 48 kHz and is resampled.
func (s *Session) decodeAudio(frame []byte) ([]float32, error) {
	if s.start.Codec == protocol.CodecPCM16 {
		return audio.DecodePCM16(frame)
	}
	if s.opus == nil || s.resampler == nil {
		return nil, audio.ErrOpusUnavailable
	}
	pcm, _, err := s.opus.Decode(frame)
	if err != nil {
		return nil, err
	}
	return s.resampler.Process(pcm), nil
}

// handleTranscriptAudio decodes the active ASR stream, emits a throttled
// partial, and emits exactly one non-empty final at an endpoint before
// resetting. In phrases mode it evaluates the phrases snapshot over that exact
// final text and emits at most one detection-only phrase after the final.
func (s *Session) handleTranscriptAudio(samples []float32, matchPhrases bool) bool {
	if s.asr == nil {
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
	if err := s.asr.AcceptWaveform(samples); err != nil {
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
	text := protocol.SanitizeText(s.asr.Decode())
	if s.asr.IsEndpoint() {
		if text != "" {
			audioMs := s.audioMs
			if !s.emit(protocol.NewFinal(text, audioMs)) {
				return false
			}
			if matchPhrases {
				if phrase := s.matchPhrasesPhrase(text); phrase != "" && s.phrasesProfile != nil {
					if !s.emit(protocol.NewPhrase(
						s.phrasesProfile.Profile.ID,
						phrases.PhraseID(phrase),
						phrase,
						audioMs,
					)) {
						return false
					}
				}
			}
		}
		s.asr.Reset()
		s.clearCounters()
		return true
	}
	if time.Since(s.lastPartialAt) < s.partialInterval {
		return true
	}
	s.lastPartialAt = time.Now()
	if text == "" || text == s.lastPartial {
		return true
	}
	s.lastPartial = text
	return s.emit(protocol.NewPartial(text, s.audioMs))
}

// matchPhrasesPhrase returns the first configured phrases-mode phrase present
// as a whole-word consecutive sequence in the finalized text. List order is
// the operator's only precedence control.
func (s *Session) matchPhrasesPhrase(text string) string {
	profile := s.phrasesProfile
	if profile == nil || text == "" {
		return ""
	}
	for _, phrase := range profile.Profile.Phrases {
		if phrases.ContainsPhrase(phrase, text) {
			return phrase
		}
	}
	return ""
}

// handleInterruptAudio feeds the ASR monitor stream, keeps the pre-hit ring
// current on every frame, and decodes partial text no more than once per
// monitorInterval. A candidate must persist across two decodes (or arrive at
// an endpoint) before it starts mandatory confirmation.
func (s *Session) handleInterruptAudio(samples []float32) bool {
	if s.asr == nil {
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
	if err := s.asr.AcceptWaveform(samples); err != nil {
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
	if s.confirming {
		s.appendWindow(samples)
		if s.windowComplete() {
			s.finalizeWindow()
		}
		return true
	}
	// The ring must contain every frame, not only cadence ticks, or the
	// confirmation capture has holes.
	s.ring.write(samples)
	s.monitorPending += len(samples)
	if s.decodePending {
		return true
	}
	if s.monitorPending < monitorIntervalSamples {
		return true
	}
	s.monitorPending = 0

	started := time.Now()
	text := protocol.SanitizeText(s.asr.Decode())
	elapsed := time.Since(started)
	if ns := elapsed.Nanoseconds(); ns > s.monitorDecodeMax.Load() {
		s.monitorDecodeMax.Store(ns)
	}
	endpoint := s.asr.IsEndpoint()

	phrase := s.matchMonitorPhrase(text)
	switch {
	case phrase != "" && (endpoint || s.pendingMonitor == phrase):
		s.pendingMonitor = ""
		s.monitorCandidates.Add(1)
		return s.handlePhraseHit(phraseHit{
			id:     phrases.PhraseID(phrase),
			phrase: phrase,
		})
	case phrase != "":
		s.pendingMonitor = phrase
	default:
		s.pendingMonitor = ""
	}
	if endpoint {
		// Match before reset; no candidate survived this utterance.
		s.resetMonitor()
	}
	return true
}

// matchMonitorPhrase returns the first configured phrase present as a
// whole-word consecutive sequence in the partial hypothesis. List order is the
// operator's only precedence control.
func (s *Session) matchMonitorPhrase(text string) string {
	if s.interruptProfile == nil || text == "" {
		return ""
	}
	for _, phrase := range s.interruptProfile.Profile.Phrases {
		if phrases.ContainsPhrase(phrase, text) {
			return phrase
		}
	}
	return ""
}

// handlePhraseHit starts the mandatory ASR confirmation for one resolved hit.
// No event is emitted until the selected phrase is confirmed; there is no
// confirm-none path and no fallback to another phrase.
func (s *Session) handlePhraseHit(hit phraseHit) bool {
	s.confirmPhrase(hit)
	return true
}

// resetMonitor resets the ASR stream and clears the monitor hypothesis so a
// stale phrase cannot trigger after a reset.
func (s *Session) resetMonitor() {
	s.monitorPending = 0
	s.pendingMonitor = ""
	if s.asr != nil {
		s.asr.Reset()
	}
}

// handleMode switches the active mode: it destroys the old stream before
// creating the new one, enforces the per-minute switch limit, and acknowledges
// with ready.
func (s *Session) handleMode(mode protocol.Mode) bool {
	if !mode.Valid() {
		s.fail(protocol.ErrorCodeBadMessage)
		return false
	}
	if mode == s.mode {
		return s.emitReady()
	}
	if !s.modeAllowed(mode) {
		s.fail(protocol.ErrorCodeModeNotAllowed)
		return false
	}
	now := time.Now()
	window := now.Add(-time.Minute)
	for len(s.switchTimes) > 0 && !s.switchTimes[0].After(window) {
		s.switchTimes = s.switchTimes[1:]
	}
	if len(s.switchTimes) >= s.modeSwitchLimit {
		s.fail(protocol.ErrorCodeRateLimited)
		return false
	}
	s.switchTimes = append(s.switchTimes, now)

	s.generation++
	s.clearSegment()
	s.destroyStream()
	if err := s.createStream(mode); err != nil {
		s.fail(CodeOf(err))
		return false
	}
	return s.emitReady()
}

// modeAllowed reports whether the pinned grants authorize mode.
func (s *Session) modeAllowed(mode protocol.Mode) bool {
	switch mode {
	case protocol.ModeSTT:
		return s.sttGrant != nil
	case protocol.ModeInterrupt:
		return s.interruptGrant != nil && s.interruptProfile != nil
	case protocol.ModePhrases:
		return s.phrasesGrant != nil && s.phrasesProfile != nil
	default:
		return false
	}
}

// createStream creates the one active engine stream for mode.
func (s *Session) createStream(mode protocol.Mode) error {
	switch mode {
	case protocol.ModeSTT:
		stream, err := s.factory.newASR()
		if err != nil {
			return coded(protocol.ErrorCodeBadMessage, "create ASR stream: %w", err)
		}
		s.asr = stream
	case protocol.ModeInterrupt:
		if s.interruptProfile == nil {
			return coded(protocol.ErrorCodeNoPhraseProfile, "no interrupt phrase profile for this session")
		}
		stream, err := s.factory.newASR()
		if err != nil {
			return coded(protocol.ErrorCodeBadMessage, "create ASR monitor stream: %w", err)
		}
		s.asr = stream
	case protocol.ModePhrases:
		if s.phrasesProfile == nil {
			return coded(protocol.ErrorCodeNoPhraseProfile, "no phrases profile for this session")
		}
		stream, err := s.factory.newASR()
		if err != nil {
			return coded(protocol.ErrorCodeBadMessage, "create phrases ASR stream: %w", err)
		}
		s.asr = stream
	default:
		return coded(protocol.ErrorCodeBadMessage, "invalid mode %q", mode)
	}
	s.mode = mode
	return nil
}

// destroyStream closes the active stream. It is called before a mode switch
// creates the replacement. The monitor hypothesis belongs to the stream being
// destroyed; a new stream must not inherit a half-stable phrase or cadence.
func (s *Session) destroyStream() {
	s.monitorPending = 0
	s.pendingMonitor = ""
	if s.asr != nil {
		s.asr.Close()
		s.asr = nil
	}
}

// resetSegment discards the pending hypothesis and resets the active stream
// for reset or gap. It never emits a final.
func (s *Session) resetSegment() {
	s.generation++
	switch s.mode {
	case protocol.ModeSTT, protocol.ModePhrases:
		if s.asr != nil {
			s.asr.Reset()
		}
	case protocol.ModeInterrupt:
		s.resetMonitor()
	}
	s.clearSegment()
}

// clearSegment resets per-segment counters, cancels any open confirmation
// window or pending decode, and resets resampler state.
func (s *Session) clearSegment() {
	s.cancelConfirmation()
	s.clearCounters()
	if s.resampler != nil {
		s.resampler.Reset()
	}
}

// clearCounters resets the per-segment hypothesis and duration tracking. It is
// used at an endpoint (where the resampler keeps its filter history) and by
// clearSegment for reset, gap, and mode switches.
func (s *Session) clearCounters() {
	s.audioMs = 0
	s.lastPartial = ""
	s.lastPartialAt = time.Time{}
}

// readyEvent reports the pinned session configuration and active mode. The
// profile is the active mode's pinned profile; stt mode omits it.
func (s *Session) readyEvent() protocol.ReadyEvent {
	profileID := ""
	switch s.mode {
	case protocol.ModeInterrupt:
		if s.interruptProfile != nil {
			profileID = s.interruptProfile.Profile.ID
		}
	case protocol.ModePhrases:
		if s.phrasesProfile != nil {
			profileID = s.phrasesProfile.Profile.ID
		}
	}
	return protocol.NewReady(s.id, s.mode, append([]protocol.Mode(nil), s.modes...), profileID, s.start.Codec, s.start.SampleRate)
}

// emitReady sends a ready event.
func (s *Session) emitReady() bool { return s.emit(s.readyEvent()) }

// emit sends one event without blocking. A full event queue ends the session
// with queue_overflow: one queued event is dropped to make room for the error
// notice, then the loop stops. The HTTP writer is not keeping up and audio must
// not accumulate.
func (s *Session) emit(event protocol.ServerEvent) bool {
	select {
	case <-s.done:
		return false
	default:
	}
	select {
	case s.events <- event:
		return true
	default:
		select {
		case <-s.events:
		default:
		}
		select {
		case s.events <- protocol.NewError(protocol.ErrorCodeQueueOverflow, messageFor(protocol.ErrorCodeQueueOverflow)):
		default:
		}
		return false
	}
}

// fail emits a structured error event. The loop then returns and the session
// closes; the error code is the stable part of the contract.
func (s *Session) fail(code protocol.ErrorCode) {
	s.emit(protocol.NewError(code, messageFor(code)))
}

func newClaimIdentity() (string, string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	id := fmt.Sprintf("speech-%d-%s", time.Now().UnixNano(), hex.EncodeToString(buf))
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	return "speech:" + id, hex.EncodeToString(buf), nil
}

// heartbeatClaims renews shared JTI leases every 10 s with a 2 s timeout. A
// lease lost or unrenewed for 20 s closes the session fail-closed before the
// 30 s DB lease expiry so another replica cannot also own a zombie session.
func (s *Session) heartbeatClaims(ctx context.Context, cancel context.CancelFunc, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			hbCtx, hbCancel := context.WithTimeout(ctx, 2*time.Second)
			_, err := s.claims.HeartbeatClaim(hbCtx, s.claimsJTI, s.claimOwner, s.claimToken, 30*time.Second)
			hbCancel()
			if err != nil {
				if time.Since(time.Unix(0, s.lastRenewal.Load())) >= 20*time.Second {
					s.fail(protocol.ErrorCodeCapabilityExpired)
					cancel()
					return
				}
				continue
			}
			s.lastRenewal.Store(time.Now().UnixNano())
		}
	}
}
