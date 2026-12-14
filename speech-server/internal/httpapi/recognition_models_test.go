//go:build cgo && nolibopusfile

package httpapi_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/models"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/recognizer"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/session"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

// modelEnv is a full recognition stack backed by the pinned KWS/ASR models.
type modelEnv struct {
	server   *httptest.Server
	harness  *authcaptest.Harness
	registry *authcap.Registry
	profiles *profiles.Service
	settings *settings.Store
	dataDir  string
}

// newModelEnv skips unless both model directories are configured, like the
// internal/session model tests.
func newModelEnv(t *testing.T) *modelEnv {
	t.Helper()
	kwsDir := os.Getenv("SPEECH_KWS_MODEL_DIR")
	asrDir := os.Getenv("SPEECH_ASR_MODEL_DIR")
	if kwsDir == "" || asrDir == "" {
		t.Skip("SPEECH_KWS_MODEL_DIR and SPEECH_ASR_MODEL_DIR are not set")
	}
	kwsPaths, err := models.ValidateKWS(kwsDir)
	if err != nil {
		t.Fatalf("validate KWS model: %v", err)
	}
	asrPaths, err := models.ValidateASR(asrDir)
	if err != nil {
		t.Fatalf("validate ASR model: %v", err)
	}
	engine, err := recognizer.New(recognizer.Config{
		KWS:               kwsPaths,
		ASR:               asrPaths,
		ModelThreads:      1,
		KWSMaxActivePaths: 4,
		ASREndpointRule1:  2400 * time.Millisecond,
		ASREndpointRule2:  1200 * time.Millisecond,
		ASREndpointRule3:  20 * time.Second,
	})
	if err != nil {
		t.Fatalf("load recognizer: %v", err)
	}
	t.Cleanup(engine.Close)

	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := store.Open(filepath.Join(dataDir, "db", "speech.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Config{
		PublicOrigin: recognitionPublicOrigin,
		SettingsSeeds: map[string]string{
			// A large input queue keeps a fast test feeder from overflowing.
			"max_queued_audio_ms": "60000",
		},
	}
	policy, err := settings.New(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := keywords.NewCompiler(kwsPaths.Files["bpe.model"], kwsPaths.Files["tokens.txt"])
	if err != nil {
		t.Fatalf("load keyword compiler: %v", err)
	}
	profileService, err := profiles.New(db, compiler)
	if err != nil {
		t.Fatal(err)
	}
	if err := profileService.Load(ctx, policy.Float("kws_score"), policy.Float("kws_threshold")); err != nil {
		t.Fatal(err)
	}
	manager, err := session.NewManager(policy)
	if err != nil {
		t.Fatal(err)
	}
	registry := authcap.NewRegistry()
	harness := authcaptest.New(t)
	api, err := httpapi.New(httpapi.Deps{
		Config:   cfg,
		Store:    db,
		Settings: policy,
		Profiles: profileService,
		Verifier: harness.Verifier,
		Engine:   engine,
		Manager:  manager,
		Registry: registry,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api.Handler())
	t.Cleanup(server.Close)
	return &modelEnv{
		server:   server,
		harness:  harness,
		registry: registry,
		profiles: profileService,
		settings: policy,
		dataDir:  dataDir,
	}
}

// sttToken signs one session-minted speech_stt capability.
func (e *modelEnv) sttToken(t *testing.T, configure func(*authkitjwt.Claims)) string {
	t.Helper()
	return e.harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600}, configure)
}

// kwsToken signs one session-minted speech_kws capability bound to profile.
func (e *modelEnv) kwsToken(t *testing.T, profile string, configure func(*authkitjwt.Claims)) string {
	t.Helper()
	return e.harness.Sign(authcontract.PurposeKWS, map[string]any{
		"kws_profile":         profile,
		"max_session_seconds": 600,
	}, configure)
}

// putProfile stores and compiles one keyword profile.
func (e *modelEnv) putProfile(t *testing.T, id, confirm string, phrases ...string) {
	t.Helper()
	enabled := true
	if _, err := e.profiles.Put(context.Background(), id, profiles.Input{
		Label:    "Test",
		Purpose:  "command",
		Confirm:  confirm,
		Enabled:  &enabled,
		Keywords: phrases,
	}, e.settings.Float("kws_score"), e.settings.Float("kws_threshold")); err != nil {
		t.Fatalf("put profile %q: %v", id, err)
	}
}

// dial opens the recognition WebSocket. An empty origin omits the header, as a
// scripted non-browser client would.
func (e *modelEnv) dial(t *testing.T, origin string, protocols ...string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	options := &websocket.DialOptions{Subprotocols: protocols}
	if origin != "" {
		options.HTTPHeader = http.Header{"Origin": []string{origin}}
	}
	conn, response, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.server.URL, "http")+"/speech/recognition", options)
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("dial: %v (status %d)", err, status)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// wireEvent is a decoded server event.
type wireEvent struct {
	Type    string          `json:"type"`
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Text    string          `json:"text"`
	Session string          `json:"session"`
	Mode    string          `json:"mode"`
	Modes   []string        `json:"modes"`
	Profile string          `json:"profile"`
	Phrase  string          `json:"phrase"`
	ID      json.RawMessage `json:"id"`
}

// startFrame builds a valid opus start message.
func startFrame(mode, profile string) string {
	profileField := ""
	if profile != "" {
		profileField = `"keywordProfile":"` + profile + `",`
	}
	return `{"v":1,"type":"start","mode":"` + mode + `",` + profileField +
		`"codec":"opus","sampleRate":48000,"frameMs":20}`
}

func sendText(t *testing.T, conn *websocket.Conn, message string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, []byte(message)); err != nil {
		t.Fatalf("write text: %v", err)
	}
}

func sendBinary(t *testing.T, conn *websocket.Conn, payload []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("write binary: %v", err)
	}
}

// readEventBefore reads one event before the deadline.
func readEventBefore(t *testing.T, conn *websocket.Conn, deadline time.Time) wireEvent {
	t.Helper()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		t.Fatal("timed out waiting for an event")
	}
	ctx, cancel := context.WithTimeout(context.Background(), remaining)
	defer cancel()
	typ, payload, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("event frame type = %d, want text", typ)
	}
	var event wireEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatalf("decode event %q: %v", payload, err)
	}
	return event
}

// expectEvent reads until the wanted event type, failing on an error event.
func expectEvent(t *testing.T, conn *websocket.Conn, want string, timeout time.Duration) wireEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		event := readEventBefore(t, conn, deadline)
		switch event.Type {
		case want:
			return event
		case "error":
			t.Fatalf("unexpected error event: %+v", event)
		}
	}
}

// readClose asserts the server closed with the wanted status.
func readClose(t *testing.T, conn *websocket.Conn, timeout time.Duration, want websocket.StatusCode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, _, err := conn.Read(ctx)
	if err == nil {
		t.Fatal("expected the connection to close")
	}
	if status := websocket.CloseStatus(err); status != want {
		t.Fatalf("close status = %v, want %v (%v)", status, want, err)
	}
}

// readPacketStream reads the length-prefixed Opus packet fixture format.
func readPacketStream(t *testing.T, name string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audio", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var packets [][]byte
	for offset := 0; offset < len(data); {
		if offset+2 > len(data) {
			t.Fatalf("fixture %s: truncated length at %d", name, offset)
		}
		size := int(binary.BigEndian.Uint16(data[offset:]))
		offset += 2
		if offset+size > len(data) {
			t.Fatalf("fixture %s: packet at %d exceeds the file", name, offset)
		}
		packets = append(packets, data[offset:offset+size])
		offset += size
	}
	if len(packets) == 0 {
		t.Fatalf("fixture %s has no packets", name)
	}
	return packets
}

// waitActive polls the registry until jti reaches want.
func waitActive(t *testing.T, registry *authcap.Registry, jti string, want bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for registry.Active(jti) != want {
		if time.Now().After(deadline) {
			t.Fatalf("JTI %q active = %v, want %v", jti, !want, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRecognitionSTTModelBacked(t *testing.T) {
	env := newModelEnv(t)
	stt := env.sttToken(t, nil)
	conn := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+stt)
	if got := conn.Subprotocol(); got != "speech.v1" {
		t.Fatalf("subprotocol = %q, want speech.v1", got)
	}

	sendText(t, conn, startFrame("stt", ""))
	ready := expectEvent(t, conn, "ready", 15*time.Second)
	if ready.Mode != "stt" || ready.Session == "" {
		t.Fatalf("ready = %+v", ready)
	}

	// Pace the feed so the partial interval (500 ms of wall time) elapses
	// while the segment is still open; a burst decode can endpoint before a
	// partial is due.
	for _, packet := range readPacketStream(t, "asr_sentence_48k_mono_stream.opus") {
		sendBinary(t, conn, packet)
		time.Sleep(5 * time.Millisecond)
	}
	sendText(t, conn, `{"type":"ping","id":42}`)

	deadline := time.Now().Add(60 * time.Second)
	partials, final, pong := 0, false, false
	for !final || !pong {
		event := readEventBefore(t, conn, deadline)
		switch event.Type {
		case "partial":
			if event.Text == "" {
				t.Fatal("empty partial was emitted")
			}
			partials++
		case "final":
			if event.Text == "" {
				t.Fatal("empty final was emitted")
			}
			final = true
		case "pong":
			if string(event.ID) != "42" {
				t.Fatalf("pong id = %s", event.ID)
			}
			pong = true
		case "error":
			t.Fatalf("session error: %+v", event)
		}
	}
	if partials == 0 {
		t.Fatal("no partial was emitted before the final")
	}
}

func TestRecognitionKWSModelBacked(t *testing.T) {
	env := newModelEnv(t)
	env.putProfile(t, "wake", "none", "light up")
	kws := env.kwsToken(t, "wake", nil)
	conn := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+kws)

	sendText(t, conn, startFrame("kws", "wake"))
	ready := expectEvent(t, conn, "ready", 15*time.Second)
	if ready.Mode != "kws" || ready.Session == "" {
		t.Fatalf("ready = %+v", ready)
	}

	for _, packet := range readPacketStream(t, "kws_light_up_48k_mono_stream.opus") {
		sendBinary(t, conn, packet)
	}
	event := expectEvent(t, conn, "keyword", 60*time.Second)
	if event.Profile != "wake" || event.Phrase != "light up" {
		t.Fatalf("keyword = %+v", event)
	}
	if id := strings.Trim(string(event.ID), `"`); id != "light_up" {
		t.Fatalf("keyword id = %q", id)
	}
}

func TestRecognitionModeSwitchResetGapModelBacked(t *testing.T) {
	env := newModelEnv(t)
	env.putProfile(t, "wake", "none", "light up")
	stt := env.sttToken(t, nil)
	kws := env.kwsToken(t, "wake", nil)
	conn := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+stt, "bearer."+kws)

	sendText(t, conn, startFrame("stt", "wake"))
	expectEvent(t, conn, "ready", 15*time.Second)

	packets := readPacketStream(t, "asr_sentence_48k_mono_stream.opus")
	for i := 0; i < 10 && i < len(packets); i++ {
		sendBinary(t, conn, packets[i])
	}
	sendText(t, conn, `{"type":"reset"}`)
	sendText(t, conn, `{"type":"gap","droppedMs":120}`)
	sendText(t, conn, `{"type":"mode","mode":"kws"}`)
	sendText(t, conn, `{"type":"mode","mode":"stt"}`)

	deadline := time.Now().Add(30 * time.Second)
	readies := 0
	for readies < 4 {
		event := readEventBefore(t, conn, deadline)
		switch event.Type {
		case "ready":
			readies++
		case "final":
			t.Fatalf("stale final after reset/gap/mode switch: %+v", event)
		case "error":
			t.Fatalf("session error: %+v", event)
		}
	}
}

func TestRecognitionSecondStartClosesModelBacked(t *testing.T) {
	env := newModelEnv(t)
	stt := env.sttToken(t, nil)
	conn := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+stt)

	sendText(t, conn, startFrame("stt", ""))
	expectEvent(t, conn, "ready", 15*time.Second)

	sendText(t, conn, startFrame("stt", ""))
	event := readEventBefore(t, conn, time.Now().Add(10*time.Second))
	if event.Type != "error" || event.Code != "bad_message" {
		t.Fatalf("second start event = %+v", event)
	}
	readClose(t, conn, 10*time.Second, websocket.StatusPolicyViolation)
}

func TestRecognitionOversizedBinaryFrameModelBacked(t *testing.T) {
	env := newModelEnv(t)
	stt := env.sttToken(t, nil)
	conn := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+stt)

	sendText(t, conn, startFrame("stt", ""))
	expectEvent(t, conn, "ready", 15*time.Second)

	limit := env.settings.Int("max_frame_bytes")
	sendBinary(t, conn, make([]byte, limit+1))
	event := readEventBefore(t, conn, time.Now().Add(10*time.Second))
	if event.Type != "error" || event.Code != "frame_too_large" {
		t.Fatalf("oversized frame event = %+v", event)
	}
	readClose(t, conn, 10*time.Second, websocket.StatusPolicyViolation)
}

func TestRecognitionReconnectReleasesJTIsModelBacked(t *testing.T) {
	env := newModelEnv(t)
	const jti = "jti-reconnect"
	stt := env.sttToken(t, func(claims *authkitjwt.Claims) { claims.JTI = jti })

	conn := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+stt)
	sendText(t, conn, startFrame("stt", ""))
	expectEvent(t, conn, "ready", 15*time.Second)
	if !env.registry.Active(jti) {
		t.Fatal("JTI was not claimed by the active session")
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("close: %v", err)
	}
	waitActive(t, env.registry, jti, false, 10*time.Second)

	// The same capability is reusable after the first session released it.
	reconnected := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+stt)
	sendText(t, reconnected, startFrame("stt", ""))
	expectEvent(t, reconnected, "ready", 15*time.Second)
}

func TestRecognitionAcceptsScriptedClientWithoutOrigin(t *testing.T) {
	env := newModelEnv(t)
	stt := env.sttToken(t, nil)
	conn := env.dial(t, "", "speech.v1", "bearer."+stt)
	sendText(t, conn, startFrame("stt", ""))
	expectEvent(t, conn, "ready", 15*time.Second)
}

// TestRecognitionDoesNotPersistSpeechModelBacked runs one full STT segment and
// asserts the data directory holds only the config database and its SQLite
// sidecars. No audio or transcript file may be written.
func TestRecognitionDoesNotPersistSpeechModelBacked(t *testing.T) {
	env := newModelEnv(t)
	stt := env.sttToken(t, nil)
	conn := env.dial(t, recognitionPublicOrigin, "speech.v1", "bearer."+stt)
	sendText(t, conn, startFrame("stt", ""))
	expectEvent(t, conn, "ready", 15*time.Second)
	for _, packet := range readPacketStream(t, "asr_sentence_48k_mono_stream.opus") {
		sendBinary(t, conn, packet)
		time.Sleep(5 * time.Millisecond)
	}
	expectEvent(t, conn, "final", 60*time.Second)
	_ = conn.Close(websocket.StatusNormalClosure, "")

	allowed := map[string]bool{
		"db/speech.db":         true,
		"db/speech.db-wal":     true,
		"db/speech.db-shm":     true,
		"db/speech.db-journal": true,
	}
	seen := 0
	if err := filepath.Walk(env.dataDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		seen++
		relative, err := filepath.Rel(env.dataDir, path)
		if err != nil {
			return err
		}
		if !allowed[filepath.ToSlash(relative)] {
			t.Errorf("unexpected file under SPEECH_DATA_DIR: %s", relative)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("the config database was not created")
	}
}
