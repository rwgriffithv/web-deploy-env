package ratelimit

import (
	"testing"
	"time"
)

func TestAllowsUpToLimitThenBlocks(t *testing.T) {
	limiter := New(10)
	start := time.Unix(1_000_000, 0)
	if !limiter.Hit("k", 2, time.Minute, start).Allowed {
		t.Fatal("first hit allowed")
	}
	if !limiter.Hit("k", 2, time.Minute, start).Allowed {
		t.Fatal("second hit allowed")
	}
	if limiter.Hit("k", 2, time.Minute, start).Allowed {
		t.Fatal("third hit blocked")
	}
	if !limiter.Hit("other", 2, time.Minute, start).Allowed {
		t.Fatal("keys are independent")
	}
	if !limiter.Hit("k", 2, time.Minute, start.Add(time.Minute)).Allowed {
		t.Fatal("window resets")
	}
}

func TestReset(t *testing.T) {
	limiter := New(10)
	start := time.Unix(1_000_000, 0)
	limiter.Hit("k", 1, time.Minute, start)
	if limiter.Hit("k", 1, time.Minute, start).Allowed {
		t.Fatal("over limit")
	}
	limiter.Reset("k")
	if !limiter.Hit("k", 1, time.Minute, start).Allowed {
		t.Fatal("reset restores the bucket")
	}
}

func TestEvictionNeverDropsTheCaller(t *testing.T) {
	limiter := New(2)
	start := time.Unix(1_000_000, 0)
	limiter.Hit("a", 5, time.Minute, start)
	limiter.Hit("b", 5, time.Minute, start)
	// At capacity: inserting c evicts another key but not c's own bucket.
	limiter.Hit("c", 5, time.Minute, start)
	if limiter.Size() > 2 {
		t.Fatalf("size = %d", limiter.Size())
	}
	result := limiter.Hit("c", 1, time.Minute, start)
	if result.Allowed {
		t.Fatal("caller's bucket must survive eviction")
	}
}
