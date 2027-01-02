package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

// testSettings builds a real settings store against the test PostgreSQL database.
func testSettings(t *testing.T, overrides map[string]string) *settings.Store {
	t.Helper()
	dsn := testdb.DSN(t)
	db, err := store.Open(context.Background(), store.Options{URL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	values := map[string]string{
		"PUBLIC_ORIGIN":           "https://example.test",
		"DATABASE_URL":            dsn,
		"SPEECH_AUTH_SERVICE_URL": "http://auth:8082",
	}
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
	t.Cleanup(policy.Close)
	return policy
}

// testGrant builds a verified session-minted stream grant.
func testGrant(purpose, profile, jti string) *authcap.StreamGrant {
	now := time.Now()
	return &authcap.StreamGrant{
		Purpose:           purpose,
		MaxSessionSeconds: 600,
		PhraseProfile:     profile,
		JTI:               jti,
		Subject:           "user:test",
		ClientID:          "test-client",
		SessionID:         "test-session",
		IssuedAt:          now.Unix(),
		ExpiresAt:         now.Add(5 * time.Minute).Unix(),
	}
}

// testProfile builds a valid phrase profile without any model artifacts.
func testProfile(t *testing.T, id string, phraseList ...string) *ProfileSnapshot {
	t.Helper()
	if len(phraseList) == 0 {
		phraseList = []string{"stop"}
	}
	profile := phrases.Profile{
		ID:      id,
		Label:   "Test",
		Enabled: true,
		Phrases: phraseList,
	}
	if err := profile.Validate(); err != nil {
		t.Fatal(err)
	}
	return &ProfileSnapshot{Profile: profile}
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
		message.PhraseProfile = &profile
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

// interruptOptions is a valid STT+interrupt session wired to the interrupt
// profile. The interrupt mode always confirms through ASR.
func interruptOptions(t *testing.T) Options {
	t.Helper()
	options := baseOptions(t)
	stt := testGrant(authcontract.PurposeSTT, "", "jti-stt")
	interrupt := testGrant(authcontract.PurposeInterrupt, "interrupt", "jti-interrupt")
	options.Grants = []*authcap.StreamGrant{stt, interrupt}
	options.JTIs = []string{stt.JTI, interrupt.JTI}
	options.InterruptProfile = testProfile(t, "interrupt", "stop", "cancel")
	options.Start = startMessage(protocol.ModeInterrupt, "interrupt")
	return options
}

// phrasesOptions is a valid STT+phrases session wired to separate profiles,
// starting in phrases mode.
func phrasesOptions(t *testing.T) Options {
	t.Helper()
	options := baseOptions(t)
	stt := testGrant(authcontract.PurposeSTT, "", "jti-stt")
	phrases := testGrant(authcontract.PurposePhrases, "commands", "jti-phrases")
	options.Grants = []*authcap.StreamGrant{stt, phrases}
	options.JTIs = []string{stt.JTI, phrases.JTI}
	options.PhrasesProfile = testProfile(t, "commands", "next song", "stop")
	options.Start = startMessage(protocol.ModePhrases, "commands")
	return options
}

// allProfilesOptions presents all three stream grants with different
// interrupt and phrases profiles, starting in stt mode with no start profile.
func allProfilesOptions(t *testing.T) Options {
	t.Helper()
	options := baseOptions(t)
	stt := testGrant(authcontract.PurposeSTT, "", "jti-stt")
	interrupt := testGrant(authcontract.PurposeInterrupt, "interrupt", "jti-interrupt")
	phrases := testGrant(authcontract.PurposePhrases, "commands", "jti-phrases")
	options.Grants = []*authcap.StreamGrant{stt, interrupt, phrases}
	options.JTIs = []string{stt.JTI, interrupt.JTI, phrases.JTI}
	options.InterruptProfile = testProfile(t, "interrupt", "interrupt-only", "cancel")
	options.PhrasesProfile = testProfile(t, "commands", "next song", "stop")
	options.Start = startMessage(protocol.ModeSTT, "")
	return options
}

// fakeEngine is the shared state behind the fake streams. Every ASR stream is
// identified by a creation index so a test can distinguish the monitor stream
// from the short-lived confirmation streams.
type fakeEngine struct {
	mu sync.Mutex

	log []string

	asrResult func(stream, samples int) (string, bool)
	// asrHits are consumed by the monitor stream (stream 1) one decode at a
	// time. A hit is reported as an endpoint so a test can open a confirmation
	// window without simulating the two-partial stability rule.
	asrHits []string

	asrCreates  int
	asrClosed   int
	asrResets   int
	asrDecodes  int
	asrAccepted int

	asrCreateErr func(stream int) error
	asrAcceptErr func(stream int) error
	asrGate      <-chan struct{}
	asrEntered   chan struct{}
}

// fakeASR implements asrStream over fakeEngine.
type fakeASR struct {
	engine   *fakeEngine
	id       int
	samples  int
	text     string
	endpoint bool
}

func (f *fakeASR) AcceptWaveform(samples []float32) error {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	if f.engine.asrAcceptErr != nil {
		if err := f.engine.asrAcceptErr(f.id); err != nil {
			return err
		}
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
	if f.id == 1 {
		gate, entered = nil, nil
	}
	var hit string
	if f.id == 1 && len(f.engine.asrHits) > 0 {
		hit = f.engine.asrHits[0]
		f.engine.asrHits = f.engine.asrHits[1:]
	}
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
	if hit != "" {
		text, endpoint = hit, true
	} else if fn != nil {
		text, endpoint = fn(f.id, samples)
	}
	f.engine.mu.Lock()
	f.text, f.endpoint = text, endpoint
	f.engine.asrDecodes++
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
	f.engine.asrResets++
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

// fakeFactory implements streamFactory over fakeEngine.
type fakeFactory struct{ engine *fakeEngine }

func (f *fakeFactory) newASR() (asrStream, error) {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	f.engine.asrCreates++
	id := f.engine.asrCreates
	f.engine.log = append(f.engine.log, "asr-create")
	if f.engine.asrCreateErr != nil {
		if err := f.engine.asrCreateErr(id); err != nil {
			return nil, err
		}
	}
	return &fakeASR{engine: f.engine, id: id}, nil
}

// snapshot returns a consistent copy of the interesting counters.
type fakeSnapshot struct {
	log                   []string
	asrCreates, asrClosed int
	asrResets             int
	asrDecodes            int
	asrAccepted           int
}

func (e *fakeEngine) snapshot() fakeSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fakeSnapshot{
		log:         append([]string(nil), e.log...),
		asrCreates:  e.asrCreates,
		asrClosed:   e.asrClosed,
		asrResets:   e.asrResets,
		asrDecodes:  e.asrDecodes,
		asrAccepted: e.asrAccepted,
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
