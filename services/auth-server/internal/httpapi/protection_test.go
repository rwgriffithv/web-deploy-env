package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
)

func TestRateLimitedRoundsRetryAfterUp(t *testing.T) {
	server := &Server{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/auth/api/v1/sessions", nil)
	resetAt := time.Now().Add(5*time.Second + 500*time.Millisecond)
	server.writeError(recorder, request, server.rateLimited(resetAt))
	if recorder.Code != 429 {
		t.Fatalf("status = %d, want 429", recorder.Code)
	}
	if got := recorder.Body.String(); got != `{"error":"rate_limited"}` {
		t.Fatalf("body = %q", got)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	got := recorder.Header().Get("Retry-After")
	value, err := strconv.Atoi(got)
	if err != nil {
		t.Fatalf("Retry-After = %q, want an integer", got)
	}
	if value != 6 {
		t.Fatalf("Retry-After = %d, want 6 (ceil with a 500ms margin)", value)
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
	if _, err := env.server.settings.Update(ctx, settings.Patch{
		"rate_limit_max_entries": raw(100),
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	for i := 0; i < 100; i++ {
		key := fmt.Sprintf("key-%d", i)
		if result := env.server.hit(key, 1, time.Minute, now); !result.Allowed {
			t.Fatalf("initial hit %q rejected: %+v", key, result)
		}
	}
	const current = "key-100"
	if result := env.server.hit(current, 1, time.Minute, now); !result.Allowed {
		t.Fatalf("new key rejected: %+v", result)
	}
	if result := env.server.hit(current, 1, time.Minute, now); result.Allowed {
		t.Fatalf("current key was evicted and reset: %+v", result)
	}

	evicted := false
	for i := 0; i < 100; i++ {
		key := fmt.Sprintf("key-%d", i)
		if env.server.hit(key, 1, time.Minute, now).Allowed {
			evicted = true
			break
		}
	}
	if !evicted {
		t.Fatal("no old bucket was evicted; live max-entries setting was not applied")
	}
}
