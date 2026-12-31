package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
) (*Server, string) {
	t.Helper()
	ctx := context.Background()
	dsn := testdb.DSN(t)
	db, err := store.Open(context.Background(), store.Options{URL: dsn})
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
	t.Cleanup(policy.Close)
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
	return server, dsn
}

func TestEdgeRetryAfterComputedFromReset(t *testing.T) {
	for _, test := range []struct {
		name      string
		remaining string
		want      string
	}{
		{name: "rounds up", remaining: "30.2 seconds", want: "31"},
		{name: "minimum one", remaining: "0.5 seconds", want: "1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, dsn := newInternalServer(t, map[string]string{
				"rate_limit_assets_per_ip":  "1",
				"rate_limit_window_seconds": "60",
			}, nil, nil)
			ctx := context.Background()
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close(ctx) }()
			asset := "/speech/client/v1/speech-client.js"
			first := httptest.NewRequest(http.MethodGet, asset, nil)
			first.RemoteAddr = "198.51.100.30:1234"
			firstRecorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(firstRecorder, first)
			if firstRecorder.Code != http.StatusOK {
				t.Fatalf("first status = %d: %s", firstRecorder.Code, firstRecorder.Body)
			}
			if _, err := conn.Exec(ctx,
				`UPDATE rate_limit_buckets
				 SET window_start = clock_timestamp(),
				     window_end = clock_timestamp() + $1::interval
				 WHERE scope = 'assets' AND key = '198.51.100.30'`,
				test.remaining); err != nil {
				t.Fatal(err)
			}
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
	server, dsn := newInternalServer(t, map[string]string{
		"tts_requests_per_minute_per_subject": "1",
		"rate_limit_max_entries":              "100",
	}, internalTestSynth{}, harness.Verifier)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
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
	if _, err := conn.Exec(ctx,
		`UPDATE rate_limit_buckets
		 SET window_start = clock_timestamp(),
		     window_end = clock_timestamp() + interval '15.2 seconds'
		 WHERE scope = 'tts_subject'`); err != nil {
		t.Fatal(err)
	}
	second := send()
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d: %s", second.Code, second.Body)
	}
	if got := second.Header().Get("Retry-After"); got != "16" {
		t.Fatalf("Retry-After = %q, want 16", got)
	}
	if got := second.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}
