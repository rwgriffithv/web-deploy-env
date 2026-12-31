package ratelimit

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestHitFixedWindowAndReset(t *testing.T) {
	limiter := New()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	window := time.Minute

	first := limiter.Hit("login-ip:192.0.2.10", 2, window, 100, now)
	if !first.Allowed || !first.ResetAt.Equal(now.Add(window)) {
		t.Fatalf("first hit = %+v", first)
	}
	second := limiter.Hit("login-ip:192.0.2.10", 2, window, 100, now.Add(10*time.Second))
	if !second.Allowed || !second.ResetAt.Equal(first.ResetAt) {
		t.Fatalf("second hit = %+v", second)
	}
	third := limiter.Hit("login-ip:192.0.2.10", 2, window, 100, now.Add(20*time.Second))
	if third.Allowed || !third.ResetAt.Equal(first.ResetAt) {
		t.Fatalf("over-limit hit = %+v", third)
	}

	limiter.Reset("login-ip:192.0.2.10")
	afterResetAt := now.Add(30 * time.Second)
	afterReset := limiter.Hit("login-ip:192.0.2.10", 2, window, 100, afterResetAt)
	if !afterReset.Allowed {
		t.Fatalf("reset hit = %+v", afterReset)
	}

	afterWindowAt := afterResetAt.Add(window)
	afterWindow := limiter.Hit("login-ip:192.0.2.10", 2, window, 100, afterWindowAt)
	if !afterWindow.Allowed || !afterWindow.ResetAt.Equal(afterWindowAt.Add(window)) {
		t.Fatalf("next-window hit = %+v", afterWindow)
	}
}

func TestHitNormalizesInvalidInputs(t *testing.T) {
	limiter := New()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	first := limiter.Hit("k", 0, 0, 0, now)
	if !first.Allowed || !first.ResetAt.Equal(now.Add(time.Second)) {
		t.Fatalf("normalized first hit = %+v", first)
	}
	second := limiter.Hit("k", 0, 0, 0, now)
	if second.Allowed {
		t.Fatalf("limit should clamp to 1: %+v", second)
	}

	limiter = New()
	limiter.Hit("a", 1, time.Minute, 0, now)
	limiter.Hit("b", 1, time.Minute, 0, now)
	if len(limiter.buckets) != 1 {
		t.Fatalf("maxEntries should clamp to 1, got %d buckets", len(limiter.buckets))
	}
}

func TestSweepInitializesOnFirstHitAndExpiresBuckets(t *testing.T) {
	limiter := New()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	limiter.Hit("expired", 1, time.Second, 100, now)
	if len(limiter.buckets) != 1 {
		t.Fatalf("expected one bucket, got %d", len(limiter.buckets))
	}

	// First-hit initialization means a later timestamp triggers the sweep even
	// though no wall-clock time was read in New.
	later := now.Add(time.Minute)
	limiter.Hit("fresh", 1, time.Minute, 100, later)
	if _, ok := limiter.buckets["expired"]; ok {
		t.Fatal("expired bucket survived after the sweep interval")
	}
	if _, ok := limiter.buckets["fresh"]; !ok {
		t.Fatal("fresh bucket missing")
	}
}

func TestHitBoundsBucketsWithoutEvictingCurrentKey(t *testing.T) {
	limiter := New()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const maxEntries = 3

	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("key-%d", i)
		result := limiter.Hit(key, 1, time.Minute, maxEntries, now)
		if !result.Allowed {
			t.Fatalf("new key %q rejected: %+v", key, result)
		}
		if len(limiter.buckets) > maxEntries {
			t.Fatalf("bucket count = %d, want <= %d", len(limiter.buckets), maxEntries)
		}
		if _, ok := limiter.buckets[key]; !ok {
			t.Fatalf("current key %q was evicted", key)
		}
	}

	// Parity with the previous per-service limiters: a limit-1 bucket rejects
	// its second attempt and reports the same reset time.
	limiter = New()
	first := limiter.Hit("same", 1, time.Minute, 100, now)
	second := limiter.Hit("same", 1, time.Minute, 100, now.Add(time.Second))
	if !first.Allowed || second.Allowed || !second.ResetAt.Equal(first.ResetAt) {
		t.Fatalf("limit-1 behavior = first %+v second %+v", first, second)
	}
}

func TestHitConcurrent(t *testing.T) {
	limiter := New()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				result := limiter.Hit("shared", 50, time.Minute, 100, now)
				if result.Allowed {
					mu.Lock()
					allowed++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if allowed != 50 {
		t.Fatalf("allowed = %d, want 50", allowed)
	}
}
