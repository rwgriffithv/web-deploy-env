// Package ratelimit implements the message service's fixed-window limiter,
// keyed by rate class and verified principal. It never reads client IP
// headers; the service is backend-only (docs/client-ip.md).
package ratelimit

import (
	"sync"
	"time"
)

type bucket struct {
	count   int
	resetAt time.Time
}

type Result struct {
	Allowed   bool
	Limit     int
	Remaining int
	ResetAt   time.Time
}

type Limiter struct {
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

func New() *Limiter {
	return &Limiter{buckets: map[string]*bucket{}}
}

func (l *Limiter) Hit(key string, limit int, window time.Duration, maxEntries int, now time.Time) Result {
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
	l.sweep(now)

	current, ok := l.buckets[key]
	if !ok || !current.resetAt.After(now) {
		if len(l.buckets) >= maxEntries {
			l.evict(now, maxEntries, key)
		}
		current = &bucket{count: 1, resetAt: now.Add(window)}
		l.buckets[key] = current
		return Result{Allowed: true, Limit: limit, Remaining: limit - 1, ResetAt: current.resetAt}
	}
	current.count++
	return Result{
		Allowed:   current.count <= limit,
		Limit:     limit,
		Remaining: max(limit-current.count, 0),
		ResetAt:   current.resetAt,
	}
}

func (l *Limiter) evict(now time.Time, maxEntries int, keep string) {
	for key, entry := range l.buckets {
		if !entry.resetAt.After(now) {
			delete(l.buckets, key)
		}
	}
	if len(l.buckets) < maxEntries {
		return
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

func (l *Limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for key, entry := range l.buckets {
		if !entry.resetAt.After(now) {
			delete(l.buckets, key)
		}
	}
}
