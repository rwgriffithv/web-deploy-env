package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/recognizer"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/session"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

const recognitionPublicOrigin = "https://app.test"

// recognitionTestServer wires the recognition endpoint with a real verifier
// backed by an in-process auth server. The engine is a zero value: these tests
// stop before any session is created.
type recognitionTestServer struct {
	api      *httpapi.Server
	harness  *authcaptest.Harness
	registry *authcap.Registry
}

func newRecognitionTestServer(t *testing.T, withRecognitionDeps bool) *recognitionTestServer {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(context.Background(), store.Options{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Config{
		PublicOrigin:  recognitionPublicOrigin,
		SettingsSeeds: map[string]string{},
	}
	policy, err := settings.New(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(policy.Close)
	profileService, err := profiles.New(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := profileService.Load(ctx); err != nil {
		t.Fatal(err)
	}
	harness := authcaptest.New(t)
	registry := authcap.NewRegistry()
	deps := httpapi.Deps{
		Config:   cfg,
		Store:    db,
		Settings: policy,
		Profiles: profileService,
		Contract: authcontract.ReleaseContract(),
	}
	if withRecognitionDeps {
		manager, err := session.NewManager(policy)
		if err != nil {
			t.Fatal(err)
		}
		deps.Verifier = harness.Verifier
		deps.Engine = &recognizer.Engine{}
		deps.Manager = manager
		deps.Registry = registry
	}
	api, err := httpapi.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	return &recognitionTestServer{api: api, harness: harness, registry: registry}
}

// do sends one plain HTTP request with the given headers.
func (e *recognitionTestServer) do(t *testing.T, method string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "/speech/recognition", nil)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	e.api.Handler().ServeHTTP(recorder, request)
	return recorder
}

// expectError asserts the status and stable JSON error code.
func expectError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, status, recorder.Body)
	}
	body := decode[map[string]string](t, recorder)
	if body["error"] != code {
		t.Fatalf("error = %q, want %q", body["error"], code)
	}
}

func TestRecognitionRejectsBadOrigin(t *testing.T) {
	env := newRecognitionTestServer(t, true)
	recorder := env.do(t, http.MethodGet, map[string]string{"Origin": "https://evil.test"})
	expectError(t, recorder, http.StatusForbidden, "forbidden_origin")
}

func TestRecognitionAllowsAbsentOrigin(t *testing.T) {
	env := newRecognitionTestServer(t, true)
	// No Origin is accepted for scripted clients; the request then fails on
	// the missing subprotocol, not on origin.
	recorder := env.do(t, http.MethodGet, nil)
	expectError(t, recorder, http.StatusBadRequest, "invalid_subprotocol")
}

func TestRecognitionSubprotocolRejections(t *testing.T) {
	env := newRecognitionTestServer(t, true)
	token := env.harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600}, nil)
	for name, header := range map[string]string{
		"missing speech.v1": "bearer." + token,
		"missing bearer":    "speech.v1",
		"too many bearers":  "speech.v1, bearer.a, bearer.b, bearer.c, bearer.d",
		"empty bearer":      "speech.v1, bearer.",
	} {
		t.Run(name, func(t *testing.T) {
			recorder := env.do(t, http.MethodGet, map[string]string{
				"Origin":                 recognitionPublicOrigin,
				"Sec-WebSocket-Protocol": header,
			})
			expectError(t, recorder, http.StatusBadRequest, "invalid_subprotocol")
		})
	}
}

func TestRecognitionCapabilityRejections(t *testing.T) {
	t.Run("speech_tts is not a stream capability", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		tts := env.harness.Sign(authcontract.PurposeTTS, map[string]any{"max_chars": 100, "max_requests": 1}, nil)
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + tts,
		})
		expectError(t, recorder, http.StatusUnauthorized, "invalid_capability")
	})
	t.Run("wrong signing key", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		token := env.harness.SignWithKey(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600})
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + token,
		})
		expectError(t, recorder, http.StatusUnauthorized, "invalid_capability")
	})
	t.Run("malformed bearer", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer.not-a-jwt",
		})
		expectError(t, recorder, http.StatusUnauthorized, "invalid_capability")
	})
	t.Run("expired capability", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		token := env.harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600},
			func(claims *authkitjwt.Claims) {
				now := time.Now()
				claims.IssuedAt = now.Add(-20 * time.Minute).Unix()
				claims.NotBefore = now.Add(-20 * time.Minute).Unix()
				claims.ExpiresAt = now.Add(-10 * time.Minute).Unix()
			})
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + token,
		})
		expectError(t, recorder, http.StatusUnauthorized, "invalid_capability")
	})
	t.Run("duplicate purpose", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		first := env.harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600}, nil)
		second := env.harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600}, nil)
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + first + ", bearer." + second,
		})
		expectError(t, recorder, http.StatusBadRequest, "invalid_capability")
	})
	t.Run("identity mismatch", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		stt := env.harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600}, nil)
		interrupt := env.harness.Sign(authcontract.PurposeInterrupt, map[string]any{
			"phrase_profile": "interrupt", "max_session_seconds": 600,
		}, func(claims *authkitjwt.Claims) { claims.SessionID = "other-session" })
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + stt + ", bearer." + interrupt,
		})
		expectError(t, recorder, http.StatusBadRequest, "invalid_capability")
	})
	t.Run("missing interrupt phrase_profile claim", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		token := env.harness.Sign(authcontract.PurposeInterrupt, map[string]any{"max_session_seconds": 600}, nil)
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + token,
		})
		expectError(t, recorder, http.StatusUnauthorized, "invalid_capability")
	})
	t.Run("missing phrases phrase_profile claim", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		token := env.harness.Sign(authcontract.PurposePhrases, map[string]any{"max_session_seconds": 600}, nil)
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + token,
		})
		expectError(t, recorder, http.StatusUnauthorized, "invalid_capability")
	})
	t.Run("invalid phrases phrase_profile claim", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		token := env.harness.Sign(authcontract.PurposePhrases, map[string]any{
			"phrase_profile": "Bad", "max_session_seconds": 600,
		}, nil)
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + token,
		})
		expectError(t, recorder, http.StatusUnauthorized, "invalid_capability")
	})
	t.Run("auth unavailable", func(t *testing.T) {
		env := newRecognitionTestServer(t, true)
		token := env.harness.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": 600}, nil)
		env.harness.Server.Close()
		recorder := env.do(t, http.MethodGet, map[string]string{
			"Origin":                 recognitionPublicOrigin,
			"Sec-WebSocket-Protocol": "speech.v1, bearer." + token,
		})
		expectError(t, recorder, http.StatusServiceUnavailable, "auth_unavailable")
	})
}

func TestRecognitionUnavailableWithoutDependencies(t *testing.T) {
	env := newRecognitionTestServer(t, false)
	recorder := env.do(t, http.MethodGet, map[string]string{"Origin": recognitionPublicOrigin})
	expectError(t, recorder, http.StatusServiceUnavailable, "recognition_unavailable")
}

func TestRecognitionRejectsUnsupportedMethod(t *testing.T) {
	env := newRecognitionTestServer(t, true)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		recorder := env.do(t, method, nil)
		expectError(t, recorder, http.StatusMethodNotAllowed, "method_not_allowed")
		if allow := recorder.Header().Get("Allow"); allow != http.MethodGet {
			t.Fatalf("%s Allow = %q", method, allow)
		}
	}
}
