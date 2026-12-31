package session

import (
	"slices"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

func TestStartProfileRulesAcrossModes(t *testing.T) {
	cases := []struct {
		name  string
		build func(*testing.T) Options
		want  protocol.ErrorCode
	}{
		{
			name: "stt start omits profile with interrupt and phrases grants",
			build: func(t *testing.T) Options {
				return allProfilesOptions(t)
			},
		},
		{
			name: "stt start omits profile with phrases grant only beside stt",
			build: func(t *testing.T) Options {
				o := phrasesOptions(t)
				o.Start = startMessage(protocol.ModeSTT, "")
				return o
			},
		},
		{
			name: "stt start with valid profile is not allowed",
			build: func(t *testing.T) Options {
				o := allProfilesOptions(t)
				o.Start = startMessage(protocol.ModeSTT, "commands")
				return o
			},
			want: protocol.ErrorCodePhraseProfileNotAllowed,
		},
		{
			name: "interrupt start requires a profile",
			build: func(t *testing.T) Options {
				o := allProfilesOptions(t)
				o.Start = startMessage(protocol.ModeInterrupt, "")
				return o
			},
			want: protocol.ErrorCodePhraseProfileRequired,
		},
		{
			name: "interrupt start profile must match interrupt claim",
			build: func(t *testing.T) Options {
				o := allProfilesOptions(t)
				o.Start = startMessage(protocol.ModeInterrupt, "commands")
				return o
			},
			want: protocol.ErrorCodeProfileMismatch,
		},
		{
			name: "phrases start requires a profile",
			build: func(t *testing.T) Options {
				o := phrasesOptions(t)
				o.Start = startMessage(protocol.ModePhrases, "")
				return o
			},
			want: protocol.ErrorCodePhraseProfileRequired,
		},
		{
			name: "phrases start profile must match phrases claim",
			build: func(t *testing.T) Options {
				o := allProfilesOptions(t)
				o.Start = startMessage(protocol.ModePhrases, "interrupt")
				return o
			},
			want: protocol.ErrorCodeProfileMismatch,
		},
		{
			name: "phrases mode requires phrases grant",
			build: func(t *testing.T) Options {
				o := interruptOptions(t)
				o.Start = startMessage(protocol.ModePhrases, "interrupt")
				return o
			},
			want: protocol.ErrorCodeModeNotAllowed,
		},
		{
			name: "interrupt mode requires interrupt grant",
			build: func(t *testing.T) Options {
				o := phrasesOptions(t)
				o.Start = startMessage(protocol.ModeInterrupt, "commands")
				return o
			},
			want: protocol.ErrorCodeModeNotAllowed,
		},
		{
			name: "stt mode requires stt grant",
			build: func(t *testing.T) Options {
				o := phrasesOptions(t)
				o.Grants = []*authcap.StreamGrant{testGrant(authcontract.PurposePhrases, "commands", "jti-phrases")}
				o.JTIs = []string{"jti-phrases"}
				o.Start = startMessage(protocol.ModeSTT, "")
				return o
			},
			want: protocol.ErrorCodeModeNotAllowed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(tc.build(t))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				s.Close()
				return
			}
			if err == nil {
				s.Close()
				t.Fatalf("New succeeded, want %q", tc.want)
			}
			if got := CodeOf(err); got != tc.want {
				t.Fatalf("CodeOf(%v) = %q, want %q", err, got, tc.want)
			}
		})
	}
}

func TestPhrasesGrantDoesNotAuthorizeSTTMode(t *testing.T) {
	options := phrasesOptions(t)
	options.Grants = []*authcap.StreamGrant{testGrant(authcontract.PurposePhrases, "commands", "jti-phrases")}
	options.JTIs = []string{"jti-phrases"}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	ready := expectReady(t, s, protocol.ModePhrases)
	if !slices.Equal(ready.Modes, []protocol.Mode{protocol.ModePhrases}) {
		t.Fatalf("modes = %v, want [phrases]", ready.Modes)
	}
	if ready.PhraseProfile != "commands" {
		t.Fatalf("phraseProfile = %q, want commands", ready.PhraseProfile)
	}
	if err := s.Submit(ModeInput(protocol.ModeSTT)); err != nil {
		t.Fatal(err)
	}
	event := nextEvent(t, s)
	failure, ok := event.(protocol.ErrorEvent)
	if !ok || failure.Code != protocol.ErrorCodeModeNotAllowed {
		t.Fatalf("event = %+v, want mode_not_allowed", event)
	}
}

func TestPerPurposeSnapshotsAndReadyProfiles(t *testing.T) {
	options := allProfilesOptions(t)
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	if s.interruptProfile == nil || s.interruptProfile.Profile.ID != "interrupt" {
		t.Fatalf("interrupt profile = %+v", s.interruptProfile)
	}
	if s.phrasesProfile == nil || s.phrasesProfile.Profile.ID != "commands" {
		t.Fatalf("phrases profile = %+v", s.phrasesProfile)
	}
	startRun(t, s)
	ready := expectReady(t, s, protocol.ModeSTT)
	wantModes := []protocol.Mode{protocol.ModeSTT, protocol.ModeInterrupt, protocol.ModePhrases}
	if !slices.Equal(ready.Modes, wantModes) {
		t.Fatalf("modes = %v, want %v", ready.Modes, wantModes)
	}
	if ready.PhraseProfile != "" {
		t.Fatalf("stt ready phraseProfile = %q, want empty", ready.PhraseProfile)
	}

	for _, step := range []struct {
		mode    protocol.Mode
		profile string
	}{
		{protocol.ModeInterrupt, "interrupt"},
		{protocol.ModePhrases, "commands"},
		{protocol.ModeInterrupt, "interrupt"},
		{protocol.ModePhrases, "commands"},
		{protocol.ModeSTT, ""},
	} {
		if err := s.Submit(ModeInput(step.mode)); err != nil {
			t.Fatal(err)
		}
		ready := expectReady(t, s, step.mode)
		if !slices.Equal(ready.Modes, wantModes) {
			t.Fatalf("%s ready modes = %v, want %v", step.mode, ready.Modes, wantModes)
		}
		if !slices.Contains(ready.Modes, ready.Mode) {
			t.Fatalf("ready mode %q not in %v", ready.Mode, ready.Modes)
		}
		if ready.PhraseProfile != step.profile {
			t.Fatalf("%s ready phraseProfile = %q, want %q", step.mode, ready.PhraseProfile, step.profile)
		}
	}
}

func TestPhrasesModeFinalThenPhrase(t *testing.T) {
	options := phrasesOptions(t)
	engine := options.factory.(*fakeFactory).engine
	engine.asrResult = func(_, samples int) (string, bool) {
		switch {
		case samples >= 640:
			return "  please  NEXT SONG and stop  ", true
		case samples >= 320:
			return "NEXT SONG", false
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
	ready := expectReady(t, s, protocol.ModePhrases)
	if !slices.Equal(ready.Modes, []protocol.Mode{protocol.ModeSTT, protocol.ModePhrases}) {
		t.Fatalf("modes = %v", ready.Modes)
	}
	if ready.PhraseProfile != "commands" {
		t.Fatalf("ready profile = %q, want commands", ready.PhraseProfile)
	}

	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	partial, ok := nextEvent(t, s).(protocol.PartialEvent)
	if !ok || partial.Text != "NEXT SONG" || partial.AudioMs != 20 {
		t.Fatalf("partial = %+v", partial)
	}
	expectNoEvent(t, s, 50*time.Millisecond)

	if err := s.Submit(AudioInput(pcmFrame())); err != nil {
		t.Fatal(err)
	}
	final, ok := nextEvent(t, s).(protocol.FinalEvent)
	if !ok {
		t.Fatalf("event = %T, want final", final)
	}
	if final.Text != "please NEXT SONG and stop" || final.AudioMs != 40 {
		t.Fatalf("final = %+v", final)
	}
	phrase, ok := nextEvent(t, s).(protocol.PhraseEvent)
	if !ok {
		t.Fatalf("event = %T, want phrase", phrase)
	}
	if phrase.Profile != "commands" || phrase.Phrase != "next song" ||
		phrase.ID != phrases.PhraseID("next song") || phrase.AudioMs != final.AudioMs {
		t.Fatalf("phrase = %+v, want first configured phrase with final audioMs %d", phrase, final.AudioMs)
	}
	expectNoEvent(t, s, 50*time.Millisecond)
	if stats := s.Stats(); stats != (MonitorStats{}) {
		t.Fatalf("phrases mode interrupt stats = %+v, want zero", stats)
	}
}

func TestPhrasesModeNoPhraseCases(t *testing.T) {
	t.Run("non-match and whole-word only", func(t *testing.T) {
		options := phrasesOptions(t)
		engine := options.factory.(*fakeFactory).engine
		engine.asrResult = func(_, samples int) (string, bool) {
			if samples >= 320 {
				return "stopwatch next songs", true
			}
			return "", false
		}
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModePhrases)
		if err := s.Submit(AudioInput(pcmFrame())); err != nil {
			t.Fatal(err)
		}
		final, ok := nextEvent(t, s).(protocol.FinalEvent)
		if !ok || final.Text != "stopwatch next songs" {
			t.Fatalf("final = %+v", final)
		}
		expectNoEvent(t, s, 50*time.Millisecond)
	})

	t.Run("empty final emits nothing", func(t *testing.T) {
		options := phrasesOptions(t)
		engine := options.factory.(*fakeFactory).engine
		engine.asrResult = func(_, samples int) (string, bool) {
			return "   ", samples >= 320
		}
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		s.partialInterval = 0
		startRun(t, s)
		expectReady(t, s, protocol.ModePhrases)
		if err := s.Submit(AudioInput(pcmFrame())); err != nil {
			t.Fatal(err)
		}
		expectNoEvent(t, s, 50*time.Millisecond)
	})

	t.Run("phrase split across segments does not match", func(t *testing.T) {
		options := phrasesOptions(t)
		engine := options.factory.(*fakeFactory).engine
		engine.asrResult = func(_, samples int) (string, bool) {
			return "next", samples >= 320
		}
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModePhrases)
		if err := s.Submit(AudioInput(pcmFrame())); err != nil {
			t.Fatal(err)
		}
		if final, ok := nextEvent(t, s).(protocol.FinalEvent); !ok || final.Text != "next" {
			t.Fatalf("first final = %+v", final)
		}
		expectNoEvent(t, s, 50*time.Millisecond)

		engine.mu.Lock()
		engine.asrResult = func(_, samples int) (string, bool) {
			return "song", samples >= 320
		}
		engine.mu.Unlock()
		if err := s.Submit(AudioInput(pcmFrame())); err != nil {
			t.Fatal(err)
		}
		if final, ok := nextEvent(t, s).(protocol.FinalEvent); !ok || final.Text != "song" {
			t.Fatalf("second final = %+v", final)
		}
		expectNoEvent(t, s, 50*time.Millisecond)
	})

	t.Run("partial never emits a phrase", func(t *testing.T) {
		options := phrasesOptions(t)
		engine := options.factory.(*fakeFactory).engine
		engine.asrResult = func(_, samples int) (string, bool) {
			return "next song", false
		}
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		s.partialInterval = 0
		startRun(t, s)
		expectReady(t, s, protocol.ModePhrases)
		if err := s.Submit(AudioInput(pcmFrame())); err != nil {
			t.Fatal(err)
		}
		if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "next song" {
			t.Fatalf("partial = %+v", partial)
		}
		expectNoEvent(t, s, 50*time.Millisecond)
	})
}

func TestPhrasesModeResetAndGapDiscardPendingMatch(t *testing.T) {
	controls := map[string]Input{
		"reset": ResetInput(),
		"gap":   GapInput(120),
	}
	for name, control := range controls {
		t.Run(name, func(t *testing.T) {
			options := phrasesOptions(t)
			engine := options.factory.(*fakeFactory).engine
			engine.asrResult = func(_, samples int) (string, bool) {
				if samples >= 320 {
					return "next song", false
				}
				return "", false
			}
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			s.partialInterval = 0
			startRun(t, s)
			expectReady(t, s, protocol.ModePhrases)
			if err := s.Submit(AudioInput(pcmFrame())); err != nil {
				t.Fatal(err)
			}
			if partial, ok := nextEvent(t, s).(protocol.PartialEvent); !ok || partial.Text != "next song" {
				t.Fatalf("partial = %+v", partial)
			}
			if err := s.Submit(control); err != nil {
				t.Fatal(err)
			}
			expectReady(t, s, protocol.ModePhrases)
			expectNoEvent(t, s, 50*time.Millisecond)
		})
	}
}

func TestPhrasesModeUsesPhrasesSnapshotNotInterrupt(t *testing.T) {
	options := allProfilesOptions(t)
	options.Start = startMessage(protocol.ModePhrases, "commands")
	engine := options.factory.(*fakeFactory).engine
	engine.asrResult = func(_, samples int) (string, bool) {
		if samples >= 320 {
			return "interrupt-only stop", true
		}
		return "", false
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.ring == nil {
		t.Fatal("interrupt grant should still allocate the ring")
	}
	if !s.handleAudio(pcmFrame()) {
		t.Fatal("handleAudio failed")
	}
	final, ok := nextEvent(t, s).(protocol.FinalEvent)
	if !ok || final.Text != "interrupt-only stop" || final.AudioMs != 20 {
		t.Fatalf("final = %+v", final)
	}
	phrase, ok := nextEvent(t, s).(protocol.PhraseEvent)
	if !ok {
		t.Fatalf("event = %T, want phrase", phrase)
	}
	if phrase.Profile != "commands" || phrase.Phrase != "stop" ||
		phrase.ID != phrases.PhraseID("stop") || phrase.AudioMs != final.AudioMs {
		t.Fatalf("phrase = %+v", phrase)
	}
	if got := len(s.ring.appendTo(nil)); got != 0 {
		t.Fatalf("ring samples = %d, want 0 in phrases mode", got)
	}
	if s.confirming || s.decodePending || s.monitorPending != 0 || s.pendingMonitor != "" {
		t.Fatalf("phrases mode touched interrupt state: confirming=%v decodePending=%v monitorPending=%d pendingMonitor=%q",
			s.confirming, s.decodePending, s.monitorPending, s.pendingMonitor)
	}
	if stats := s.Stats(); stats != (MonitorStats{}) {
		t.Fatalf("stats = %+v, want zero", stats)
	}
}

func TestInterruptConfirmationUsesInterruptSnapshotWithPhrasesGrant(t *testing.T) {
	options := allProfilesOptions(t)
	options.Start = startMessage(protocol.ModeInterrupt, "interrupt")
	engine := options.factory.(*fakeFactory).engine
	engine.asrHits = []string{"interrupt-only"}
	engine.asrResult = func(int, int) (string, bool) { return "interrupt-only", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeInterrupt)
	submitFrames(t, s, 5, pcmFrame())
	submitFrames(t, s, 15, pcmFrame())
	phrase, ok := nextEvent(t, s).(protocol.PhraseEvent)
	if !ok {
		t.Fatalf("event = %T, want phrase", phrase)
	}
	if phrase.Profile != "interrupt" || phrase.Phrase != "interrupt-only" {
		t.Fatalf("phrase = %+v, want the interrupt profile's phrase", phrase)
	}
}
