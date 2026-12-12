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
	limiter.Hit("a", 1, time.Minute, start)
	limiter.Hit("b", 1, time.Minute, start)
	// At capacity: inserting c evicts one old key but not c's own bucket.
	limiter.Hit("c", 1, time.Minute, start)
	if limiter.Hit("c", 1, time.Minute, start).Allowed {
		t.Fatal("caller's bucket must survive eviction")
	}
	// A fresh bucket allows its second hit; a surviving one is already at
	// the limit. At least one of the two old keys must have been dropped.
	aReset := limiter.Hit("a", 1, time.Minute, start).Allowed
	bReset := false
	if !aReset {
		// a survived, so b must be the key that made room for c.
		bReset = limiter.Hit("b", 1, time.Minute, start).Allowed
	}
	if !aReset && !bReset {
		t.Fatal("no old bucket was evicted at capacity")
	}
}
