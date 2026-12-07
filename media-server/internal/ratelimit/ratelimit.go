// Package ratelimit implements the media service's fixed-window limiter,
// keyed per route class and client IP.
package ratelimit

import (
	"net"
	"net/http"
	"strings"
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
	return &Limiter{buckets: map[string]*bucket{}, lastSweep: time.Now()}
}

func (l *Limiter) Hit(key string, limit int, window time.Duration, maxEntries int, now time.Time) Result {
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

func (l *Limiter) Size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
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

// IsPrivateAddress reports whether an intermediary at this address may be
// trusted to set forwarding headers.
func IsPrivateAddress(address string) bool {
	ip := net.ParseIP(address)
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

// ClientIP resolves the caller the same way the TypeScript service does: the
// socket address unless the peer is private, in which case a valid
// CF-Connecting-IP wins. X-Client-IP is never trusted here - this service is
// edge-facing and internal callers are authenticated by tokens instead.
// See docs/client-ip.md.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !IsPrivateAddress(host) {
		return host
	}
	if header := r.Header.Get("CF-Connecting-IP"); header != "" {
		candidate := strings.TrimSpace(strings.Split(header, ",")[0])
		if candidate != "" && net.ParseIP(candidate) != nil {
			return candidate
		}
	}
	return host
}

// Class maps a request path to its rate-limit class (empty means exempt).
func Class(url, method string) string {
	switch {
	case strings.HasPrefix(url, "/healthz"):
		return ""
	case strings.HasPrefix(url, "/media/public"):
		return "public"
	case strings.HasPrefix(url, "/media/private"):
		return "private"
	case strings.HasPrefix(url, "/media/uploads"):
		return "upload"
	case strings.HasPrefix(url, "/media/api/v1/maintenance/gc"):
		return "gc"
	case strings.HasPrefix(url, "/media/api/v1/settings") && method != "GET" && method != "HEAD":
		return "settings_write"
	default:
		return "api"
	}
}
