package session

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
)

// interruptOptionsWithSettings builds an interrupt session wiring with setting
// overrides.
func interruptOptionsWithSettings(t *testing.T, overrides map[string]string) Options {
	t.Helper()
	options := interruptOptions(t)
	if len(overrides) == 0 {
		return options
	}
	policy := testSettings(t, overrides)
	manager, err := NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}
	options.Settings = policy
	options.Manager = manager
	return options
}

// loudFrame is one legal 20 ms PCM16 frame with a peak well above the silence
// threshold.
func loudFrame() []byte {
	frame := make([]byte, 640)
	for offset := 0; offset < len(frame); offset += 2 {
		binary.LittleEndian.PutUint16(frame[offset:], 16384)
	}
	return frame
}

// submitFrames enqueues n copies of frame.
func submitFrames(t *testing.T, s *Session, n int, frame []byte) {
	t.Helper()
	for range n {
		if err := s.Submit(AudioInput(frame)); err != nil {
			t.Fatal(err)
		}
	}
}

// syncSession is an ordering barrier: the pong arrives only after every input
// submitted before the ping was handled.
func syncSession(t *testing.T, s *Session, id int64) {
	t.Helper()
	if err := s.Submit(PingInput(id)); err != nil {
		t.Fatal(err)
	}
	event := nextEvent(t, s)
	pong, ok := event.(protocol.PongEvent)
	if !ok || pong.ID != id {
		t.Fatalf("sync event = %+v, want pong %d", event, id)
	}
}

// expectNoPhrase drains events for window and fails on a phrase event.
func expectNoPhrase(t *testing.T, s *Session, window time.Duration) {
	t.Helper()
	deadline := time.After(window)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				return
			}
			if phrase, isPhrase := event.(protocol.PhraseEvent); isPhrase {
				t.Fatalf("unexpected phrase event: %+v", phrase)
			}
		case <-deadline:
			return
		}
	}
}

func TestConfirmationRingSizing(t *testing.T) {
	profile := func(phraseList ...string) phrases.Profile {
		return phrases.Profile{Phrases: phraseList}
	}
	samples := func(duration time.Duration) int {
		return int(duration * audio.EngineSampleRate / time.Second)
	}
	cases := []struct {
		name      string
		settingMs int
		profile   phrases.Profile
		want      int
	}{
		{
			name:      "setting is larger than the phrase",
			settingMs: 2000,
			profile:   profile("stop"),
			want:      samples(2 * time.Second),
		},
		{
			name:      "longest phrase plus margin is larger than the setting",
			settingMs: 500,
			profile:   profile("stop", strings.Repeat("a", 60)),
			want:      samples(4500 * time.Millisecond),
		},
		{
			name:      "longest phrase is capped at ten seconds",
			settingMs: 2000,
			profile:   profile(strings.Repeat("a", 200)),
			want:      samples(10 * time.Second),
		},
		{
			name:      "setting is capped at ten seconds",
			settingMs: 20000,
			profile:   profile("stop"),
			want:      samples(10 * time.Second),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ringCapacitySamples(tc.settingMs, tc.profile); got != tc.want {
				t.Fatalf("ringCapacitySamples = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestConfirmationRingAllocation(t *testing.T) {
	s, err := New(interruptOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.ring == nil {
		t.Fatal("interrupt sessions must allocate the pre-hit ring")
	}
	want := int(2 * time.Second * audio.EngineSampleRate / time.Second)
	if got := s.ring.capacity(); got != want {
		t.Fatalf("ring capacity = %d, want %d", got, want)
	}
}

func TestConfirmationEmitsOnceAfterWindow(t *testing.T) {
	options := interruptOptions(t)
	engine := options.factory.(*fakeFactory).engine
	engine.asrHits = []string{"stop"}
	engine.asrResult = func(int, int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeInterrupt)

	submitFrames(t, s, 5, pcmFrame())  // 100 ms monitor tick opens the window
	submitFrames(t, s, 15, pcmFrame()) // 300 ms of silence ends it

	event, ok := nextEvent(t, s).(protocol.PhraseEvent)
	if !ok {
		t.Fatalf("event = %T, want phrase", event)
	}
	if event.Profile != "interrupt" || event.ID != "stop" || event.Phrase != "stop" {
		t.Fatalf("phrase = %+v", event)
	}
	if event.AudioMs != 100 {
		t.Fatalf("phrase audioMs = %d, want the hit-time 100", event.AudioMs)
	}
	expectNoPhrase(t, s, 100*time.Millisecond)
	if snapshot := engine.snapshot(); snapshot.asrCreates != 2 {
		t.Fatalf("asr creates = %d, want monitor plus one confirmation decode", snapshot.asrCreates)
	}
}

func TestConfirmationWindowEnds(t *testing.T) {
	t.Run("silence ends the window early", func(t *testing.T) {
		options := interruptOptions(t)
		engine := options.factory.(*fakeFactory).engine
		engine.asrHits = []string{"stop"}
		engine.asrResult = func(int, int) (string, bool) { return "stop", false }
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModeInterrupt)

		submitFrames(t, s, 5, pcmFrame())  // hit
		submitFrames(t, s, 14, pcmFrame()) // 280 ms, below the silence threshold
		syncSession(t, s, 1)
		if snapshot := engine.snapshot(); snapshot.asrCreates != 1 {
			t.Fatalf("decode started before %d ms of silence", 300)
		}
		submitFrames(t, s, 1, pcmFrame()) // 300 ms
		if _, ok := nextEvent(t, s).(protocol.PhraseEvent); !ok {
			t.Fatal("no phrase after the silence threshold")
		}
	})

	t.Run("wall-clock maximum when audio stops", func(t *testing.T) {
		options := interruptOptionsWithSettings(t, map[string]string{
			"SPEECH_INTERRUPT_CONFIRM_WINDOW_MS":  "100",
			"SPEECH_INTERRUPT_CONFIRM_SILENCE_MS": "50",
		})
		engine := options.factory.(*fakeFactory).engine
		engine.asrHits = []string{"stop"}
		engine.asrResult = func(int, int) (string, bool) { return "stop", false }
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModeInterrupt)

		submitFrames(t, s, 5, pcmFrame()) // hit at the first monitor tick
		if _, ok := nextEvent(t, s).(protocol.PhraseEvent); !ok {
			t.Fatal("no phrase after the wall-clock window")
		}
	})

	t.Run("maximum window with continuing audio", func(t *testing.T) {
		options := interruptOptions(t)
		engine := options.factory.(*fakeFactory).engine
		engine.asrHits = []string{"stop"}
		engine.asrResult = func(int, int) (string, bool) { return "stop", false }
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModeInterrupt)

		submitFrames(t, s, 5, pcmFrame())   // hit
		submitFrames(t, s, 39, loudFrame()) // 780 ms, below the maximum
		syncSession(t, s, 2)
		if snapshot := engine.snapshot(); snapshot.asrCreates != 1 {
			t.Fatal("decode started before the maximum window")
		}
		submitFrames(t, s, 1, loudFrame()) // 800 ms
		if _, ok := nextEvent(t, s).(protocol.PhraseEvent); !ok {
			t.Fatal("no phrase at the maximum window")
		}
	})
}

func TestConfirmationMatchRules(t *testing.T) {
	cases := []struct {
		name       string
		transcript string
		want       bool
	}{
		{name: "contains accepts the phrase inside a sentence", transcript: "stop the music", want: true},
		{name: "contains accepts a leading word", transcript: "please stop", want: true},
		{name: "contains rejects a longer word", transcript: "stopwatch", want: false},
		{name: "contains rejects an unrelated transcript", transcript: "top", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := interruptOptions(t)
			engine := options.factory.(*fakeFactory).engine
			engine.asrHits = []string{"stop"}
			engine.asrResult = func(stream, _ int) (string, bool) {
				if stream == 1 {
					return "", false
				}
				return tc.transcript, false
			}
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeInterrupt)

			submitFrames(t, s, 5, pcmFrame())
			submitFrames(t, s, 15, pcmFrame())
			if !tc.want {
				expectNoPhrase(t, s, 200*time.Millisecond)
				return
			}
			if _, ok := nextEvent(t, s).(protocol.PhraseEvent); !ok {
				t.Fatal("no phrase for an accepted transcript")
			}
		})
	}
}

func TestConfirmationFailsClosed(t *testing.T) {
	cases := []struct {
		name      string
		overrides map[string]string
		timeout   bool
		configure func(*fakeEngine)
	}{
		{
			name:      "timeout",
			overrides: map[string]string{"SPEECH_INTERRUPT_CONFIRM_TIMEOUT_MS": "50"},
			timeout:   true,
			configure: func(engine *fakeEngine) {
				engine.asrResult = func(int, int) (string, bool) {
					time.Sleep(150 * time.Millisecond)
					return "stop", false
				}
			},
		},
		{
			name: "asr feed error",
			configure: func(engine *fakeEngine) {
				engine.asrAcceptErr = func(stream int) error {
					if stream == 1 {
						return nil
					}
					return errors.New("feed failed")
				}
			},
		},
		{
			name: "asr stream error",
			configure: func(engine *fakeEngine) {
				engine.asrCreateErr = func(stream int) error {
					if stream == 1 {
						return nil
					}
					return errors.New("stream failed")
				}
			},
		},
		{
			name: "empty transcript",
			configure: func(engine *fakeEngine) {
				engine.asrResult = func(int, int) (string, bool) { return "", false }
			},
		},
		{
			name: "non-matching transcript",
			configure: func(engine *fakeEngine) {
				engine.asrResult = func(stream, _ int) (string, bool) {
					if stream == 1 {
						return "", false
					}
					return "stopwatch", false
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := interruptOptionsWithSettings(t, tc.overrides)
			engine := options.factory.(*fakeFactory).engine
			engine.asrHits = []string{"stop"}
			if tc.configure != nil {
				tc.configure(engine)
			}
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeInterrupt)

			submitFrames(t, s, 5, pcmFrame())
			submitFrames(t, s, 15, pcmFrame())
			expectNoPhrase(t, s, 500*time.Millisecond)

			stats := s.Stats()
			if stats.ConfirmAccepted != 0 {
				t.Fatalf("accepted = %d, want 0", stats.ConfirmAccepted)
			}
			if tc.timeout {
				if stats.ConfirmTimeouts != 1 {
					t.Fatalf("timeouts = %d, want 1", stats.ConfirmTimeouts)
				}
				if stats.ConfirmRejected != 0 {
					t.Fatalf("rejected = %d, want 0", stats.ConfirmRejected)
				}
			} else {
				if stats.ConfirmRejected != 1 {
					t.Fatalf("rejected = %d, want 1", stats.ConfirmRejected)
				}
				if stats.ConfirmTimeouts != 0 {
					t.Fatalf("timeouts = %d, want 0", stats.ConfirmTimeouts)
				}
			}
		})
	}
}

func TestConfirmationBudget(t *testing.T) {
	for _, budget := range []int{1, 3} {
		t.Run(fmt.Sprintf("budget %d", budget), func(t *testing.T) {
			options := interruptOptionsWithSettings(t, map[string]string{
				"SPEECH_INTERRUPT_CONFIRM_BUDGET_PER_10S": strconv.Itoa(budget),
			})
			engine := options.factory.(*fakeFactory).engine
			engine.asrResult = func(stream, _ int) (string, bool) {
				if stream == 1 {
					return "", false
				}
				return "stop", false
			}
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeInterrupt)

			setHit := func() {
				engine.mu.Lock()
				engine.asrHits = []string{"stop"}
				engine.mu.Unlock()
			}
			for attempt := 0; attempt < budget; attempt++ {
				setHit()
				submitFrames(t, s, 5, pcmFrame())
				submitFrames(t, s, 15, pcmFrame())
				if _, ok := nextEvent(t, s).(protocol.PhraseEvent); !ok {
					t.Fatalf("attempt %d did not emit", attempt+1)
				}
			}
			// The next attempt is over budget: no window, no decode, no event.
			setHit()
			submitFrames(t, s, 5, pcmFrame())
			syncSession(t, s, int64(budget))
			submitFrames(t, s, 15, pcmFrame())
			expectNoPhrase(t, s, 100*time.Millisecond)
			if snapshot := engine.snapshot(); snapshot.asrCreates != budget+1 {
				t.Fatalf("asr creates = %d, want %d monitor plus one per accepted attempt", snapshot.asrCreates, budget+1)
			}
			stats := s.Stats()
			if stats.ConfirmBudgetSuppressed != 1 {
				t.Fatalf("budget suppressed = %d, want 1", stats.ConfirmBudgetSuppressed)
			}
			if stats.ConfirmAccepted != int64(budget) {
				t.Fatalf("accepted = %d, want %d", stats.ConfirmAccepted, budget)
			}
		})
	}
}

func TestConfirmationCancelDuringWindow(t *testing.T) {
	cases := []struct {
		name  string
		input Input
		mode  protocol.Mode
	}{
		{name: "reset", input: ResetInput(), mode: protocol.ModeInterrupt},
		{name: "gap", input: GapInput(120), mode: protocol.ModeInterrupt},
		{name: "mode switch", input: ModeInput(protocol.ModeSTT), mode: protocol.ModeSTT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := interruptOptions(t)
			engine := options.factory.(*fakeFactory).engine
			engine.asrHits = []string{"stop"}
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeInterrupt)

			submitFrames(t, s, 5, pcmFrame())
			submitFrames(t, s, 5, pcmFrame())
			if err := s.Submit(tc.input); err != nil {
				t.Fatal(err)
			}
			expectReady(t, s, tc.mode)
			submitFrames(t, s, 15, pcmFrame())
			expectNoPhrase(t, s, 200*time.Millisecond)

			wantCreates := 1 // the monitor stream; no confirmation decode
			if tc.mode == protocol.ModeSTT {
				wantCreates = 2 // the mode-switch ASR stream, not a confirmation
			}
			if snapshot := engine.snapshot(); snapshot.asrCreates != wantCreates {
				t.Fatalf("asr creates = %d, want %d", snapshot.asrCreates, wantCreates)
			}
		})
	}
}

func TestConfirmationCancelDuringDecode(t *testing.T) {
	cases := []struct {
		name  string
		input Input
		mode  protocol.Mode
	}{
		{name: "reset", input: ResetInput(), mode: protocol.ModeInterrupt},
		{name: "gap", input: GapInput(120), mode: protocol.ModeInterrupt},
		{name: "mode switch", input: ModeInput(protocol.ModeSTT), mode: protocol.ModeSTT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := interruptOptions(t)
			engine := options.factory.(*fakeFactory).engine
			engine.asrHits = []string{"stop"}
			engine.asrResult = func(stream, _ int) (string, bool) {
				if stream == 1 {
					return "", false
				}
				return "stop", false
			}
			gate := make(chan struct{})
			entered := make(chan struct{}, 1)
			engine.asrGate = gate
			engine.asrEntered = entered
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeInterrupt)

			submitFrames(t, s, 5, pcmFrame())
			submitFrames(t, s, 15, pcmFrame())
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("confirmation decode did not start")
			}

			if err := s.Submit(tc.input); err != nil {
				t.Fatal(err)
			}
			expectReady(t, s, tc.mode)
			close(gate)
			expectNoPhrase(t, s, 200*time.Millisecond)
		})
	}
}

func TestConfirmationCloseDuringDecode(t *testing.T) {
	options := interruptOptions(t)
	engine := options.factory.(*fakeFactory).engine
	engine.asrHits = []string{"stop"}
	engine.asrResult = func(int, int) (string, bool) { return "stop", false }
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	engine.asrGate = gate
	engine.asrEntered = entered
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeInterrupt)

	submitFrames(t, s, 5, pcmFrame())
	submitFrames(t, s, 15, pcmFrame())
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation decode did not start")
	}

	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned before the decode finished")
	case <-time.After(100 * time.Millisecond):
	}

	close(gate)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the decode finished")
	}
	for event := range s.Events() {
		if phrase, ok := event.(protocol.PhraseEvent); ok {
			t.Fatalf("phrase emitted on close: %+v", phrase)
		}
	}
}

func TestConfirmationPingDuringWindow(t *testing.T) {
	options := interruptOptions(t)
	engine := options.factory.(*fakeFactory).engine
	engine.asrHits = []string{"stop"}
	engine.asrResult = func(int, int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeInterrupt)

	submitFrames(t, s, 5, pcmFrame())
	if err := s.Submit(PingInput(7)); err != nil {
		t.Fatal(err)
	}
	if pong, ok := nextEvent(t, s).(protocol.PongEvent); !ok || pong.ID != 7 {
		t.Fatalf("event = %+v, want pong 7", pong)
	}
	submitFrames(t, s, 15, pcmFrame())
	if _, ok := nextEvent(t, s).(protocol.PhraseEvent); !ok {
		t.Fatal("ping disturbed the confirmation window")
	}
}
