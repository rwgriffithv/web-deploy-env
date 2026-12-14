package session

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/protocol"
)

// kwsOptionsWithSettings builds a KWS session wiring with setting overrides.
func kwsOptionsWithSettings(t *testing.T, confirm keywords.ConfirmMode, overrides map[string]string) Options {
	t.Helper()
	options := kwsOptions(t, confirm)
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

// expectNoKeyword drains events for window and fails on a keyword event.
func expectNoKeyword(t *testing.T, s *Session, window time.Duration) {
	t.Helper()
	deadline := time.After(window)
	for {
		select {
		case event, ok := <-s.Events():
			if !ok {
				return
			}
			if keyword, isKeyword := event.(protocol.KeywordEvent); isKeyword {
				t.Fatalf("unexpected keyword event: %+v", keyword)
			}
		case <-deadline:
			return
		}
	}
}

func TestConfirmationRingSizing(t *testing.T) {
	profile := func(phrases ...string) keywords.Profile {
		return keywords.Profile{Keywords: phrases}
	}
	samples := func(duration time.Duration) int {
		return int(duration * audio.EngineSampleRate / time.Second)
	}
	cases := []struct {
		name      string
		settingMs int
		profile   keywords.Profile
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
	cases := []struct {
		name    string
		confirm keywords.ConfirmMode
		wantNil bool
	}{
		{name: "asr confirmation allocates", confirm: keywords.ConfirmASR},
		{name: "confirm none skips", confirm: keywords.ConfirmNone, wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(kwsOptions(t, tc.confirm))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if gotNil := s.ring == nil; gotNil != tc.wantNil {
				t.Fatalf("ring nil = %v, want %v", gotNil, tc.wantNil)
			}
			if tc.wantNil {
				return
			}
			want := int(2 * time.Second * audio.EngineSampleRate / time.Second)
			if got := s.ring.capacity(); got != want {
				t.Fatalf("ring capacity = %d, want %d", got, want)
			}
		})
	}
}

func TestConfirmationEmitsOnceAfterWindow(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmASR)
	engine := options.factory.(*fakeFactory).engine
	engine.kwsHits = []string{"@stop", "@stop"}
	engine.asrResult = func(int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeKWS)

	submitFrames(t, s, 1, pcmFrame())  // hit opens the window
	submitFrames(t, s, 15, pcmFrame()) // 300 ms of silence ends it

	event, ok := nextEvent(t, s).(protocol.KeywordEvent)
	if !ok {
		t.Fatalf("event = %T, want keyword", event)
	}
	if event.Profile != "interrupt" || event.ID != "stop" || event.Phrase != "stop" {
		t.Fatalf("keyword = %+v", event)
	}
	if event.AudioMs != 20 {
		t.Fatalf("keyword audioMs = %d, want the hit-time 20", event.AudioMs)
	}
	expectNoKeyword(t, s, 100*time.Millisecond)
	if snapshot := engine.snapshot(); snapshot.asrCreates != 1 {
		t.Fatalf("asr creates = %d, want one confirmation decode", snapshot.asrCreates)
	}
}

func TestConfirmationWindowEnds(t *testing.T) {
	t.Run("silence ends the window early", func(t *testing.T) {
		options := kwsOptions(t, keywords.ConfirmASR)
		engine := options.factory.(*fakeFactory).engine
		engine.kwsHits = []string{"@stop"}
		engine.asrResult = func(int) (string, bool) { return "stop", false }
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModeKWS)

		submitFrames(t, s, 1, pcmFrame())
		submitFrames(t, s, 14, pcmFrame()) // 280 ms, below the silence threshold
		syncSession(t, s, 1)
		if snapshot := engine.snapshot(); snapshot.asrCreates != 0 {
			t.Fatalf("decode started before %d ms of silence", 300)
		}
		submitFrames(t, s, 1, pcmFrame()) // 300 ms
		if _, ok := nextEvent(t, s).(protocol.KeywordEvent); !ok {
			t.Fatal("no keyword after the silence threshold")
		}
	})

	t.Run("wall-clock maximum when audio stops", func(t *testing.T) {
		options := kwsOptionsWithSettings(t, keywords.ConfirmASR, map[string]string{
			"SPEECH_KWS_CONFIRM_WINDOW_MS":  "100",
			"SPEECH_KWS_CONFIRM_SILENCE_MS": "50",
		})
		engine := options.factory.(*fakeFactory).engine
		engine.kwsHits = []string{"@stop"}
		engine.asrResult = func(int) (string, bool) { return "stop", false }
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModeKWS)

		submitFrames(t, s, 1, pcmFrame())
		submitFrames(t, s, 2, loudFrame()) // 40 ms, below the 100 ms maximum
		if _, ok := nextEvent(t, s).(protocol.KeywordEvent); !ok {
			t.Fatal("no keyword after the wall-clock window")
		}
	})

	t.Run("maximum window with continuing audio", func(t *testing.T) {
		options := kwsOptions(t, keywords.ConfirmASR)
		engine := options.factory.(*fakeFactory).engine
		engine.kwsHits = []string{"@stop"}
		engine.asrResult = func(int) (string, bool) { return "stop", false }
		s, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		startRun(t, s)
		expectReady(t, s, protocol.ModeKWS)

		submitFrames(t, s, 1, pcmFrame())
		submitFrames(t, s, 39, loudFrame()) // 780 ms, below the maximum
		syncSession(t, s, 2)
		if snapshot := engine.snapshot(); snapshot.asrCreates != 0 {
			t.Fatal("decode started before the maximum window")
		}
		submitFrames(t, s, 1, loudFrame()) // 800 ms
		if _, ok := nextEvent(t, s).(protocol.KeywordEvent); !ok {
			t.Fatal("no keyword at the maximum window")
		}
	})
}

func TestConfirmationMatchRules(t *testing.T) {
	cases := []struct {
		name       string
		match      keywords.MatchMode
		transcript string
		want       bool
	}{
		{
			name:       "standalone rejects the phrase inside a sentence",
			match:      keywords.MatchStandalone,
			transcript: "stop the music",
			want:       false,
		},
		{
			name:       "contains accepts the phrase inside a sentence",
			match:      keywords.MatchContains,
			transcript: "stop the music",
			want:       true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := kwsOptions(t, keywords.ConfirmASR)
			options.Profile.Profile.Match = tc.match
			engine := options.factory.(*fakeFactory).engine
			engine.kwsHits = []string{"@stop"}
			engine.asrResult = func(int) (string, bool) { return tc.transcript, false }
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeKWS)

			submitFrames(t, s, 1, pcmFrame())
			submitFrames(t, s, 15, pcmFrame())
			if !tc.want {
				expectNoKeyword(t, s, 200*time.Millisecond)
				return
			}
			if _, ok := nextEvent(t, s).(protocol.KeywordEvent); !ok {
				t.Fatal("no keyword for an accepted transcript")
			}
		})
	}
}

func TestConfirmationFailsClosed(t *testing.T) {
	cases := []struct {
		name      string
		overrides map[string]string
		configure func(*fakeEngine)
	}{
		{
			name:      "timeout",
			overrides: map[string]string{"SPEECH_KWS_CONFIRM_TIMEOUT_MS": "50"},
			configure: func(engine *fakeEngine) {
				engine.asrResult = func(int) (string, bool) {
					time.Sleep(150 * time.Millisecond)
					return "stop", false
				}
			},
		},
		{
			name:      "asr feed error",
			configure: func(engine *fakeEngine) { engine.asrAcceptErr = errors.New("feed failed") },
		},
		{
			name:      "asr stream error",
			configure: func(engine *fakeEngine) { engine.asrErr = errors.New("stream failed") },
		},
		{
			name: "empty transcript",
			configure: func(engine *fakeEngine) {
				engine.asrResult = func(int) (string, bool) { return "", false }
			},
		},
		{
			name: "non-matching transcript",
			configure: func(engine *fakeEngine) {
				engine.asrResult = func(int) (string, bool) { return "stop the music", false }
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := kwsOptionsWithSettings(t, keywords.ConfirmASR, tc.overrides)
			engine := options.factory.(*fakeFactory).engine
			engine.kwsHits = []string{"@stop"}
			tc.configure(engine)
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeKWS)

			submitFrames(t, s, 1, pcmFrame())
			submitFrames(t, s, 15, pcmFrame())
			expectNoKeyword(t, s, 500*time.Millisecond)
		})
	}
}

func TestConfirmationBudget(t *testing.T) {
	for _, budget := range []int{1, 3} {
		t.Run(fmt.Sprintf("budget %d", budget), func(t *testing.T) {
			options := kwsOptionsWithSettings(t, keywords.ConfirmASR, map[string]string{
				"SPEECH_KWS_CONFIRM_BUDGET_PER_10S": strconv.Itoa(budget),
			})
			engine := options.factory.(*fakeFactory).engine
			engine.asrResult = func(int) (string, bool) { return "stop", false }
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeKWS)

			setHit := func() {
				engine.mu.Lock()
				engine.kwsHits = []string{"@stop"}
				engine.mu.Unlock()
			}
			for attempt := 0; attempt < budget; attempt++ {
				setHit()
				submitFrames(t, s, 1, pcmFrame())
				submitFrames(t, s, 15, pcmFrame())
				if _, ok := nextEvent(t, s).(protocol.KeywordEvent); !ok {
					t.Fatalf("attempt %d did not emit", attempt+1)
				}
			}
			// The next attempt is over budget: no window, no decode, no event.
			setHit()
			submitFrames(t, s, 1, pcmFrame())
			syncSession(t, s, int64(budget))
			submitFrames(t, s, 15, pcmFrame())
			expectNoKeyword(t, s, 100*time.Millisecond)
			if snapshot := engine.snapshot(); snapshot.asrCreates != budget {
				t.Fatalf("asr creates = %d, want %d", snapshot.asrCreates, budget)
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
		{name: "reset", input: ResetInput(), mode: protocol.ModeKWS},
		{name: "gap", input: GapInput(120), mode: protocol.ModeKWS},
		{name: "mode switch", input: ModeInput(protocol.ModeSTT), mode: protocol.ModeSTT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := kwsOptions(t, keywords.ConfirmASR)
			engine := options.factory.(*fakeFactory).engine
			engine.kwsHits = []string{"@stop"}
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeKWS)

			submitFrames(t, s, 1, pcmFrame())
			submitFrames(t, s, 5, pcmFrame())
			if err := s.Submit(tc.input); err != nil {
				t.Fatal(err)
			}
			expectReady(t, s, tc.mode)
			submitFrames(t, s, 15, pcmFrame())
			expectNoKeyword(t, s, 200*time.Millisecond)

			wantCreates := 0
			if tc.mode == protocol.ModeSTT {
				wantCreates = 1 // the mode-switch ASR stream, not a confirmation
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
		{name: "reset", input: ResetInput(), mode: protocol.ModeKWS},
		{name: "gap", input: GapInput(120), mode: protocol.ModeKWS},
		{name: "mode switch", input: ModeInput(protocol.ModeSTT), mode: protocol.ModeSTT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := kwsOptions(t, keywords.ConfirmASR)
			engine := options.factory.(*fakeFactory).engine
			engine.kwsHits = []string{"@stop"}
			engine.asrResult = func(int) (string, bool) { return "stop", false }
			gate := make(chan struct{})
			entered := make(chan struct{}, 1)
			engine.asrGate = gate
			engine.asrEntered = entered
			s, err := New(options)
			if err != nil {
				t.Fatal(err)
			}
			startRun(t, s)
			expectReady(t, s, protocol.ModeKWS)

			submitFrames(t, s, 1, pcmFrame())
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
			expectNoKeyword(t, s, 200*time.Millisecond)
		})
	}
}

func TestConfirmationCloseDuringDecode(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmASR)
	engine := options.factory.(*fakeFactory).engine
	engine.kwsHits = []string{"@stop"}
	engine.asrResult = func(int) (string, bool) { return "stop", false }
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	engine.asrGate = gate
	engine.asrEntered = entered
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeKWS)

	submitFrames(t, s, 1, pcmFrame())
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
		if keyword, ok := event.(protocol.KeywordEvent); ok {
			t.Fatalf("keyword emitted on close: %+v", keyword)
		}
	}
}

func TestConfirmationPingDuringWindow(t *testing.T) {
	options := kwsOptions(t, keywords.ConfirmASR)
	engine := options.factory.(*fakeFactory).engine
	engine.kwsHits = []string{"@stop"}
	engine.asrResult = func(int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeKWS)

	submitFrames(t, s, 1, pcmFrame())
	if err := s.Submit(PingInput(7)); err != nil {
		t.Fatal(err)
	}
	if pong, ok := nextEvent(t, s).(protocol.PongEvent); !ok || pong.ID != 7 {
		t.Fatalf("event = %+v, want pong 7", pong)
	}
	submitFrames(t, s, 15, pcmFrame())
	if _, ok := nextEvent(t, s).(protocol.KeywordEvent); !ok {
		t.Fatal("ping disturbed the confirmation window")
	}
}
