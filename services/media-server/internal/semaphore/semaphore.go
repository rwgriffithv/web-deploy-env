// Package semaphore bounds concurrent image work and the queue waiting for a
// slot, protecting against memory exhaustion from parallel decodes.
package semaphore

import (
	"context"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

type waiter struct {
	ready chan struct{}
	done  bool
}

type Semaphore struct {
	mu     sync.Mutex
	active int
	queue  []*waiter
}

func New() *Semaphore { return &Semaphore{} }

// Acquire takes a slot, waiting in a bounded queue when all slots are busy.
// The returned release function must be called exactly once. A full queue
// fails fast with 503 transform_queue_full.
func (s *Semaphore) Acquire(ctx context.Context, concurrency, maxQueue int) (func(), error) {
	s.mu.Lock()
	if s.active < concurrency {
		s.active++
		s.mu.Unlock()
		return s.releaseFunc(), nil
	}
	if len(s.queue) >= maxQueue {
		s.mu.Unlock()
		return nil, apierr.NewRetryAfter(503, "transform_queue_full", 1)
	}
	w := &waiter{ready: make(chan struct{})}
	s.queue = append(s.queue, w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		return s.releaseFunc(), nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.done {
			// A slot was handed over concurrently; pass it on.
			s.mu.Unlock()
			s.release()
		} else {
			for i, queued := range s.queue {
				if queued == w {
					s.queue = append(s.queue[:i], s.queue[i+1:]...)
					break
				}
			}
			s.mu.Unlock()
		}
		return nil, ctx.Err()
	}
}

func (s *Semaphore) releaseFunc() func() {
	var once sync.Once
	return func() { once.Do(s.release) }
}

func (s *Semaphore) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.queue) > 0 {
		next := s.queue[0]
		s.queue = s.queue[1:]
		next.done = true
		close(next.ready)
		return
	}
	s.active--
}
