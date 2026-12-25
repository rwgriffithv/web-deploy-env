package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
)

func TestRateLimitedRoundsRetryAfterUp(t *testing.T) {
	server := &Server{}
	recorder := httptest.NewRecorder()
	resetAt := time.Now().Add(5*time.Second + 500*time.Millisecond)
	if err := server.rateLimited(recorder, resetAt); err == nil {
		t.Fatal("expected a rate-limit error")
	}
	got := recorder.Header().Get("Retry-After")
	value, err := strconv.Atoi(got)
	if err != nil {
		t.Fatalf("Retry-After = %q, want an integer", got)
	}
	if value != 6 {
		t.Fatalf("Retry-After = %d, want 6 (ceil with a 500ms margin)", value)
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
