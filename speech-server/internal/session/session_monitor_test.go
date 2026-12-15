package session

import (
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/protocol"
)

func monitorOptions(t *testing.T) (Options, *fakeEngine) {
	t.Helper()
	options := interruptOptions(t)
	engine := options.factory.(*fakeFactory).engine
	return options, engine
}

func monitorSamples() []float32 { return make([]float32, 320) }

func forceMonitorTick(s *Session) { s.monitorPending = monitorIntervalSamples }

func TestInterruptStableCandidateConfirms(t *testing.T) {
	options, engine := monitorOptions(t)
	engine.asrResult = func(int, int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if snap := engine.snapshot(); snap.asrCreates != 1 {
		t.Fatalf("initial streams = %d, want 1", snap.asrCreates)
	}

	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if s.confirming {
		t.Fatal("single partial opened a confirmation window")
	}
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if !s.confirming {
		t.Fatal("stable candidate did not open a confirmation window")
	}
	if got := s.Stats().Candidates; got != 1 {
		t.Fatalf("candidates = %d, want 1", got)
	}

	finishMonitorWindow(t, s)

	event := nextEvent(t, s)
	phrase, ok := event.(protocol.PhraseEvent)
	if !ok || phrase.Phrase != "stop" {
		t.Fatalf("event = %+v, want phrase stop", event)
	}
	stats := s.Stats()
	if stats.ConfirmAccepted != 1 {
		t.Fatalf("accepted = %d, want 1", stats.ConfirmAccepted)
	}
	if stats.ConfirmRejected != 0 || stats.ConfirmTimeouts != 0 || stats.ConfirmBudgetSuppressed != 0 {
		t.Fatalf("confirmation counters = %+v, want only one acceptance", stats)
	}
	if snap := engine.snapshot(); snap.asrCreates < 2 {
		t.Fatalf("asr streams created = %d, want monitor plus confirmation", snap.asrCreates)
	}
	if snap := engine.snapshot(); snap.asrDecodes < 2 {
		t.Fatalf("asr decodes = %d, want chunked confirmation decodes", snap.asrDecodes)
	}
}

func TestInterruptTransientPrefixDoesNotConfirm(t *testing.T) {
	options, engine := monitorOptions(t)
	texts := []string{"stop", "stopwatch", "stopwatch"}
	index := 0
	engine.asrResult = func(stream, _ int) (string, bool) {
		if stream != 1 {
			return "", false
		}
		if index >= len(texts) {
			return texts[len(texts)-1], false
		}
		text := texts[index]
		index++
		return text, false
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	for range 3 {
		if !s.handleInterruptAudio(monitorSamples()) {
			t.Fatal("monitor handler failed")
		}
		forceMonitorTick(s)
	}
	if s.confirming {
		t.Fatal("transient prefix opened a confirmation window")
	}
	if got := s.Stats().Candidates; got != 0 {
		t.Fatalf("candidates = %d, want 0", got)
	}
}

func TestInterruptEndpointMatchTriggersImmediately(t *testing.T) {
	options, engine := monitorOptions(t)
	engine.asrResult = func(int, int) (string, bool) { return "stop", true }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if !s.confirming {
		t.Fatal("endpoint match did not open a confirmation window")
	}
	if got := s.Stats().Candidates; got != 1 {
		t.Fatalf("candidates = %d, want 1", got)
	}
}

func TestInterruptWritesEveryFrameToRing(t *testing.T) {
	options, engine := monitorOptions(t)
	engine.asrResult = func(int, int) (string, bool) { return "", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	for range 5 {
		if !s.handleInterruptAudio(monitorSamples()) {
			t.Fatal("monitor handler failed")
		}
	}
	captured := s.ring.appendTo(nil)
	if want := 5 * len(monitorSamples()); len(captured) != want {
		t.Fatalf("ring samples = %d, want %d", len(captured), want)
	}
}

func TestInterruptRecordsMaxDecodeDuration(t *testing.T) {
	options, engine := monitorOptions(t)
	engine.asrResult = func(int, int) (string, bool) {
		time.Sleep(5 * time.Millisecond)
		return "", false
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if got := s.Stats().MaxDecodeMs; got < 1 {
		t.Fatalf("max decode ms = %d, want >= 1", got)
	}
}

func TestInterruptEndpointNoMatchResetsStream(t *testing.T) {
	options, engine := monitorOptions(t)
	engine.asrResult = func(int, int) (string, bool) { return "", true }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if s.pendingMonitor != "" {
		t.Fatalf("pending phrase = %q, want empty after endpoint", s.pendingMonitor)
	}
	if snapshot := engine.snapshot(); snapshot.asrResets != 1 {
		t.Fatalf("asr resets = %d, want 1 at the endpoint", snapshot.asrResets)
	}
	if captured := s.ring.appendTo(nil); len(captured) != len(monitorSamples()) {
		t.Fatalf("ring samples = %d, want %d preserved across the endpoint reset", len(captured), len(monitorSamples()))
	}
}

func TestInterruptConfirmationRejectionDoesNotEmit(t *testing.T) {
	options, engine := monitorOptions(t)
	// The monitor sees the phrase, but the confirmation decode of the captured
	// audio does not contain it.
	engine.asrResult = func(stream, _ int) (string, bool) {
		if stream == 1 {
			return "stop", false
		}
		return "top", false
	}
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	finishMonitorWindow(t, s)

	stats := s.Stats()
	if stats.Candidates != 1 {
		t.Fatalf("candidates = %d, want 1", stats.Candidates)
	}
	if stats.ConfirmRejected != 1 {
		t.Fatalf("rejected = %d, want 1", stats.ConfirmRejected)
	}
	if stats.ConfirmAccepted != 0 {
		t.Fatalf("accepted = %d, want 0", stats.ConfirmAccepted)
	}
	select {
	case event := <-s.Events():
		t.Fatalf("rejected confirmation emitted %+v", event)
	default:
	}
}

func TestInterruptBudgetSuppression(t *testing.T) {
	options := interruptOptionsWithSettings(t, map[string]string{
		"SPEECH_INTERRUPT_CONFIRM_BUDGET_PER_10S": "1",
	})
	engine := options.factory.(*fakeFactory).engine
	engine.asrResult = func(int, int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	finishMonitorWindow(t, s)

	// The next stable candidate is over budget: no window, no decode.
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if s.confirming {
		t.Fatal("over-budget candidate opened a confirmation window")
	}
	stats := s.Stats()
	if stats.Candidates != 2 {
		t.Fatalf("candidates = %d, want 2", stats.Candidates)
	}
	if stats.ConfirmBudgetSuppressed != 1 {
		t.Fatalf("budget suppressed = %d, want 1", stats.ConfirmBudgetSuppressed)
	}
	if stats.ConfirmAccepted != 1 {
		t.Fatalf("accepted = %d, want 1", stats.ConfirmAccepted)
	}
	if snapshot := engine.snapshot(); snapshot.asrCreates != 2 {
		t.Fatalf("asr creates = %d, want 2 (initial monitor plus one confirmation)", snapshot.asrCreates)
	}
}

// finishMonitorWindow feeds silent frames until the open confirmation window
// closes, then waits for and applies the decode result.
func finishMonitorWindow(t *testing.T, s *Session) {
	t.Helper()
	for range 20 {
		if !s.confirming {
			break
		}
		if !s.handleInterruptAudio(make([]float32, 320)) {
			t.Fatal("window handler failed")
		}
	}
	if s.confirming {
		t.Fatal("confirmation window did not close on silence")
	}
	select {
	case result := <-s.confirmResults:
		if !s.handleConfirmationResult(result) {
			t.Fatal("confirmation result handling failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation decode did not finish")
	}
}

func TestInterruptModeSwitchUsesASRStreams(t *testing.T) {
	options, engine := monitorOptions(t)
	options.Start = startMessage(protocol.ModeSTT, "interrupt")
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	startRun(t, s)
	expectReady(t, s, protocol.ModeSTT)

	if err := s.Submit(ModeInput(protocol.ModeInterrupt)); err != nil {
		t.Fatal(err)
	}
	expectReady(t, s, protocol.ModeInterrupt)
	if err := s.Submit(ModeInput(protocol.ModeSTT)); err != nil {
		t.Fatal(err)
	}
	expectReady(t, s, protocol.ModeSTT)

	if snapshot := engine.snapshot(); snapshot.asrCreates != 3 {
		t.Fatalf("asr streams created = %d, want 3", snapshot.asrCreates)
	}
}

func TestInterruptModeSwitchClearsPendingPhrase(t *testing.T) {
	options, engine := monitorOptions(t)
	engine.asrResult = func(int, int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if s.pendingMonitor != "stop" {
		t.Fatalf("pending phrase = %q, want stop", s.pendingMonitor)
	}

	if !s.handleMode(protocol.ModeSTT) || !s.handleMode(protocol.ModeInterrupt) {
		t.Fatal("mode switch failed")
	}

	// A new stream must not inherit the pre-switch phrase and confirm on one
	// decode.
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if s.confirming {
		t.Fatal("stale pending phrase from before the mode switch opened a window")
	}
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed")
	}
	if !s.confirming {
		t.Fatal("a fresh stable candidate after the switch did not confirm")
	}
}

func TestInterruptRepeatedMatchesWhileDecodePendingDoNotRecount(t *testing.T) {
	options, engine := monitorOptions(t)
	engine.asrResult = func(int, int) (string, bool) { return "stop", false }
	s, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	forceMonitorTick(s)
	for range 2 {
		if !s.handleInterruptAudio(monitorSamples()) {
			t.Fatal("monitor handler failed")
		}
		forceMonitorTick(s)
	}
	if !s.confirming {
		t.Fatal("stable candidate did not open a confirmation window")
	}

	gate := make(chan struct{})
	engine.mu.Lock()
	engine.asrGate = gate
	engine.mu.Unlock()
	for range 20 {
		if !s.confirming {
			break
		}
		if !s.handleInterruptAudio(make([]float32, 320)) {
			t.Fatal("window handler failed")
		}
	}
	if !s.decodePending {
		t.Fatal("confirmation decode is not pending")
	}
	forceMonitorTick(s)
	if !s.handleInterruptAudio(monitorSamples()) {
		t.Fatal("monitor handler failed while decode pending")
	}
	if got := s.Stats().Candidates; got != 1 {
		t.Fatalf("candidates = %d, want 1", got)
	}

	close(gate)
	select {
	case result := <-s.confirmResults:
		if !s.handleConfirmationResult(result) {
			t.Fatal("confirmation result handling failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation decode did not finish")
	}
}
