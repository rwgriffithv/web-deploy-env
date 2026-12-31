package httpapi

import "context"

// synthesisGate bounds concurrent synthesis and its wait queue. It is a
// pod-local capacity gate only; per-JTI budgets, per-subject rates, and
// capability claims are enforced durably in PostgreSQL by store.ChargeSynthesis
// and store.ClaimSession.
type synthesisGate struct {
	sem   chan struct{}
	queue chan struct{}
}

func newSynthesisGate(queueDepth int) *synthesisGate {
	if queueDepth < 0 {
		queueDepth = 0
	}
	return &synthesisGate{
		// v1 supports exactly one synthesizer, so the slot channel has one
		// token. The queue only bounds how many callers may wait for it.
		sem:   make(chan struct{}, 1),
		queue: make(chan struct{}, queueDepth),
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
