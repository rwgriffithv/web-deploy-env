package ratelimit

import (
	"testing"
	"time"
)

func TestFixedWindowAndReset(t *testing.T) {
	limiter := New()
	now := time.Unix(1000, 0)
	first := limiter.Hit("read:user:alice", 2, 60*time.Second, 100, now)
	if !first.Allowed || first.Limit != 2 || first.Remaining != 1 || first.ResetAt != now.Add(60*time.Second) {
		t.Fatalf("first = %+v", first)
	}
	second := limiter.Hit("read:user:alice", 2, 60*time.Second, 100, now.Add(10*time.Second))
	if !second.Allowed || second.Remaining != 0 || second.ResetAt != first.ResetAt {
		t.Fatalf("second = %+v", second)
	}
	third := limiter.Hit("read:user:alice", 2, 60*time.Second, 100, now.Add(11*time.Second))
	if third.Allowed || third.Remaining != 0 {
		t.Fatalf("third = %+v", third)
	}
	// Separate principals are independent.
	other := limiter.Hit("read:user:bob", 2, 60*time.Second, 100, now.Add(12*time.Second))
	if !other.Allowed || other.Remaining != 1 {
		t.Fatalf("other = %+v", other)
	}
	// Window reset gives a fresh bucket.
	reset := limiter.Hit("read:user:alice", 2, 60*time.Second, 100, now.Add(60*time.Second))
	if !reset.Allowed || reset.Remaining != 1 || reset.ResetAt != now.Add(120*time.Second) {
		t.Fatalf("reset = %+v", reset)
	}
}

func TestBoundedEntriesAndSweep(t *testing.T) {
	limiter := New()
	now := time.Unix(2000, 0)
	for i := 0; i < 100; i++ {
		limiter.Hit("send:user:"+string(rune('a'+i%26))+string(rune('0'+i/26)), 5, 60*time.Second, 10, now)
	}
	if len(limiter.buckets) > 10 {
		t.Fatalf("buckets = %d, want <= 10", len(limiter.buckets))
	}
	// Expired entries are swept after a minute on the next hit.
	later := now.Add(2 * time.Minute)
	limiter.Hit("fresh", 5, 60*time.Second, 10, later)
	if _, ok := limiter.buckets["fresh"]; !ok {
		t.Fatal("fresh bucket missing")
	}
	for key := range limiter.buckets {
		if key != "fresh" {
			t.Fatalf("stale bucket %q survived sweep", key)
		}
	}
}

func TestBoundsAreClamped(t *testing.T) {
	limiter := New()
	now := time.Unix(3000, 0)
	result := limiter.Hit("key", 0, 0, 0, now)
	if !result.Allowed || result.Limit != 1 || result.Remaining != 0 {
		t.Fatalf("clamped result = %+v", result)
	}
	if result.ResetAt != now.Add(time.Second) {
		t.Fatalf("clamped reset = %v", result.ResetAt)
	}
	if len(limiter.buckets) > 1 {
		t.Fatalf("buckets = %d, want 1", len(limiter.buckets))
	}
}
