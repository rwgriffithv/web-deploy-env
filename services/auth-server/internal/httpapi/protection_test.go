package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
)

func TestRateLimitedWritesRetryAfter(t *testing.T) {
	server := &Server{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/auth/api/v1/sessions", nil)
	server.writeError(recorder, request, server.rateLimited(store.RateLimitResult{
		Allowed: false, ResetAt: time.Now().Add(5 * time.Second), RetryAfter: 6,
	}))
	if recorder.Code != 429 {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	if got := recorder.Body.String(); got != `{"error":"rate_limited"}` {
		t.Fatalf("body = %q", got)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := recorder.Header().Get("Retry-After"); got != "6" {
		t.Fatalf("Retry-After = %q, want 6", got)
	}
	if server.metrics.rateLimited.Load() != 1 {
		t.Fatalf("rateLimited counter = %d, want 1", server.metrics.rateLimited.Load())
	}
}

func TestWriteErrorOmitsRetryAfterForNonCapacityErrors(t *testing.T) {
	server := &Server{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/auth/api/v1/sessions", nil)
	server.writeError(recorder, request, apierr.New(400, "password_required"))
	if recorder.Code != 400 || recorder.Body.String() != `{"error":"password_required"}` {
		t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After = %q, want empty", got)
	}
}

func TestRateLimitMaxEntriesSettingIsLive(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	raw := func(value int) json.RawMessage {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	if _, err := env.server.settings.Update(ctx, settings.Patch{"rate_limit_max_entries": raw(100)}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	key := "key-live"
	result, err := env.server.hit(ctx, key, "login_rate_limit_per_ip", 1, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Allowed {
		t.Fatalf("first hit rejected: %+v", result)
	}
	result, err = env.server.hit(ctx, key, "login_rate_limit_per_ip", 1, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if result.Allowed {
		t.Fatalf("second hit should be rate limited: %+v", result)
	}
}
