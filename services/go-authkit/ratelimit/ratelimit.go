// Package ratelimit implements a process-local fixed-window limiter shared by
// deployment services. Callers own key composition and policy; the limiter
// owns bounded bucket state and fixed-window accounting.
package ratelimit

import (
	"sync"
	"time"
)

const sweepInterval = time.Minute

type bucket struct {
	count   int
	resetAt time.Time
}

// Result is the outcome of one fixed-window admission attempt.
type Result struct {
	Allowed bool
	ResetAt time.Time
}

// Limiter tracks fixed-window counters keyed by caller-defined strings.
type Limiter struct {
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

// New returns an empty limiter. The sweep clock starts on the first Hit call,
// and all time comes from the caller-provided timestamp.
func New() *Limiter {
	return &Limiter{buckets: make(map[string]*bucket)}
}

// Hit records one attempt for key. Invalid limits, windows, and entry bounds
// are normalized defensively. The current caller's bucket is never evicted.
func (l *Limiter) Hit(
	key string,
	limit int,
	window time.Duration,
	maxEntries int,
	now time.Time,
) Result {
	if limit < 1 {
		limit = 1
	}
	if window <= 0 {
		window = time.Second
	}
	if maxEntries < 1 {
		maxEntries = 1
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)

	current, ok := l.buckets[key]
	if !ok || !current.resetAt.After(now) {
		if len(l.buckets) >= maxEntries {
			l.evictLocked(now, maxEntries, key)
		}
		current = &bucket{count: 1, resetAt: now.Add(window)}
		l.buckets[key] = current
		return Result{Allowed: true, ResetAt: current.resetAt}
	}
	current.count++
	return Result{
		Allowed: current.count <= limit,
		ResetAt: current.resetAt,
	}
}

// Reset drops a bucket, for example after a successful login proves the
// caller and clears its failed-attempt window.
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

func (l *Limiter) sweepLocked(now time.Time) {
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < sweepInterval {
		return
	}
	l.lastSweep = now
	for key, entry := range l.buckets {
		if !entry.resetAt.After(now) {
			delete(l.buckets, key)
		}
	}
}

func (l *Limiter) evictLocked(now time.Time, maxEntries int, keep string) {
	for key, entry := range l.buckets {
		if !entry.resetAt.After(now) {
			delete(l.buckets, key)
		}
	}
	for key := range l.buckets {
		if len(l.buckets) < maxEntries {
			return
		}
		// Never evict the caller's own bucket: that would silently reset it.
		if key == keep {
			continue
		}
		delete(l.buckets, key)
	}
}
