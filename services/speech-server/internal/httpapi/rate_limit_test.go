package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
)

func serveRateLimitRequest(
	t *testing.T,
	api *testAPI,
	method, path, remote string,
	headers map[string]string,
	body string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if remote != "" {
		request.RemoteAddr = remote
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	api.server.Handler().ServeHTTP(recorder, request)
	return recorder
}

func TestEdgeRateLimitClassesAndExemptRoutes(t *testing.T) {
	api := newTestAPIWith(t, config.Config{
		APIToken: testToken,
		SettingsSeeds: map[string]string{
			"rate_limit_assets_per_ip":      "1",
			"rate_limit_recognition_per_ip": "1",
			"rate_limit_synthesis_per_ip":   "1",
			"rate_limit_window_seconds":     "60",
		},
	}, nil, nil)
	remote := "198.51.100.10:4321"
	asset := "/speech/client/v1/speech-client.js"

	// Health and management are exempt and never create or consume edge buckets.
	for i := 0; i < 3; i++ {
		if recorder := serveRateLimitRequest(t, api, http.MethodGet, "/speech/healthz", remote, nil, ""); recorder.Code != http.StatusOK {
			t.Fatalf("health request %d = %d: %s", i, recorder.Code, recorder.Body)
		}
	}
	for i := 0; i < 3; i++ {
		recorder := serveRateLimitRequest(t, api, http.MethodGet, "/speech/api/v1/settings", remote,
			map[string]string{"Authorization": "Bearer " + testToken}, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("settings request %d = %d: %s", i, recorder.Code, recorder.Body)
		}
	}

	// Each edge class has an independent class-prefixed bucket.
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, remote, nil, ""); recorder.Code != http.StatusOK {
		t.Fatalf("first asset = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, remote, nil, ""); recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("second asset = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, "/speech/recognition", remote, nil, ""); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("first recognition = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, "/speech/recognition", remote, nil, ""); recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("second recognition = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodPost, "/speech/synthesis", remote, nil, `{"text":"hello"}`); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("first synthesis = %d: %s", recorder.Code, recorder.Body)
	}
	refusal := serveRateLimitRequest(t, api, http.MethodPost, "/speech/synthesis", remote, nil, `{"text":"hello"}`)
	if refusal.Code != http.StatusTooManyRequests {
		t.Fatalf("second synthesis = %d: %s", refusal.Code, refusal.Body)
	}
	if body := decode[map[string]string](t, refusal); body["error"] != "rate_limited" {
		t.Fatalf("refusal body = %v", body)
	}
	if refusal.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("refusal Cache-Control = %q", refusal.Header().Get("Cache-Control"))
	}
	if refusal.Header().Get("RateLimit-Limit") != "" || refusal.Header().Get("RateLimit-Remaining") != "" ||
		refusal.Header().Get("RateLimit-Reset") != "" {
		t.Fatalf("refusal leaked legacy rate headers: %v", refusal.Header())
	}
}

func TestEdgeRateLimitConsumesBeforeHandlerChecks(t *testing.T) {
	for name, first := range map[string]struct {
		token  bool
		origin string
		body   string
		status int
	}{
		"origin":     {token: true, origin: "https://evil.test", body: `{"text":"hello"}`, status: http.StatusForbidden},
		"capability": {token: false, body: `{"text":"hello"}`, status: http.StatusUnauthorized},
		"body":       {token: true, body: `{"text":""}`, status: http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			harness := authcaptest.New(t)
			synth := &fakeSynthesizer{audioFrames: 1}
			api := newSynthesisAPI(t, harness, synth, config.Config{
				SettingsSeeds: map[string]string{
					"rate_limit_synthesis_per_ip": "1",
					"rate_limit_window_seconds":   "60",
				},
			})
			token := ""
			if first.token {
				token = ttsToken(harness, 100, 10)
			}
			rejected := doSynthesis(t, api, token, first.origin, first.body)
			if rejected.Code != first.status {
				t.Fatalf("first status = %d, want %d: %s", rejected.Code, first.status, rejected.Body)
			}
			valid := doSynthesis(t, api, ttsToken(harness, 100, 10), "", `{"text":"hello"}`)
			if valid.Code != http.StatusTooManyRequests {
				t.Fatalf("second status = %d, want 429: %s", valid.Code, valid.Body)
			}
			if body := decode[map[string]string](t, valid); body["error"] != "rate_limited" {
				t.Fatalf("second body = %v", body)
			}
			retry := parseRetryAfter(t, valid)
			if retry < 1 || retry > 60 {
				t.Fatalf("Retry-After = %d, want 1..60", retry)
			}
			if calls, _, _ := synth.snapshot(); calls != 0 {
				t.Fatalf("synthesizer called %d times despite edge refusal", calls)
			}
		})
	}
}

func TestRecognitionRateLimitRejectsPreUpgrade(t *testing.T) {
	api := newTestAPIWith(t, config.Config{
		APIToken: testToken,
		SettingsSeeds: map[string]string{
			"rate_limit_recognition_per_ip": "1",
			"rate_limit_window_seconds":     "60",
		},
	}, nil, nil)
	request := httptest.NewRequest(http.MethodGet, "/speech/recognition", nil)
	request.RemoteAddr = "198.51.100.11:4321"
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	request.Header.Set("Sec-WebSocket-Protocol", "speech.v1, bearer.invalid")
	first := httptest.NewRecorder()
	api.server.Handler().ServeHTTP(first, request)
	if first.Code == http.StatusSwitchingProtocols || first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first recognition = %d: %s", first.Code, first.Body)
	}
	secondRequest := request.Clone(request.Context())
	second := httptest.NewRecorder()
	api.server.Handler().ServeHTTP(second, secondRequest)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit recognition = %d: %s", second.Code, second.Body)
	}
	if second.Header().Get("Upgrade") != "" {
		t.Fatalf("over-limit recognition attempted upgrade: %v", second.Header())
	}
	if body := decode[map[string]string](t, second); body["error"] != "rate_limited" {
		t.Fatalf("body = %v", body)
	}
	if parseRetryAfter(t, second) < 1 {
		t.Fatal("recognition refusal missing Retry-After")
	}
}

func TestEdgeRateLimitUsesResolvedPrivatePeerClientIP(t *testing.T) {
	api := newTestAPIWith(t, config.Config{
		APIToken: testToken,
		SettingsSeeds: map[string]string{
			"rate_limit_assets_per_ip":  "1",
			"rate_limit_window_seconds": "60",
		},
	}, nil, nil)
	asset := "/speech/client/v1/speech-client.js"
	privatePeer := "172.18.0.4:4321"
	clientA := map[string]string{"CF-Connecting-IP": "198.51.100.1"}
	clientB := map[string]string{"CF-Connecting-IP": "198.51.100.2"}

	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, privatePeer, clientA, ""); recorder.Code != http.StatusOK {
		t.Fatalf("client A first = %d: %s", recorder.Code, recorder.Body)
	}
	// Rotating untrusted headers does not escape client A's bucket.
	spoofed := map[string]string{
		"CF-Connecting-IP": "198.51.100.1",
		"X-Client-IP":      "198.51.100.2",
		"X-Forwarded-For":  "198.51.100.3",
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, privatePeer, spoofed, ""); recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("client A second = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, privatePeer, clientB, ""); recorder.Code != http.StatusOK {
		t.Fatalf("client B first = %d: %s", recorder.Code, recorder.Body)
	}
	// A public peer cannot select a bucket through CF-Connecting-IP.
	publicPeer := "203.0.113.9:4321"
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, publicPeer,
		map[string]string{"CF-Connecting-IP": "198.51.100.7"}, ""); recorder.Code != http.StatusOK {
		t.Fatalf("public peer first = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, publicPeer,
		map[string]string{"CF-Connecting-IP": "198.51.100.8"}, ""); recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("public peer second = %d: %s", recorder.Code, recorder.Body)
	}
}

func TestEdgeRateLimitLiveSettingChange(t *testing.T) {
	api := newTestAPIWith(t, config.Config{
		APIToken:      testToken,
		SettingsSeeds: map[string]string{"rate_limit_assets_per_ip": "10"},
	}, nil, nil)
	asset := "/speech/client/v1/speech-client.js"
	remote := "198.51.100.20:4321"
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, remote, nil, ""); recorder.Code != http.StatusOK {
		t.Fatalf("first asset = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken,
		`{"rate_limit_assets_per_ip":1}`); recorder.Code != http.StatusOK {
		t.Fatalf("lower patch = %d: %s", recorder.Code, recorder.Body)
	}
	refusal := serveRateLimitRequest(t, api, http.MethodGet, asset, remote, nil, "")
	if refusal.Code != http.StatusTooManyRequests {
		t.Fatalf("lowered live limit = %d: %s", refusal.Code, refusal.Body)
	}
	if retry, err := strconv.Atoi(refusal.Header().Get("Retry-After")); err != nil || retry < 1 || retry > 60 {
		t.Fatalf("Retry-After = %q, want 1..60", refusal.Header().Get("Retry-After"))
	}
	if recorder := api.do(t, http.MethodPatch, "/speech/api/v1/settings", testToken,
		`{"rate_limit_assets_per_ip":5}`); recorder.Code != http.StatusOK {
		t.Fatalf("raise patch = %d: %s", recorder.Code, recorder.Body)
	}
	if recorder := serveRateLimitRequest(t, api, http.MethodGet, asset, remote, nil, ""); recorder.Code != http.StatusOK {
		t.Fatalf("raised live limit = %d: %s", recorder.Code, recorder.Body)
	}
}
