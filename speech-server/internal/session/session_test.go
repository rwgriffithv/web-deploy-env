package session

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/protocol"
)

// setGrants replaces the grant list and keeps the presented JTIs consistent.
func setGrants(options *Options, grants ...*authcap.StreamGrant) {
	options.Grants = grants
	options.JTIs = nil
	for _, grant := range grants {
		options.JTIs = append(options.JTIs, grant.JTI)
	}
}

func TestNewValidation(t *testing.T) {
	cases := []struct {
		name  string
		build func(*testing.T) Options
		want  protocol.ErrorCode
	}{
		{
			name: "expired capability",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Grants[0].ExpiresAt = time.Now().Add(-time.Second).Unix()
				return o
			},
			want: protocol.ErrorCodeCapabilityExpired,
		},
		{
			name: "stt mode without stt grant",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				setGrants(&o, o.Grants[1])
				o.Start.Mode = protocol.ModeSTT
				return o
			},
			want: protocol.ErrorCodeModeNotAllowed,
		},
		{
			name: "kws mode without kws grant",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Start = startMessage(protocol.ModeKWS, "")
				return o
			},
			want: protocol.ErrorCodeModeNotAllowed,
		},
		{
			name: "duplicate purpose",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				setGrants(&o, o.Grants[0], testGrant(authcontract.PurposeSTT, "", "jti-stt-2"))
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "synthesis purpose",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				setGrants(&o, testGrant(authcontract.PurposeTTS, "", "jti-tts"))
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "service minted capability",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Grants[0].SessionID = ""
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "non user subject",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Grants[0].Subject = "client:service"
				o.Subject = "client:service"
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "no max session claim",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Grants[0].MaxSessionSeconds = 0
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "identity mismatch",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				o.Grants[1].SessionID = "other-session"
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "subject mismatch",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Subject = "user:other"
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "unknown jti",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.JTIs = []string{"not-presented"}
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "missing jti",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.JTIs = nil
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "kws capability requires profile",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				o.Start.KeywordProfile = nil
				return o
			},
			want: protocol.ErrorCodeKeywordProfileRequired,
		},
		{
			name: "profile without kws capability",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Start = startMessage(protocol.ModeSTT, "interrupt")
				return o
			},
			want: protocol.ErrorCodeKeywordProfileNotAllowed,
		},
		{
			name: "profile differs from claim",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				other := "media"
				o.Start.KeywordProfile = &other
				return o
			},
			want: protocol.ErrorCodeProfileMismatch,
		},
		{
			name: "profile does not exist",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				o.Profile = nil
				return o
			},
			want: protocol.ErrorCodeUnknownKeywordProfile,
		},
		{
			name: "profile is not compiled",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				o.Profile.Buffer = nil
				return o
			},
			want: protocol.ErrorCodeNoKeywordProfile,
		},
		{
			name: "unknown profile",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				o.Profile.Profile.ID = "other"
				return o
			},
			want: protocol.ErrorCodeUnknownKeywordProfile,
		},
		{
			name: "disabled profile",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				o.Profile.Profile.Enabled = false
				return o
			},
			want: protocol.ErrorCodeProfileDisabled,
		},
		{
			name: "invalid profile",
			build: func(t *testing.T) Options {
				o := kwsOptions(t, keywords.ConfirmNone)
				o.Profile.Profile.Keywords = nil
				return o
			},
			want: protocol.ErrorCodeUnknownKeywordProfile,
		},
		{
			name: "wrong version",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Start.Version = 2
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "unknown codec",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Start.Codec = "mp3"
				return o
			},
			want: protocol.ErrorCodeUnsupportedCodec,
		},
		{
			name: "wrong sample rate",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Start.SampleRate = protocol.OpusSampleRate
				return o
			},
			want: protocol.ErrorCodeUnsupportedCodec,
		},
		{
			name: "no grants",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Grants = nil
				o.JTIs = nil
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "nil grant",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Grants = []*authcap.StreamGrant{nil}
				o.JTIs = nil
				return o
			},
			want: protocol.ErrorCodePurposeNotAllowed,
		},
		{
			name: "missing registry",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Registry = nil
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "missing manager",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Manager = nil
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "missing settings",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Settings = nil
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "missing id",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.ID = ""
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "missing engine",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.factory = nil
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
		{
			name: "bad frame ms",
			build: func(t *testing.T) Options {
				o := baseOptions(t)
				o.Start.FrameMs = 0
				return o
			},
			want: protocol.ErrorCodeBadMessage,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(tc.build(t))
			if err == nil {
				s.Close()
				t.Fatal("New succeeded, want an error")
			}
			if got := CodeOf(err); got != tc.want {
				t.Fatalf("CodeOf(%v) = %q, want %q", err, got, tc.want)
			}
		})
	}
}

func TestNewClaimsAndCloseReleases(t *testing.T) {
	options := baseOptions(t)
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	jti := options.Grants[0].JTI
	if !options.Registry.Active(jti) {
		t.Fatal("JTI was not claimed")
	}
	if total, _ := options.Manager.active(); total != 1 {
		t.Fatalf("manager total = %d, want 1", total)
	}

	s.Close()
	if options.Registry.Active(jti) {
		t.Fatal("JTI stayed claimed after Close")
	}
	if total, _ := options.Manager.active(); total != 0 {
		t.Fatalf("manager total = %d after Close, want 0", total)
	}
	if _, ok := <-s.Events(); ok {
		t.Fatal("Events was not closed")
	}
	if err := s.Submit(AudioInput(pcmFrame())); !errors.Is(err, ErrClosed) {
		t.Fatalf("Submit after Close = %v, want ErrClosed", err)
	}

	// The same capability reconnects after close while unexpired.
	second, err := New(options)
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	second.Close()
}

func TestNewCapabilityInUse(t *testing.T) {
	first := baseOptions(t)
	firstSession, err := New(first)
	if err != nil {
		t.Fatal(err)
	}
	defer firstSession.Close()

	second := baseOptions(t)
	second.Registry = first.Registry
	if _, err := New(second); CodeOf(err) != protocol.ErrorCodeCapabilityInUse {
		t.Fatalf("second New = %v, want capability_in_use", err)
	}
	if total, _ := second.Manager.active(); total != 0 {
		t.Fatalf("failed New left a manager slot: %d", total)
	}

	firstSession.Close()
	reconnected, err := New(second)
	if err != nil {
		t.Fatalf("New after release: %v", err)
	}
	reconnected.Close()
}

func TestNewReleasesClaimsOnStreamFailure(t *testing.T) {
	t.Run("asr", func(t *testing.T) {
		options := baseOptions(t)
		options.factory.(*fakeFactory).engine.asrErr = errors.New("asr unavailable")
		if _, err := New(options); err == nil {
			t.Fatal("New succeeded despite the stream failure")
		}
		if options.Registry.Active("jti-stt") {
			t.Fatal("failed New left the JTI claimed")
		}
		if total, _ := options.Manager.active(); total != 0 {
			t.Fatalf("failed New left a manager slot: %d", total)
		}
	})
	t.Run("kws", func(t *testing.T) {
		options := kwsOptions(t, keywords.ConfirmNone)
		options.factory.(*fakeFactory).engine.kwsErr = errors.New("kws unavailable")
		if _, err := New(options); err == nil {
			t.Fatal("New succeeded despite the stream failure")
		}
		if options.Registry.Active("jti-stt") || options.Registry.Active("jti-kws") {
			t.Fatal("failed New left a JTI claimed")
		}
		if total, _ := options.Manager.active(); total != 0 {
			t.Fatalf("failed New left a manager slot: %d", total)
		}
	})
}

func TestRunReadyAndPong(t *testing.T) {
	s, err := New(baseOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	ready := expectReady(t, s, protocol.ModeSTT)
	if !slices.Equal(ready.Modes, []protocol.Mode{protocol.ModeSTT}) {
		t.Fatalf("modes = %v", ready.Modes)
	}
	if ready.Codec != protocol.CodecPCM16 || ready.SampleRate != protocol.PCM16SampleRate {
		t.Fatalf("ready = %+v", ready)
	}
	if ready.KeywordProfile != "" {
		t.Fatalf("keywordProfile = %q, want empty", ready.KeywordProfile)
	}

	if err := s.Submit(PingInput(42)); err != nil {
		t.Fatal(err)
	}
	pong, ok := nextEvent(t, s).(protocol.PongEvent)
	if !ok || pong.ID != 42 {
		t.Fatalf("pong = %+v", pong)
	}
}

func TestReadyModesWithBothCapabilities(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmNone)
	options.Start = startMessage(protocol.ModeSTT, "interrupt")
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	ready := expectReady(t, s, protocol.ModeSTT)
	if !slices.Equal(ready.Modes, []protocol.Mode{protocol.ModeSTT, protocol.ModeKWS}) {
		t.Fatalf("modes = %v", ready.Modes)
	}
	if ready.KeywordProfile != "interrupt" {
		t.Fatalf("keywordProfile = %q", ready.KeywordProfile)
	}
}

func TestSTTPartialFinalAndDedupe(t *testing.T) {
	options := baseOptions(t)
	engine := options.factory.(*fakeFactory).engine
	engine.asrResult = func(samples int) (string, bool) {
		switch {
		case samples >= 640:
			return "HELLO WORLD", true
		case samples >= 320:
			return "HELLO", false
		default:
			return "", false
		}
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	s.partialInterval = 0
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)

	for range 2 {
		if err := s.Submit(AudioInput(pcmFrame())); err != nil {
			t.Fatal(err)
		}
	}
	partial, ok := nextEvent(t, s).(protocol.PartialEvent)
	if !ok || partial.Text != "HELLO" || partial.AudioMs != 20 {
		t.Fatalf("partial = %+v", partial)
	}
	final, ok := nextEvent(t, s).(protocol.FinalEvent)
	if !ok || final.Text != "HELLO WORLD" || final.AudioMs != 40 {
		t.Fatalf("final = %+v", final)
	}

	// After an endpoint the segment restarts: new audio, new audioMs.
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	partial, ok = nextEvent(t, s).(protocol.PartialEvent)
	if !ok || partial.Text != "HELLO" || partial.AudioMs != 20 {
		t.Fatalf("next segment partial = %+v", partial)
	}

	// Identical consecutive hypotheses are not re-emitted.
	engine.mu.Lock()
	engine.asrResult = func(int) (string, bool) { return "SAME", false }
	engine.mu.Unlock()
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "SAME" {
		t.Fatalf("partial = %+v", partial)
	}
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	expectNoEvent(t, s, 100*time.Millisecond)
}

func TestResetAndGapDiscardPendingFinal(t *testing.T) {
	controls := map[string]Input{
		"reset": ResetInput(),
		"gap":   GapInput(120),
	}
	for name, control := range controls {
		t.Run(name, func(t *testing.T) {
			options := baseOptions(t)
			engine := options.factory.(*fakeFactory).engine
			engine.asrResult = func(samples int) (string, bool) {
				switch {
				case samples >= 640:
					return "SETTLED", true
				case samples >= 320:
					return "PENDING", false
				default:
					return "", false
				}
			}
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			s.partialInterval = 0
			startRun(t, s)
			expectReady(t, s, protocol.ModeSTT)

			if err := s.Submit(AudioInput(pcmFrame())); err != nil {
				t.Fatal(err)
			}
			if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "PENDING" {
				t.Fatalf("partial = %+v", partial)
			}

			if err := s.Submit(control); err != nil {
				t.Fatal(err)
			}
			expectReady(t, s, protocol.ModeSTT)

			// The segment restarted, so no final for PENDING; the next
			// endpoint settles on the fresh segment.
			if err := s.Submit(AudioInput(pcmFrame())); err != nil {
				t.Fatal(err)
			}
			if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "PENDING" {
				t.Fatalf("partial after %s = %+v", name, partial)
			}
			if err := s.Submit(AudioInput(pcmFrame())); err != nil {
				t.Fatal(err)
			}
			if final, ok := nextEvent(t, s).(protocol.FinalEvent); !ok || final.Text != "SETTLED" {
				t.Fatalf("final after %s = %+v", name, final)
			}
		})
	}
}

func TestModeSwitchDiscardsPendingFinal(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmNone)
	options.Start = startMessage(protocol.ModeSTT, "interrupt")
	engine := options.factory.(*fakeFactory).engine
	engine.asrResult = func(samples int) (string, bool) {
		switch {
		case samples >= 640:
			return "SETTLED", true
		case samples >= 320:
			return "PENDING", false
		default:
			return "", false
		}
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	s.partialInterval = 0
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)

	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "PENDING" {
		t.Fatalf("partial = %+v", partial)
	}

	if err := s.Submit(ModeInput(protocol.ModeKWS)); err != nil {
		t.Fatal(err)
	}
	ready := expectReady(t, s, protocol.ModeKWS)
	if ready.KeywordProfile != "interrupt" {
		t.Fatalf("ready = %+v", ready)
	}

	if err := s.Submit(ModeInput(protocol.ModeSTT)); err != nil {
		t.Fatal(err)
	}
	expectReady(t, s, protocol.ModeSTT)
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "PENDING" {
		t.Fatalf("partial after switching back = %+v", partial)
	}
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	if final, ok := nextEvent(t, s).(protocol.FinalEvent); !ok || final.Text != "SETTLED" {
		t.Fatalf("final after switching back = %+v", final)
	}
}

func TestModeSwitchDestroysOldStreamBeforeNew(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmNone)
	options.Start = startMessage(protocol.ModeSTT, "interrupt")
	engine := options.factory.(*fakeFactory).engine
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)

	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(ModeInput(protocol.ModeKWS)); err != nil {
		t.Fatal(err)
	}
	expectReady(t, s, protocol.ModeKWS)
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(ModeInput(protocol.ModeSTT)); err != nil {
		t.Fatal(err)
	}
	expectReady(t, s, protocol.ModeSTT)

	snapshot := engine.snapshot()
	closeIndex, createIndex := -1, -1
	for i, entry := range snapshot.log {
		if entry == "asr-close" && closeIndex < 0 {
			closeIndex = i
		}
		if entry == "kws-create" && createIndex < 0 {
			createIndex = i
		}
	}
	if closeIndex < 0 || createIndex < 0 || closeIndex > createIndex {
		t.Fatalf("stream order = %v, want asr-close before kws-create", snapshot.log)
	}
	if snapshot.asrAccepted != 320 || snapshot.kwsAccepted != 320 {
		t.Fatalf("accepted asr=%d kws=%d, want one frame each", snapshot.asrAccepted, snapshot.kwsAccepted)
	}
}

func TestModeSwitchRateLimited(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmNone)
	policy := testSettings(t, map[string]string{"SPEECH_MODE_SWITCHES_PER_MINUTE": "1"})
	manager, err := NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}
	options.Settings = policy
	options.Manager = manager

	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeKWS)
	if err := s.Submit(ModeInput(protocol.ModeSTT)); err != nil {
		t.Fatal(err)
	}
	expectReady(t, s, protocol.ModeSTT)
	if err := s.Submit(ModeInput(protocol.ModeKWS)); err != nil {
		t.Fatal(err)
	}
	event, ok := nextEvent(t, s).(protocol.ErrorEvent)
	if !ok || event.Code != protocol.ErrorCodeRateLimited {
		t.Fatalf("event = %+v, want rate_limited", event)
	}
	waitClosed(t, s, 5*time.Second)
}

func TestEventQueueOverflowClosesWithError(t *testing.T) {
	options := baseOptions(t)
	engine := options.factory.(*fakeFactory).engine
	engine.asrResult = func(samples int) (string, bool) {
		return "TEXT " + strconv.Itoa(samples), false
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	s.partialInterval = 0
	startRun(t, s)

	// Do not read events: the 64-entry event queue fills and the session must
	// stop rather than buffer audio or events without bound.
	for range 200 {
		err := s.Submit(AudioInput(pcmFrame()))
		if err != nil {
			break
		}
	}
	waitRunDone(t, s, 10*time.Second)
	sawOverflow := false
	for event := range s.Events() {
		if typed, ok := event.(protocol.ErrorEvent); ok && typed.Code == protocol.ErrorCodeQueueOverflow {
			sawOverflow = true
		}
	}
	if !sawOverflow {
		t.Fatal("no queue_overflow error event")
	}
}

func TestQueueOverflow(t *testing.T) {
	options := baseOptions(t)
	policy := testSettings(t, map[string]string{"SPEECH_MAX_QUEUED_AUDIO_MS": "100"})
	manager, err := NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}
	options.Settings = policy
	options.Manager = manager
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// PCM16 frames are 20 ms each: a 100 ms budget admits exactly five
	// frames, so the sixth overflows the time budget.
	filled := 0
	for {
		if err := s.Submit(AudioInput(pcmFrame())); err != nil {
			if !errors.Is(err, ErrQueueFull) {
				t.Fatalf("fill %d: %v", filled, err)
			}
			break
		}
		filled++
		if filled > 100 {
			t.Fatal("queue never filled")
		}
	}
	if filled != 5 {
		t.Fatalf("queue held %d frames, want 5", filled)
	}
	if code := CodeOf(ErrQueueFull); code != protocol.ErrorCodeQueueOverflow {
		t.Fatalf("CodeOf(ErrQueueFull) = %q", code)
	}
}

func TestSubmitValidation(t *testing.T) {
	options := baseOptions(t)
	policy := testSettings(t, map[string]string{"SPEECH_MAX_FRAME_BYTES": "1024"})
	manager, err := NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}
	options.Settings = policy
	options.Manager = manager
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	cases := []struct {
		name  string
		input Input
		want  protocol.ErrorCode
	}{
		{"empty audio", AudioInput(nil), protocol.ErrorCodeBadMessage},
		{"pcm16 wrong length", AudioInput(make([]byte, 641)), protocol.ErrorCodeBadMessage},
		{"oversized", AudioInput(make([]byte, 1025)), protocol.ErrorCodeFrameTooLarge},
		{"bad mode", ModeInput("bogus"), protocol.ErrorCodeBadMessage},
		{"bad gap", GapInput(0), protocol.ErrorCodeBadMessage},
		{"negative ping", PingInput(-1), protocol.ErrorCodeBadMessage},
		{"unknown kind", Input{Kind: 99}, protocol.ErrorCodeBadMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code := CodeOf(s.Submit(tc.input)); code != tc.want {
				t.Fatalf("Submit(%+v) = %q, want %q", tc.input, code, tc.want)
			}
		})
	}
}

func TestIdleTimeout(t *testing.T) {
	options := baseOptions(t)
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	s.idleTimeout = 100 * time.Millisecond
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)
	event, ok := nextEvent(t, s).(protocol.ErrorEvent)
	if !ok || event.Code != protocol.ErrorCodeIdleTimeout {
		t.Fatalf("event = %+v, want idle_timeout", event)
	}
	waitClosed(t, s, 5*time.Second)
	if options.Registry.Active("jti-stt") {
		t.Fatal("idle close did not release the JTI")
	}
	if total, _ := options.Manager.active(); total != 0 {
		t.Fatalf("idle close left %d manager slots", total)
	}
}

func TestPingResetsIdle(t *testing.T) {
	options := baseOptions(t)
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	s.idleTimeout = 300 * time.Millisecond
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)
	for id := int64(0); id < 8; id++ {
		time.Sleep(50 * time.Millisecond)
		if err := s.Submit(PingInput(id)); err != nil {
			t.Fatalf("ping %d: %v", id, err)
		}
		if pong, ok := nextEvent(t, s).(protocol.PongEvent); !ok || pong.ID != id {
			t.Fatalf("pong = %+v, want id %d", pong, id)
		}
	}
	// Total elapsed exceeds the idle timeout, but no gap did.
	event, ok := nextEvent(t, s).(protocol.ErrorEvent)
	if !ok || event.Code != protocol.ErrorCodeIdleTimeout {
		t.Fatalf("event = %+v, want idle_timeout", event)
	}
}

func TestDurationLimit(t *testing.T) {
	options := baseOptions(t)
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	s.durationCap = 100 * time.Millisecond
	s.durationCode = protocol.ErrorCodeDurationLimit
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)
	event, ok := nextEvent(t, s).(protocol.ErrorEvent)
	if !ok || event.Code != protocol.ErrorCodeDurationLimit {
		t.Fatalf("event = %+v, want duration_limit", event)
	}
	waitClosed(t, s, 5*time.Second)
}

func TestDurationErrorCode(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	grant := func(maxSession int, expiresAt int64) *authcap.StreamGrant {
		return &authcap.StreamGrant{MaxSessionSeconds: maxSession, ExpiresAt: expiresAt}
	}
	cases := []struct {
		name     string
		grants   []*authcap.StreamGrant
		settings int
		want     protocol.ErrorCode
	}{
		{
			name:     "claim is smallest",
			grants:   []*authcap.StreamGrant{grant(300, now.Add(time.Hour).Unix())},
			settings: 3600,
			want:     protocol.ErrorCodeDurationLimit,
		},
		{
			name:     "expiry is smallest",
			grants:   []*authcap.StreamGrant{grant(600, now.Add(90*time.Second).Unix())},
			settings: 3600,
			want:     protocol.ErrorCodeCapabilityExpired,
		},
		{
			name:     "settings is smallest",
			grants:   []*authcap.StreamGrant{grant(600, now.Add(time.Hour).Unix())},
			settings: 120,
			want:     protocol.ErrorCodeDurationLimit,
		},
		{
			name:     "expiry ties the claim",
			grants:   []*authcap.StreamGrant{grant(300, now.Add(300*time.Second).Unix())},
			settings: 3600,
			want:     protocol.ErrorCodeCapabilityExpired,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := durationErrorCode(tc.grants, tc.settings, now); got != tc.want {
				t.Fatalf("durationErrorCode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeywordImmediateEmitsAndResets(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmNone)
	engine := options.factory.(*fakeFactory).engine
	engine.kwsHits = []string{"▁ST OP @stop :3.0 #0.1"}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeKWS)
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	event, ok := nextEvent(t, s).(protocol.KeywordEvent)
	if !ok {
		t.Fatalf("event = %T, want keyword", event)
	}
	if event.Profile != "interrupt" || event.ID != "stop" || event.Phrase != "stop" || event.AudioMs != 20 {
		t.Fatalf("keyword = %+v", event)
	}
	snapshot := engine.snapshot()
	if snapshot.kwsResets != 1 {
		t.Fatalf("kws resets = %d, want 1", snapshot.kwsResets)
	}
}

func TestKeywordConfirmationSuppressesUnconfirmedHit(t *testing.T) {
	options := kwsOptionsWithSettings(t, keywords.ConfirmASR, map[string]string{
		"SPEECH_KWS_CONFIRM_WINDOW_MS":  "100",
		"SPEECH_KWS_CONFIRM_SILENCE_MS": "50",
	})
	engine := options.factory.(*fakeFactory).engine
	engine.kwsHits = []string{"@stop"}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeKWS)
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	// The stream stays latched through the window; it is reset only after the
	// capture is final.
	time.Sleep(30 * time.Millisecond)
	if snapshot := engine.snapshot(); snapshot.kwsResets != 0 {
		t.Fatalf("kws resets during window = %d, want 0", snapshot.kwsResets)
	}
	expectNoEvent(t, s, 200*time.Millisecond)
	if snapshot := engine.snapshot(); snapshot.kwsResets != 1 {
		t.Fatalf("kws resets = %d, want 1", snapshot.kwsResets)
	}
}

func TestUnknownKeywordHitFailsClosed(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmNone)
	engine := options.factory.(*fakeFactory).engine
	engine.kwsHits = []string{"@not-configured"}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeKWS)
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	expectNoEvent(t, s, 150*time.Millisecond)
	if snapshot := engine.snapshot(); snapshot.kwsResets != 1 {
		t.Fatalf("kws resets = %d, want 1", snapshot.kwsResets)
	}
}

func TestNoFinalOnClose(t *testing.T) {
	options := baseOptions(t)
	engine := options.factory.(*fakeFactory).engine
	engine.asrResult = func(samples int) (string, bool) {
		if samples >= 320 {
			return "PENDING", false
		}
		return "", false
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	s.partialInterval = 0
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)
	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "PENDING" {
		t.Fatalf("partial = %+v", partial)
	}
	s.Close()
	for event := range s.Events() {
		if _, isFinal := event.(protocol.FinalEvent); isFinal {
			t.Fatalf("final emitted on close: %+v", event)
		}
	}
}

func TestProfileIsPinned(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmNone)
	options.Start = startMessage(protocol.ModeSTT, "interrupt")
	pinned := options.Profile.Buffer.String()
	engine := options.factory.(*fakeFactory).engine
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	// A profile update and a settings-driven rebuild after creation must not
	// affect the active session.
	options.Profile.Profile.Keywords[0] = "changed"
	options.Profile.Buffer.Rebuild(9.0, 0.9)

	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)
	if err := s.Submit(ModeInput(protocol.ModeKWS)); err != nil {
		t.Fatal(err)
	}
	expectReady(t, s, protocol.ModeKWS)

	engine.mu.Lock()
	compiled := append([]string(nil), engine.compiled...)
	engine.mu.Unlock()
	if len(compiled) != 1 || compiled[0] != pinned {
		t.Fatalf("session used %q, want the pinned %q", compiled, pinned)
	}
}

func TestProfileLookup(t *testing.T) {
	profile := testProfile(t, "interrupt", keywords.ConfirmNone, "stop", "next song")
	cases := map[string]string{
		"@stop":                             "stop",
		"stop":                              "stop",
		"▁ST OP @stop :3.0 #0.1":            "stop",
		"▁N EXT ▁SONG @next_song :3.0 #0.1": "next song",
	}
	for raw, want := range cases {
		hit, ok := profile.lookup(raw)
		if !ok || hit.phrase != want || hit.id != keywords.KeywordID(want) {
			t.Errorf("lookup(%q) = %+v, %v; want %q", raw, hit, ok, want)
		}
	}
	for _, raw := range []string{"", "@unknown", "completely different"} {
		if hit, ok := profile.lookup(raw); ok {
			t.Errorf("lookup(%q) = %+v, want no match", raw, hit)
		}
	}
}

func TestQueuedAudioBudgetUsesFrameDuration(t *testing.T) {
	// 2 s of 20 ms frames must fit even though the largest legal Opus packet
	// is 120 ms; sizing by the largest frame would admit only 16.
	twenty := &Session{maxQueuedAudio: 2000}
	for i := 0; i < 100; i++ {
		if !twenty.reserveAudio(20) {
			t.Fatalf("20 ms frame %d was rejected", i)
		}
	}
	if twenty.reserveAudio(20) {
		t.Fatal("budget admitted more than 2000 ms of 20 ms frames")
	}
	twenty.queuedAudioMs.Add(-20)
	if !twenty.reserveAudio(20) {
		t.Fatal("budget did not admit a frame after one was dequeued")
	}

	long := &Session{maxQueuedAudio: 2000}
	for i := 0; i < 16; i++ {
		if !long.reserveAudio(120) {
			t.Fatalf("120 ms frame %d was rejected", i)
		}
	}
	if long.reserveAudio(120) {
		t.Fatal("budget admitted more than 2000 ms of 120 ms frames")
	}
}
