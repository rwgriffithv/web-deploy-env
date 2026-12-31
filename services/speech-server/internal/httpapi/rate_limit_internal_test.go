package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/tts"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

type internalTestSynth struct{}

func (internalTestSynth) Synthesize(context.Context, string, float64, tts.Sink) error {
	return nil
}

func newInternalServer(
	t *testing.T,
	seeds map[string]string,
	synth Synthesizer,
	verifier *authcap.Verifier,
) *Server {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(context.Background(), store.Options{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Config{
		APIToken:            "internal-token",
		PublicOrigin:        "https://app.test",
		SettingsSeeds:       seeds,
		TTSMaxBodyBytes:     32768,
		TTSRequestTimeout:   5 * time.Second,
		TTSWriteIdleTimeout: time.Second,
	}
	policy, err := settings.New(ctx, db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	profileService, err := profiles.New(db)
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(Deps{
		Config:   cfg,
		Store:    db,
		Settings: policy,
		Profiles: profileService,
		Contract: authcontract.ExposedContract(synth != nil),
		TTS:      synth,
		Verifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func TestEdgeRetryAfterComputedFromReset(t *testing.T) {
	for _, test := range []struct {
		name   string
		offset time.Duration
		want   string
	}{
		{name: "rounds up", offset: 30*time.Second + 200*time.Millisecond, want: "30"},
		{name: "minimum one", offset: 59*time.Second + 500*time.Millisecond, want: "1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newInternalServer(t, map[string]string{
				"rate_limit_assets_per_ip":  "1",
				"rate_limit_window_seconds": "60",
			}, nil, nil)
			now := time.Now().UTC().Truncate(time.Second)
			server.now = func() time.Time { return now }
			asset := "/speech/client/v1/speech-client.js"
			first := httptest.NewRequest(http.MethodGet, asset, nil)
			first.RemoteAddr = "198.51.100.30:1234"
			firstRecorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(firstRecorder, first)
			if firstRecorder.Code != http.StatusOK {
				t.Fatalf("first status = %d: %s", firstRecorder.Code, firstRecorder.Body)
			}
			now = now.Add(test.offset)
			second := httptest.NewRequest(http.MethodGet, asset, nil)
			second.RemoteAddr = "198.51.100.30:1234"
			secondRecorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(secondRecorder, second)
			if secondRecorder.Code != http.StatusTooManyRequests {
				t.Fatalf("second status = %d: %s", secondRecorder.Code, secondRecorder.Body)
			}
			if got := secondRecorder.Header().Get("Retry-After"); got != test.want {
				t.Fatalf("Retry-After = %q, want %q", got, test.want)
			}
			if got := secondRecorder.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

func TestSynthesisRateLimitedRetryAfterComputed(t *testing.T) {
	harness := authcaptest.New(t)
	server := newInternalServer(t, map[string]string{
		"tts_requests_per_minute_per_subject": "1",
		"rate_limit_max_entries":              "100",
	}, internalTestSynth{}, harness.Verifier)
	now := time.Now().UTC()
	server.now = func() time.Time { return now }
	token := harness.Sign(authcontract.PurposeTTS, map[string]any{
		"max_chars": 100, "max_requests": 10,
	}, nil)
	send := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/speech/synthesis",
			strings.NewReader(`{"text":"hello"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		return recorder
	}
	if first := send(); first.Code != http.StatusOK {
		t.Fatalf("first status = %d: %s", first.Code, first.Body)
	}
	now = now.Add(45*time.Second + 200*time.Millisecond)
	second := send()
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d: %s", second.Code, second.Body)
	}
	if got := second.Header().Get("Retry-After"); got != "15" {
		t.Fatalf("Retry-After = %q, want 15", got)
	}
	if got := second.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}
