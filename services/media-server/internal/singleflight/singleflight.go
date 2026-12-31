// Package singleflight allows at most one run of a task at a time; concurrent
// callers fail fast instead of queueing.
package singleflight

import (
	"sync"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

type Flight struct {
	mu      sync.Mutex
	running bool
}

// Run executes task unless another run is in progress, in which case it
// returns 409 already_running.
func Run[T any](f *Flight, task func() (T, error)) (T, error) {
	f.mu.Lock()
	if f.running {
		f.mu.Unlock()
		var zero T
		return zero, apierr.New(409, "already_running")
	}
	f.running = true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running = false
		f.mu.Unlock()
	}()
	return task()
}
