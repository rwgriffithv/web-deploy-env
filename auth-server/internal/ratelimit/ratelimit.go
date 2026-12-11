// Package ratelimit implements the fixed-window limiter used for login,
// session, token-confirmation, mutation, and capability buckets. Unlike the
// single-threaded TS original it guards its map with a mutex, since Go handlers
// run concurrently.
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
	mu         sync.Mutex
	buckets    map[string]*bucket
	lastSweep  time.Time
	maxEntries int
}

func New(maxEntries int) *Limiter {
	if maxEntries <= 0 {
		maxEntries = 10_000
	}
	return &Limiter{
		buckets:    make(map[string]*bucket),
		lastSweep:  time.Now(),
		maxEntries: maxEntries,
	}
}

func (l *Limiter) Hit(key string, limit int, window time.Duration, now time.Time) Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)

	current, ok := l.buckets[key]
	if !ok || !current.resetAt.After(now) {
		if len(l.buckets) >= l.maxEntries {
			l.evict(now, key)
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

// Reset drops a bucket (e.g. after a successful login proved the caller).
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

func (l *Limiter) Size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

func (l *Limiter) evict(now time.Time, keep string) {
	for key, entry := range l.buckets {
		if !entry.resetAt.After(now) {
			delete(l.buckets, key)
		}
	}
	if len(l.buckets) < l.maxEntries {
		return
	}
	for key := range l.buckets {
		if len(l.buckets) < l.maxEntries {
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
