package httpapi

import (
	"context"
	"sync"
	"time"
)

// synthesisRateWindow is the fixed per-subject TTS request rate window.
const synthesisRateWindow = time.Minute

// requestBudget counts admitted requests for one capability JTI. The count
// lives until the token expires and resets on restart.
type requestBudget struct {
	count     int
	expiresAt time.Time
}

// rateWindow is one fixed-window request counter.
type rateWindow struct {
	start time.Time
	count int
}

// synthesisGate bounds concurrent synthesis and its wait queue, and owns the
// in-memory per-JTI request budgets and per-subject rate windows. Both maps are
// independently bounded by the live rate-limit max-entries setting.
type synthesisGate struct {
	sem   chan struct{}
	queue chan struct{}

	mu           sync.Mutex
	budgets      map[string]requestBudget
	subjectRates map[string]rateWindow
}

func newSynthesisGate(queueDepth int) *synthesisGate {
	if queueDepth < 0 {
		queueDepth = 0
	}
	return &synthesisGate{
		// v1 supports exactly one synthesizer, so the slot channel has one
		// token. The queue only bounds how many callers may wait for it.
		sem:          make(chan struct{}, 1),
		queue:        make(chan struct{}, queueDepth),
		budgets:      make(map[string]requestBudget),
		subjectRates: make(map[string]rateWindow),
	}
}

// admit acquires the single synthesis slot or waits in the bounded queue. It
// returns false when the queue is full or the caller is canceled while
// waiting; the caller must not release a slot it never acquired.
func (g *synthesisGate) admit(ctx context.Context) bool {
	select {
	case g.sem <- struct{}{}:
		return true
	default:
	}
	select {
	case g.queue <- struct{}{}:
	default:
		return false
	}
	select {
	case g.sem <- struct{}{}:
		<-g.queue
		return true
	case <-ctx.Done():
		<-g.queue
		return false
	}
}

// release returns the synthesis slot.
func (g *synthesisGate) release() { <-g.sem }

// charge consumes one per-subject rate unit and one per-JTI request budget
// unit atomically. It returns an empty code when the request may run, or a
// stable rejection code with the reset time for rate_limited. Rejections
// consume neither counter.
func (g *synthesisGate) charge(
	jti, subject string,
	maxRequests, subjectRateLimit int,
	expiresAt, now time.Time,
	maxEntries int,
) (string, time.Time) {
	if subjectRateLimit < 1 {
		subjectRateLimit = 1
	}
	if maxEntries < 1 {
		maxEntries = 1
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweepLocked(now)

	window, ok := g.subjectRates[subject]
	if !ok || now.Sub(window.start) >= synthesisRateWindow {
		window = rateWindow{start: now}
	}
	if window.count >= subjectRateLimit {
		g.enforceBoundsLocked(maxEntries, subject, jti)
		return "rate_limited", window.start.Add(synthesisRateWindow)
	}

	budget, ok := g.budgets[jti]
	if !ok || (!budget.expiresAt.IsZero() && !now.Before(budget.expiresAt)) {
		budget = requestBudget{expiresAt: expiresAt}
	}
	if budget.count >= maxRequests {
		g.enforceBoundsLocked(maxEntries, subject, jti)
		return "tts_request_limit", time.Time{}
	}

	window.count++
	budget.count++
	g.subjectRates[subject] = window
	g.budgets[jti] = budget
	g.enforceBoundsLocked(maxEntries, subject, jti)
	return "", time.Time{}
}

// sweepLocked drops expired request budgets and expired subject windows.
func (g *synthesisGate) sweepLocked(now time.Time) {
	for key, budget := range g.budgets {
		if !budget.expiresAt.IsZero() && !now.Before(budget.expiresAt) {
			delete(g.budgets, key)
		}
	}
	for key, window := range g.subjectRates {
		if now.Sub(window.start) >= synthesisRateWindow {
			delete(g.subjectRates, key)
		}
	}
}

// enforceBoundsLocked bounds each map independently by maxEntries while never
// evicting the current caller's key.
func (g *synthesisGate) enforceBoundsLocked(maxEntries int, keepSubject, keepJTI string) {
	for len(g.subjectRates) > maxEntries {
		victim := ""
		for key := range g.subjectRates {
			if key == keepSubject {
				continue
			}
			victim = key
			break
		}
		if victim == "" {
			break
		}
		delete(g.subjectRates, victim)
	}
	for len(g.budgets) > maxEntries {
		victim := ""
		for key := range g.budgets {
			if key == keepJTI {
				continue
			}
			victim = key
			break
		}
		if victim == "" {
			break
		}
		delete(g.budgets, victim)
	}
}
