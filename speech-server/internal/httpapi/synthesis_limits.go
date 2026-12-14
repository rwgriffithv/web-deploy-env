package httpapi

import (
	"context"
	"sync"
	"time"
)

const (
	// synthesisRateWindow is the fixed per-JTI and per-subject rate window.
	synthesisRateWindow = time.Minute
	// synthesisGateSweepThreshold bounds the in-memory limiter maps before a
	// sweep drops expired request budgets and stale rate windows.
	synthesisGateSweepThreshold = 256
)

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
// in-memory per-JTI request budgets and per-JTI/per-subject rate windows.
type synthesisGate struct {
	sem   chan struct{}
	queue chan struct{}

	mu      sync.Mutex
	budgets map[string]requestBudget
	rates   map[string]rateWindow
}

func newSynthesisGate(queueDepth int) *synthesisGate {
	if queueDepth < 0 {
		queueDepth = 0
	}
	return &synthesisGate{
		// v1 supports exactly one synthesizer, so the slot channel has one
		// token. The queue only bounds how many callers may wait for it.
		sem:     make(chan struct{}, 1),
		queue:   make(chan struct{}, queueDepth),
		budgets: make(map[string]requestBudget),
		rates:   make(map[string]rateWindow),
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

// charge consumes one request budget and one rate unit for an admitted
// request. It returns an empty code when the request may run, or the stable
// error code when a limit is already reached. Both counters are consumed
// atomically so a rejection never charges a request budget.
func (g *synthesisGate) charge(
	jti, subject string,
	maxRequests, rateLimit int,
	expiresAt, now time.Time,
) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.budgets) > synthesisGateSweepThreshold ||
		len(g.rates) > synthesisGateSweepThreshold {
		g.sweepLocked(now)
	}
	jtiKey := "jti:" + jti
	subjectKey := "sub:" + subject
	jtiRate := g.rateLocked(jtiKey, now)
	subjectRate := g.rateLocked(subjectKey, now)
	if jtiRate.count >= rateLimit || subjectRate.count >= rateLimit {
		return "rate_limited"
	}
	budget, ok := g.budgets[jti]
	if !ok || (!budget.expiresAt.IsZero() && !now.Before(budget.expiresAt)) {
		budget = requestBudget{expiresAt: expiresAt}
	}
	if budget.count >= maxRequests {
		return "tts_request_limit"
	}
	budget.count++
	g.budgets[jti] = budget
	jtiRate.count++
	subjectRate.count++
	g.rates[jtiKey] = jtiRate
	g.rates[subjectKey] = subjectRate
	return ""
}

func (g *synthesisGate) rateLocked(key string, now time.Time) rateWindow {
	window, ok := g.rates[key]
	if !ok || now.Sub(window.start) >= synthesisRateWindow {
		return rateWindow{start: now}
	}
	return window
}

// sweepLocked drops expired request budgets and rate windows that can no
// longer be current.
func (g *synthesisGate) sweepLocked(now time.Time) {
	for key, budget := range g.budgets {
		if !budget.expiresAt.IsZero() && !now.Before(budget.expiresAt) {
			delete(g.budgets, key)
		}
	}
	for key, window := range g.rates {
		if now.Sub(window.start) >= 2*synthesisRateWindow {
			delete(g.rates, key)
		}
	}
}
