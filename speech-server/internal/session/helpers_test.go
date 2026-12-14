package session

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/protocol"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

// testSettings builds a real settings store in a temporary SQLite database.
func testSettings(t *testing.T, overrides map[string]string) *settings.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "speech.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	values := map[string]string{"SPEECH_PUBLIC_ORIGIN": "https://example.test"}
	for key, value := range overrides {
		values[key] = value
	}
	cfg, err := config.Load(func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := settings.New(context.Background(), db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// testGrant builds a verified session-minted stream grant.
func testGrant(purpose, profile, jti string) *authcap.StreamGrant {
	now := time.Now()
	return &authcap.StreamGrant{
		Purpose:           purpose,
		MaxSessionSeconds: 600,
		KWSProfile:        profile,
		JTI:               jti,
		Subject:           "user:test",
		ClientID:          "test-client",
		SessionID:         "test-session",
		IssuedAt:          now.Unix(),
		ExpiresAt:         now.Add(5 * time.Minute).Unix(),
	}
}

// testProfile compiles a keyword profile with the pinned KWS fixture tokenizer.
func testProfile(t *testing.T, id string, confirm keywords.ConfirmMode, phrases ...string) *ProfileSnapshot {
	t.Helper()
	compiler, err := keywords.NewCompiler(
		filepath.Join("..", "..", "testdata", "kws", "bpe.model"),
		filepath.Join("..", "..", "testdata", "kws", "tokens.txt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(phrases) == 0 {
		phrases = []string{"stop"}
	}
	profile := keywords.Profile{
		ID:       id,
		Label:    "Test",
		Purpose:  "interrupt",
		Match:    keywords.MatchStandalone,
		Confirm:  confirm,
		Enabled:  true,
		Keywords: phrases,
	}
	buffer, err := compiler.Compile(profile, 3.0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	return &ProfileSnapshot{Profile: profile, Buffer: buffer}
}

// startMessage builds a validated-shape start message.
func startMessage(mode protocol.Mode, profile string) protocol.StartMessage {
	message := protocol.StartMessage{
		Type:       protocol.TypeStart,
		Version:    protocol.Version,
		Mode:       mode,
		Codec:      protocol.CodecPCM16,
		SampleRate: protocol.PCM16SampleRate,
		FrameMs:    20,
	}
	if profile != "" {
		message.KeywordProfile = &profile
	}
	return message
}

// pcmFrame is one legal 20 ms PCM16 frame.
func pcmFrame() []byte { return make([]byte, 640) }

// baseOptions is a valid STT-only session wiring with a fake engine.
func baseOptions(t *testing.T) Options {
	t.Helper()
	policy := testSettings(t, nil)
	manager, err := NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}
	grant := testGrant(authcontract.PurposeSTT, "", "jti-stt")
	return Options{
		ID:       "sess-1",
		Subject:  grant.Subject,
		Grants:   []*authcap.StreamGrant{grant},
		JTIs:     []string{grant.JTI},
		Registry: authcap.NewRegistry(),
		Settings: policy,
		Manager:  manager,
		Start:    startMessage(protocol.ModeSTT, ""),
		factory:  &fakeFactory{engine: &fakeEngine{}},
	}
}

// kwsOptions is a valid STT+KWS session wired to the interrupt profile.
func kwsOptions(t *testing.T, confirm keywords.ConfirmMode) Options {
	t.Helper()
	options := baseOptions(t)
	stt := testGrant(authcontract.PurposeSTT, "", "jti-stt")
	kws := testGrant(authcontract.PurposeKWS, "interrupt", "jti-kws")
	options.Grants = []*authcap.StreamGrant{stt, kws}
	options.JTIs = []string{stt.JTI, kws.JTI}
	options.Profile = testProfile(t, "interrupt", confirm)
	options.Start = startMessage(protocol.ModeKWS, "interrupt")
	return options
}

// fakeEngine is the shared state behind the fake streams.
type fakeEngine struct {
	mu sync.Mutex

	log []string

	asrResult func(samples int) (string, bool)
	kwsHits   []string

	asrCreates int
	kwsCreates int
	asrClosed  int
	kwsClosed  int
	kwsResets  int

	asrAccepted int
	kwsAccepted int

	compiled []string
	asrErr   error
	kwsErr   error

	asrAcceptErr error
	asrGate      <-chan struct{}
	asrEntered   chan struct{}
}

// fakeASR implements asrStream over fakeEngine.
type fakeASR struct {
	engine   *fakeEngine
	samples  int
	text     string
	endpoint bool
}

func (f *fakeASR) AcceptWaveform(samples []float32) error {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	if f.engine.asrAcceptErr != nil {
		return f.engine.asrAcceptErr
	}
	f.samples += len(samples)
	f.engine.asrAccepted += len(samples)
	return nil
}

func (f *fakeASR) Decode() string {
	f.engine.mu.Lock()
	fn := f.engine.asrResult
	samples := f.samples
	gate := f.engine.asrGate
	entered := f.engine.asrEntered
	f.engine.mu.Unlock()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		<-gate
	}

	text, endpoint := "", false
	if fn != nil {
		text, endpoint = fn(samples)
	}
	f.engine.mu.Lock()
	f.text, f.endpoint = text, endpoint
	f.engine.mu.Unlock()
	return text
}

func (f *fakeASR) IsEndpoint() bool {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	return f.endpoint
}

func (f *fakeASR) Reset() {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.samples = 0
	f.text = ""
	f.endpoint = false
}

func (f *fakeASR) Close() {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.asrClosed++
	f.engine.log = append(f.engine.log, "asr-close")
}

// fakeKWS implements kwsStream over fakeEngine.
type fakeKWS struct{ engine *fakeEngine }

func (f *fakeKWS) AcceptWaveform(samples []float32) error {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.kwsAccepted += len(samples)
	return nil
}

func (f *fakeKWS) Decode() (string, bool) {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	if len(f.engine.kwsHits) == 0 {
		return "", false
	}
	hit := f.engine.kwsHits[0]
	f.engine.kwsHits = f.engine.kwsHits[1:]
	return hit, true
}

func (f *fakeKWS) Reset() {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.kwsResets++
}

func (f *fakeKWS) Close() {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.kwsClosed++
	f.engine.log = append(f.engine.log, "kws-close")
}

// fakeFactory implements streamFactory over fakeEngine.
type fakeFactory struct{ engine *fakeEngine }

func (f *fakeFactory) newASR() (asrStream, error) {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.asrCreates++
	f.engine.log = append(f.engine.log, "asr-create")
	if f.engine.asrErr != nil {
		return nil, f.engine.asrErr
	}
	return &fakeASR{engine: f.engine}, nil
}

func (f *fakeFactory) newKWS(compiled string) (kwsStream, error) {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.kwsCreates++
	f.engine.compiled = append(f.engine.compiled, compiled)
	f.engine.log = append(f.engine.log, "kws-create")
	if f.engine.kwsErr != nil {
		return nil, f.engine.kwsErr
	}
	return &fakeKWS{engine: f.engine}, nil
}

// snapshot returns a consistent copy of the interesting counters.
type fakeSnapshot struct {
	log                      []string
	asrCreates, kwsCreates   int
	asrClosed, kwsClosed     int
	kwsResets                int
	asrAccepted, kwsAccepted int
}

func (e *fakeEngine) snapshot() fakeSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fakeSnapshot{
		log:         append([]string(nil), e.log...),
		asrCreates:  e.asrCreates,
		kwsCreates:  e.kwsCreates,
		asrClosed:   e.asrClosed,
		kwsClosed:   e.kwsClosed,
		kwsResets:   e.kwsResets,
		asrAccepted: e.asrAccepted,
		kwsAccepted: e.kwsAccepted,
	}
}

// waitRunDone waits until the Run goroutine finished (or never started).
func waitRunDone(t *testing.T, s *Session, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		runDone := s.runDone
		state := s.state
		s.mu.Unlock()
		if runDone != nil {
			select {
			case <-runDone:
			case <-time.After(time.Until(deadline)):
				t.Fatal("Run did not finish")
			}
			return
		}
		if state == lifecycleFinished || state == lifecycleClosed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not start")
		}
		time.Sleep(time.Millisecond)
	}
}

// startRun runs the session in a goroutine and stops it at test cleanup.
func startRun(t *testing.T, s *Session) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		s.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("session Run did not stop")
		}
	})
}

// nextEvent returns the next event or fails on timeout/close.
func nextEvent(t *testing.T, s *Session) protocol.ServerEvent {
	t.Helper()
	select {
	case event, ok := <-s.Events():
		if !ok {
			t.Fatal("events channel closed")
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for event")
		return nil
	}
}

// expectReady consumes and validates the next ready event.
func expectReady(t *testing.T, s *Session, mode protocol.Mode) protocol.ReadyEvent {
	t.Helper()
	event, ok := nextEvent(t, s).(protocol.ReadyEvent)
	if !ok {
		t.Fatalf("event is not ready: %T", event)
	}
	if event.Type != protocol.TypeReady || event.Mode != mode || event.Session != s.ID() {
		t.Fatalf("ready = %+v", event)
	}
	return event
}

// waitClosed drains events until the channel closes.
func waitClosed(t *testing.T, s *Session, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case _, ok := <-s.Events():
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("events channel did not close")
		}
	}
}

// expectNoEvent asserts that no event arrives within window. A closed channel
// counts as no event.
func expectNoEvent(t *testing.T, s *Session, window time.Duration) {
	t.Helper()
	select {
	case event, ok := <-s.Events():
		if ok {
			t.Fatalf("unexpected event %T: %+v", event, event)
		}
	case <-time.After(window):
	}
}
