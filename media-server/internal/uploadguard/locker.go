package uploadguard

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/tus/tusd/v2/pkg/handler"
)

// CompletionSafeLocker wraps a tusd locker so competing requests can interrupt
// an in-progress body transfer through requestRelease, but cannot interrupt a
// request once its finish/ingest hook has begun.
type CompletionSafeLocker struct {
	inner handler.Locker
	mu    sync.Mutex
	held  map[string]*heldLock
}

type heldLock struct {
	finishing atomic.Bool
}

type wrappedLock struct {
	id     string
	inner  handler.Lock
	parent *CompletionSafeLocker
	held   *heldLock
}

// NewCompletionSafeLocker wraps inner. MarkFinishing must be called when the
// finish/ingest hook starts for an upload.
func NewCompletionSafeLocker(inner handler.Locker) *CompletionSafeLocker {
	return &CompletionSafeLocker{
		inner: inner,
		held:  map[string]*heldLock{},
	}
}

// NewLock returns a completion-safe lock for the upload id.
func (l *CompletionSafeLocker) NewLock(id string) (handler.Lock, error) {
	inner, err := l.inner.NewLock(id)
	if err != nil {
		return nil, err
	}
	return &wrappedLock{id: id, inner: inner, parent: l}, nil
}

// MarkFinishing suppresses requestRelease for the current lock holder of id.
func (l *CompletionSafeLocker) MarkFinishing(id string) {
	l.mu.Lock()
	entry := l.held[id]
	l.mu.Unlock()
	if entry != nil {
		entry.finishing.Store(true)
	}
}

func (w *wrappedLock) Lock(ctx context.Context, requestRelease func()) error {
	entry := &heldLock{}
	err := w.inner.Lock(ctx, func() {
		if entry.finishing.Load() {
			return
		}
		requestRelease()
	})
	if err != nil {
		return err
	}
	w.held = entry
	w.parent.mu.Lock()
	w.parent.held[w.id] = entry
	w.parent.mu.Unlock()
	return nil
}

func (w *wrappedLock) Unlock() error {
	err := w.inner.Unlock()
	w.parent.mu.Lock()
	if w.held != nil && w.parent.held[w.id] == w.held {
		delete(w.parent.held, w.id)
	}
	w.parent.mu.Unlock()
	return err
}
