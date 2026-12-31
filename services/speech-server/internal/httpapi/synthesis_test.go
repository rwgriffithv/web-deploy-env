package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/audio"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/tts"
)

// fakeSynthesizer records the request and emits deterministic frames. It can
// block so the handler's concurrency gate can be exercised.
type fakeSynthesizer struct {
	mu    sync.Mutex
	calls int
	text  string
	speed float64

	audioFrames int
	err         error
	started     chan struct{}
	release     chan struct{}
}

func (f *fakeSynthesizer) Synthesize(
	ctx context.Context, text string, speed float64, sink tts.Sink,
) error {
	f.mu.Lock()
	f.calls++
	f.text = text
	f.speed = speed
	audioFrames, err := f.audioFrames, f.err
	started, release := f.started, f.release
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for i := 0; i < audioFrames; i++ {
		if err := sink([]byte{byte(0x10 + i), 0xAB}); err != nil {
			return err
		}
	}
	return err
}

func (f *fakeSynthesizer) snapshot() (int, string, float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.text, f.speed
}

func newSynthesisAPI(
	t *testing.T, harness *authcaptest.Harness, synth httpapi.Synthesizer, cfg config.Config,
) *testAPI {
	t.Helper()
	return newSynthesisAPIWithLogger(t, harness, synth, cfg, nil, nil)
}

func newSynthesisAPIWithLogger(
	t *testing.T,
	harness *authcaptest.Harness,
	synth httpapi.Synthesizer,
	cfg config.Config,
	logger *slog.Logger,
	contract *authkitcontract.Contract,
) *testAPI {
	t.Helper()
	if cfg.APIToken == "" {
		cfg.APIToken = testToken
	}
	if cfg.SettingsSeeds == nil {
		cfg.SettingsSeeds = map[string]string{}
	}
	if cfg.TTSMaxBodyBytes == 0 {
		cfg.TTSMaxBodyBytes = 32768
	}
	if cfg.TTSRequestTimeout == 0 {
		cfg.TTSRequestTimeout = 5 * time.Second
	}
	if cfg.TTSWriteIdleTimeout == 0 {
		cfg.TTSWriteIdleTimeout = time.Second
	}
	if contract == nil {
		release := authcontract.ReleaseContract()
		contract = &release
	}
	return newTestAPIWithContract(t, cfg, synth, harness.Verifier, contract, logger)
}

func ttsToken(harness *authcaptest.Harness, maxChars, maxRequests int) string {
	return harness.Sign(authcontract.PurposeTTS, map[string]any{
		"max_chars":    maxChars,
		"max_requests": maxRequests,
	}, nil)
}

func doSynthesis(
	t *testing.T, api *testAPI, token, origin, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/speech/synthesis", strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	api.server.Handler().ServeHTTP(recorder, request)
	return recorder
}

type wireFrame struct {
	kind    byte
	payload []byte
}

// parseFrames decodes the type/uint24-length stream framing.
func parseFrames(t *testing.T, body []byte) []wireFrame {
	t.Helper()
	var frames []wireFrame
	for len(body) > 0 {
		if len(body) < 4 {
			t.Fatalf("truncated frame header: %d bytes", len(body))
		}
		length := int(body[1])<<16 | int(body[2])<<8 | int(body[3])
		if len(body) < 4+length {
			t.Fatalf("truncated frame payload: want %d, have %d", length, len(body)-4)
		}
		frames = append(frames, wireFrame{
			kind:    body[0],
			payload: append([]byte(nil), body[4:4+length]...),
		})
		body = body[4+length:]
	}
	return frames
}

func TestSynthesisStreamsOpusAndComplete(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 2}
	api := newSynthesisAPI(t, harness, synth, config.Config{})
	token := ttsToken(harness, 1000, 10)

	recorder := doSynthesis(t, api, token, "", `{"text":" Hello world. "}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	header := recorder.Header()
	for name, want := range map[string]string{
		"Content-Type":           "application/vnd.speech.opus-frames",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
		"X-Speech-Sample-Rate":   "48000",
		"X-Speech-Channels":      "1",
		"X-Speech-Frame-Ms":      "20",
	} {
		if got := header.Get(name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	frames := parseFrames(t, recorder.Body.Bytes())
	if len(frames) != 3 {
		t.Fatalf("frames = %d, want 2 audio + complete", len(frames))
	}
	if frames[0].kind != 0x01 || !bytes.Equal(frames[0].payload, []byte{0x10, 0xAB}) {
		t.Fatalf("audio frame 0 = %+v", frames[0])
	}
	if frames[1].kind != 0x01 || !bytes.Equal(frames[1].payload, []byte{0x11, 0xAB}) {
		t.Fatalf("audio frame 1 = %+v", frames[1])
	}
	if frames[2].kind != 0x02 || len(frames[2].payload) != 0 {
		t.Fatalf("complete frame = %+v", frames[2])
	}
	calls, text, speed := synth.snapshot()
	if calls != 1 || text != "Hello world." || speed != 1.0 {
		t.Fatalf("synth saw calls=%d text=%q speed=%v", calls, text, speed)
	}
}

func TestSynthesisRejectsBadRequests(t *testing.T) {
	harness := authcaptest.New(t)
	tests := []struct {
		name       string
		cfg        config.Config
		token      func() string
		origin     string
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name: "empty text", token: func() string { return ttsToken(harness, 100, 1) },
			body: `{"text":"   "}`, wantStatus: 400, wantCode: "invalid_text",
		},
		{
			name: "control character", token: func() string { return ttsToken(harness, 100, 1) },
			body: `{"text":"hello\nworld"}`, wantStatus: 400, wantCode: "invalid_text",
		},
		{
			name: "line separator", token: func() string { return ttsToken(harness, 100, 1) },
			body: `{"text":"hello\u2028world"}`, wantStatus: 400, wantCode: "invalid_text",
		},
		{
			name: "malformed json", token: func() string { return ttsToken(harness, 100, 1) },
			body: `{"text":`, wantStatus: 400, wantCode: "invalid_text",
		},
		{
			name: "unknown field", token: func() string { return ttsToken(harness, 100, 1) },
			body: `{"text":"hello","voice":"x"}`, wantStatus: 400, wantCode: "invalid_text",
		},
		{
			name: "claim character limit", token: func() string { return ttsToken(harness, 5, 1) },
			body: `{"text":"hello world"}`, wantStatus: 400, wantCode: "too_large",
		},
		{
			name: "removed format field", token: func() string { return ttsToken(harness, 100, 1) },
			body: `{"text":"hello","format":"opus"}`, wantStatus: 400, wantCode: "invalid_text",
		},
		{
			name: "missing token", token: func() string { return "" },
			body: `{"text":"hello"}`, wantStatus: 401, wantCode: "unauthorized",
		},
		{
			name: "stream purpose", token: func() string {
				return harness.Sign(authcontract.PurposeSTT,
					map[string]any{"max_session_seconds": 60}, nil)
			},
			body: `{"text":"hello"}`, wantStatus: 401, wantCode: "unauthorized",
		},
		{
			name: "service minted", token: func() string {
				return harness.SignServiceMinted(authcontract.PurposeTTS,
					map[string]any{"max_chars": 100, "max_requests": 1})
			},
			body: `{"text":"hello"}`, wantStatus: 403, wantCode: "forbidden",
		},
		{
			name: "wrong origin", cfg: config.Config{PublicOrigin: "https://app.test"},
			token:  func() string { return ttsToken(harness, 100, 1) },
			origin: "https://evil.test", body: `{"text":"hello"}`,
			wantStatus: 403, wantCode: "forbidden",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synth := &fakeSynthesizer{audioFrames: 1}
			api := newSynthesisAPI(t, harness, synth, test.cfg)
			recorder := doSynthesis(t, api, test.token(), test.origin, test.body)
			if recorder.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, test.wantStatus, recorder.Body)
			}
			var body map[string]string
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %q: %v", recorder.Body.String(), err)
			}
			if body["error"] != test.wantCode {
				t.Fatalf("error = %q, want %q", body["error"], test.wantCode)
			}
			if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
			if calls, _, _ := synth.snapshot(); calls != 0 {
				t.Fatalf("synthesizer was called %d times for a rejected request", calls)
			}
		})
	}
}

func TestSynthesisAcceptsMissingOrigin(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{PublicOrigin: "https://app.test"})
	recorder := doSynthesis(t, api, ttsToken(harness, 100, 1), "", `{"text":"hello"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
}

func TestSynthesisBodyCap(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{TTSMaxBodyBytes: 1024})
	body := `{"text":"` + strings.Repeat("a", 2000) + `"}`
	recorder := doSynthesis(t, api, ttsToken(harness, 4000, 1), "", body)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "too_large" {
		t.Fatalf("body = %v", body)
	}
}

func TestSynthesisLiveCharacterLimitClampsClaim(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{
		SettingsSeeds: map[string]string{"tts_max_chars": "5"},
	})
	recorder := doSynthesis(t, api, ttsToken(harness, 1000, 1), "", `{"text":"hello world"}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "too_large" {
		t.Fatalf("body = %v", body)
	}
}

func TestSynthesisRequestBudget(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{})
	token := ttsToken(harness, 100, 1)
	if recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d: %s", recorder.Code, recorder.Body)
	}
	recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "tts_request_limit" {
		t.Fatalf("body = %v", body)
	}
	if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Fatalf("terminal tts_request_limit Retry-After = %q, want absent", got)
	}
}

func TestSynthesisRateLimit(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{
		SettingsSeeds: map[string]string{"tts_requests_per_minute_per_subject": "1"},
	})
	token := ttsToken(harness, 100, 10)
	if recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d: %s", recorder.Code, recorder.Body)
	}
	recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "rate_limited" {
		t.Fatalf("body = %v", body)
	}
	retry := parseRetryAfter(t, recorder)
	if retry < 1 || retry > 60 {
		t.Fatalf("Retry-After = %d, want whole seconds in 1..60", retry)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := recorder.Header().Get(header); got != "" {
			t.Fatalf("legacy header %s = %q, want absent", header, got)
		}
	}
}

func parseRetryAfter(t *testing.T, recorder *httptest.ResponseRecorder) int {
	t.Helper()
	raw := recorder.Header().Get("Retry-After")
	if raw == "" {
		t.Fatal("missing Retry-After")
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		t.Fatalf("Retry-After = %q, want positive whole seconds", raw)
	}
	return value
}

func TestSynthesisSubjectRateSharedAcrossJTI(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{
		SettingsSeeds: map[string]string{
			"tts_requests_per_minute_per_subject": "1",
			"tts_max_requests":                    "100",
		},
	})
	first := ttsToken(harness, 100, 10)
	second := ttsToken(harness, 100, 10)
	if recorder := doSynthesis(t, api, first, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d: %s", recorder.Code, recorder.Body)
	}
	recorder := doSynthesis(t, api, second, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("second JTI status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "rate_limited" {
		t.Fatalf("body = %v", body)
	}
	if got := parseRetryAfter(t, recorder); got < 1 || got > 60 {
		t.Fatalf("Retry-After = %d, want whole seconds in 1..60", got)
	}
}

func TestSynthesisLiveMaxRequestsClampAndRestore(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{
		SettingsSeeds: map[string]string{
			"tts_max_requests":                    "5",
			"tts_requests_per_minute_per_subject": "10",
		},
	})
	token := ttsToken(harness, 100, 10)
	for i := 0; i < 3; i++ {
		if recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
			t.Fatalf("initial request %d status = %d: %s", i, recorder.Code, recorder.Body)
		}
	}
	if recorder := api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken,
		`{"tts_max_requests":2}`); recorder.Code != http.StatusOK {
		t.Fatalf("lower patch = %d: %s", recorder.Code, recorder.Body)
	}
	recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("lowered ceiling status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "tts_request_limit" {
		t.Fatalf("lowered ceiling body = %v", body)
	}
	if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Fatalf("lowered ceiling Retry-After = %q, want absent", got)
	}
	if recorder := api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken,
		`{"tts_max_requests":5}`); recorder.Code != http.StatusOK {
		t.Fatalf("restore patch = %d: %s", recorder.Code, recorder.Body)
	}
	for i := 0; i < 2; i++ {
		if recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
			t.Fatalf("restored request %d status = %d: %s", i, recorder.Code, recorder.Body)
		}
	}
	recorder = doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("restored ceiling status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "tts_request_limit" {
		t.Fatalf("restored ceiling body = %v", body)
	}
}

func TestSynthesisClaimClampedByLiveCeiling(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{
		SettingsSeeds: map[string]string{
			"tts_max_requests":                    "2",
			"tts_requests_per_minute_per_subject": "10",
		},
	})
	token := ttsToken(harness, 100, 10)
	for i := 0; i < 2; i++ {
		if recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
			t.Fatalf("request %d status = %d: %s", i, recorder.Code, recorder.Body)
		}
	}
	recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("clamped status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "tts_request_limit" {
		t.Fatalf("clamped body = %v", body)
	}
}

func TestSynthesisRejectedRequestsConsumeNoTTSLimits(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{
		PublicOrigin: "https://app.test",
		SettingsSeeds: map[string]string{
			"tts_max_requests":                    "1",
			"tts_requests_per_minute_per_subject": "1",
		},
	})
	token := ttsToken(harness, 100, 10)
	if recorder := doSynthesis(t, api, token, "https://evil.test", `{"text":"hello"}`); recorder.Code != http.StatusForbidden {
		t.Fatalf("bad origin status = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := doSynthesis(t, api, "", "", `{"text":"hello"}`); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := doSynthesis(t, api, token, "", `{"text":""}`); recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid body status = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
		t.Fatalf("valid request after rejections status = %d: %s", recorder.Code, recorder.Body)
	}
}

func TestSynthesisBusyWhenQueueFull(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{
		audioFrames: 1,
		started:     make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	api := newSynthesisAPI(t, harness, synth, config.Config{
		TTSQueueDepth: 0,
		SettingsSeeds: map[string]string{
			"tts_max_requests":                    "2",
			"tts_requests_per_minute_per_subject": "10",
		},
	})
	token := ttsToken(harness, 100, 10)
	server := httptest.NewServer(api.server.Handler())
	defer server.Close()

	firstDone := make(chan int, 1)
	go func() {
		request, _ := http.NewRequest(http.MethodPost, server.URL+"/speech/synthesis",
			strings.NewReader(`{"text":"hello"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		response, err := server.Client().Do(request)
		if err != nil {
			firstDone <- 0
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		firstDone <- response.StatusCode
	}()
	select {
	case <-synth.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first synthesis did not start")
	}
	second := doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d: %s", second.Code, second.Body)
	}
	if body := decode[map[string]string](t, second); body["error"] != "tts_busy" {
		t.Fatalf("body = %v", body)
	}
	if got := second.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("tts_busy Retry-After = %q, want 1", got)
	}
	close(synth.release)
	select {
	case status := <-firstDone:
		if status != http.StatusOK {
			t.Fatalf("first status = %d", status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first synthesis did not finish")
	}
	// The busy rejection must not have consumed the remaining request budget.
	if recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`); recorder.Code != http.StatusOK {
		t.Fatalf("post-busy status = %d: %s", recorder.Code, recorder.Body)
	}
	recorder := doSynthesis(t, api, token, "", `{"text":"hello"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("budget exhaustion status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "tts_request_limit" {
		t.Fatalf("budget exhaustion body = %v", body)
	}
}

func TestSynthesisMidStreamFailureSendsErrorFrame(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1, err: tts.ErrSynthesis}
	api := newSynthesisAPI(t, harness, synth, config.Config{})
	recorder := doSynthesis(t, api, ttsToken(harness, 100, 1), "", `{"text":"hello"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	frames := parseFrames(t, recorder.Body.Bytes())
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want audio + error", len(frames))
	}
	if frames[0].kind != 0x01 {
		t.Fatalf("first frame kind = %#x", frames[0].kind)
	}
	if frames[1].kind != 0x03 {
		t.Fatalf("second frame kind = %#x", frames[1].kind)
	}
	var payload map[string]string
	if err := json.Unmarshal(frames[1].payload, &payload); err != nil {
		t.Fatalf("error payload %q: %v", frames[1].payload, err)
	}
	if payload["error"] != "synthesis_failed" {
		t.Fatalf("error payload = %v", payload)
	}
	if bytes.Contains(frames[1].payload, []byte("hello")) {
		t.Fatal("error payload echoed the input text")
	}
}

func TestSynthesisClientCancelStopsStream(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{
		audioFrames: 5,
		started:     make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	api := newSynthesisAPI(t, harness, synth, config.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequestWithContext(ctx, http.MethodPost,
		"/speech/synthesis", strings.NewReader(`{"text":"hello"}`))
	request.Header.Set("Authorization", "Bearer "+ttsToken(harness, 100, 1))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		api.server.Handler().ServeHTTP(recorder, request)
		close(done)
	}()
	select {
	case <-synth.started:
	case <-time.After(2 * time.Second):
		t.Fatal("synthesis did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after client cancel")
	}
	if frames := parseFrames(t, recorder.Body.Bytes()); len(frames) != 0 {
		t.Fatalf("canceled request emitted %d frames", len(frames))
	}
}

func TestSynthesisServerCloseCancelsStream(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{
		audioFrames: 5,
		started:     make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	api := newSynthesisAPI(t, harness, synth, config.Config{})
	request := httptest.NewRequest(http.MethodPost,
		"/speech/synthesis", strings.NewReader(`{"text":"hello"}`))
	request.Header.Set("Authorization", "Bearer "+ttsToken(harness, 100, 1))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		api.server.Handler().ServeHTTP(recorder, request)
		close(done)
	}()
	select {
	case <-synth.started:
	case <-time.After(2 * time.Second):
		t.Fatal("synthesis did not start")
	}
	api.server.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after server close")
	}
	if frames := parseFrames(t, recorder.Body.Bytes()); len(frames) != 0 {
		t.Fatalf("shutdown emitted %d frames", len(frames))
	}
}

func TestSynthesisLogsContainNoText(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	api := newSynthesisAPIWithLogger(t, harness, synth, config.Config{}, logger, nil)
	const secret = "A secret sentence."
	recorder := doSynthesis(t, api, ttsToken(harness, 100, 1), "",
		`{"text":"`+secret+`"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), "secret") {
		t.Fatalf("logs contain the input text: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `"msg":"synthesis"`) {
		t.Fatalf("missing synthesis log line: %s", logs.String())
	}
}

func TestSynthesisCapabilityContractExposesTTS(t *testing.T) {
	harness := authcaptest.New(t)
	synth := &fakeSynthesizer{audioFrames: 1}
	api := newSynthesisAPI(t, harness, synth, config.Config{})
	recorder := api.do(t, http.MethodGet, "/speech/api/v1/capability-contract", testToken, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	contract := decode[contractWire](t, recorder)
	names := make([]string, 0, len(contract.Purposes))
	for _, purpose := range contract.Purposes {
		names = append(names, purpose.Name)
	}
	want := []string{authcontract.PurposeSTT, authcontract.PurposeInterrupt, authcontract.PurposePhrases, authcontract.PurposeTTS}
	if len(names) != len(want) {
		t.Fatalf("purposes = %v", names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("purposes = %v, want %v", names, want)
		}
	}
}

func TestSynthesisNilEngineIsUnavailable(t *testing.T) {
	harness := authcaptest.New(t)
	api := newSynthesisAPI(t, harness, nil, config.Config{})
	recorder := doSynthesis(t, api, ttsToken(harness, 100, 1), "", `{"text":"hello"}`)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	if body := decode[map[string]string](t, recorder); body["error"] != "synthesis_unavailable" {
		t.Fatalf("body = %v", body)
	}
	if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Fatalf("synthesis_unavailable Retry-After = %q, want absent", got)
	}
}

// TestSynthesisModelBacked exercises the full handler -> Piper/VITS -> frame
// pipeline when a fetched model is available. CI sets SPEECH_TTS_MODEL_DIR.
func TestSynthesisModelBacked(t *testing.T) {
	dir := os.Getenv("SPEECH_TTS_MODEL_DIR")
	if dir == "" {
		t.Skip("SPEECH_TTS_MODEL_DIR is not set")
	}
	voice := os.Getenv("SPEECH_TTS_VOICE_ID")
	if voice == "" {
		voice = "en_US-ljspeech-medium"
	}
	if _, err := os.Stat(filepath.Join(dir, voice+".onnx")); err != nil {
		t.Skipf("TTS model is not available: %v", err)
	}
	if !audio.OpusAvailable {
		t.Skip("libopus is not available in this build")
	}
	engine, err := tts.New(tts.Config{
		ModelDir:         dir,
		VoiceID:          voice,
		Threads:          1,
		SentenceMaxChars: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	harness := authcaptest.New(t)
	api := newSynthesisAPI(t, harness, engine, config.Config{})

	recorder := doSynthesis(t, api, ttsToken(harness, 1000, 1), "",
		`{"text":"The speech server is ready."}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body)
	}
	frames := parseFrames(t, recorder.Body.Bytes())
	if len(frames) < 3 {
		t.Fatalf("frames = %d, want at least two audio frames and complete", len(frames))
	}
	last := frames[len(frames)-1]
	if last.kind != 0x02 || len(last.payload) != 0 {
		t.Fatalf("last frame = %+v, want complete", last)
	}
	audioFrames := frames[:len(frames)-1]
	decoder, err := audio.NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	for i, frame := range audioFrames {
		if frame.kind != 0x01 {
			t.Fatalf("frame %d kind = %#x", i, frame.kind)
		}
		samples, duration, err := decoder.Decode(frame.payload)
		if err != nil {
			t.Fatalf("decode frame %d: %v", i, err)
		}
		if duration != 20*time.Millisecond || len(samples) != audio.SynthesisOpusFrameSamples {
			t.Fatalf("frame %d = %d samples in %s", i, len(samples), duration)
		}
	}
}
