package password

import (
	"context"
	"errors"
	"sync"
)

// ErrBusy reports that every active slot was in use and the bounded wait queue
// had no room for another request.
var ErrBusy = errors.New("password work capacity is full")

// Limits returns the live concurrency and queue bounds for the gate. The
// caller owns reading them as one coherent snapshot.
type Limits func() (concurrency, maxQueue int)

type waiter struct {
	ready   chan struct{}
	granted bool
}

// Gate bounds concurrent Argon2id work and the queue waiting for a slot.
// Active work and waiters are process-local, matching the one-instance auth
// architecture.
type Gate struct {
	mu     sync.Mutex
	limits Limits
	active int
	queue  []*waiter
}

func NewGate(limits Limits) *Gate {
	if limits == nil {
		panic("password: nil gate limits")
	}
	return &Gate{limits: limits}
}

// Acquire takes a slot, waiting in a strict FIFO queue when all slots are
// busy. Live concurrency and queue settings are read on every operation; a
// lowered concurrency limit stops new grants until active work drains below
// it, and a lowered queue limit applies to new admissions only.
func (g *Gate) Acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	concurrency, maxQueue := g.normalizedLimitsLocked()
	g.drainLocked(concurrency)
	if len(g.queue) == 0 && g.active < concurrency {
		g.active++
		g.mu.Unlock()
		return g.releaseFunc(), nil
	}
	if len(g.queue) >= maxQueue {
		g.mu.Unlock()
		return nil, ErrBusy
	}
	w := &waiter{ready: make(chan struct{})}
	g.queue = append(g.queue, w)
	g.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			g.abandonGrant()
			return nil, err
		}
		return g.releaseFunc(), nil
	case <-ctx.Done():
		g.mu.Lock()
		if w.granted {
			g.active--
			concurrency, _ := g.normalizedLimitsLocked()
			g.drainLocked(concurrency)
		} else {
			for i, queued := range g.queue {
				if queued == w {
					g.queue = append(g.queue[:i], g.queue[i+1:]...)
					break
				}
			}
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

// TryAcquire takes a slot only if one is immediately available and no older
// waiter is queued. It never waits and never adds a waiter; rehash uses it so
// optional maintenance cannot delay or fail a password operation.
func (g *Gate) TryAcquire() (func(), bool) {
	g.mu.Lock()
	concurrency, _ := g.normalizedLimitsLocked()
	g.drainLocked(concurrency)
	if len(g.queue) == 0 && g.active < concurrency {
		g.active++
		g.mu.Unlock()
		return g.releaseFunc(), true
	}
	g.mu.Unlock()
	return nil, false
}

func (g *Gate) normalizedLimitsLocked() (int, int) {
	concurrency, maxQueue := g.limits()
	if concurrency < 1 {
		concurrency = 1
	}
	if maxQueue < 0 {
		maxQueue = 0
	}
	return concurrency, maxQueue
}

func (g *Gate) drainLocked(concurrency int) {
	for len(g.queue) > 0 && g.active < concurrency {
		next := g.queue[0]
		g.queue = g.queue[1:]
		next.granted = true
		g.active++
		close(next.ready)
	}
}

func (g *Gate) abandonGrant() {
	g.mu.Lock()
	g.active--
	concurrency, _ := g.normalizedLimitsLocked()
	g.drainLocked(concurrency)
	g.mu.Unlock()
}

func (g *Gate) releaseFunc() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.active--
			concurrency, _ := g.normalizedLimitsLocked()
			g.drainLocked(concurrency)
			g.mu.Unlock()
		})
	}
}
