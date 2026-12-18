package uploadguard

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tus/tusd/v2/pkg/handler"
)

type spyLocker struct {
	mu      sync.Mutex
	release func()
}

func (s *spyLocker) NewLock(string) (handler.Lock, error) {
	return &spyLock{parent: s}, nil
}

func (s *spyLocker) requestRelease() func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.release
}

type spyLock struct {
	parent *spyLocker
}

func (l *spyLock) Lock(_ context.Context, requestRelease func()) error {
	l.parent.mu.Lock()
	l.parent.release = requestRelease
	l.parent.mu.Unlock()
	return nil
}

func (l *spyLock) Unlock() error { return nil }

func TestCompletionSafeLockerAllowsReleaseBeforeFinish(t *testing.T) {
	inner := &spyLocker{}
	locker := NewCompletionSafeLocker(inner)
	holder, err := locker.NewLock("upload")
	if err != nil {
		t.Fatal(err)
	}
	var released atomic.Int64
	if err := holder.Lock(context.Background(), func() { released.Add(1) }); err != nil {
		t.Fatal(err)
	}
	if inner.requestRelease() == nil {
		t.Fatal("inner locker received no requestRelease callback")
	}
	inner.requestRelease()()
	if released.Load() != 1 {
		t.Fatalf("requestRelease calls = %d", released.Load())
	}
	if err := holder.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestCompletionSafeLockerSuppressesReleaseDuringFinish(t *testing.T) {
	inner := &spyLocker{}
	locker := NewCompletionSafeLocker(inner)
	holder, err := locker.NewLock("upload")
	if err != nil {
		t.Fatal(err)
	}
	var released atomic.Int64
	if err := holder.Lock(context.Background(), func() { released.Add(1) }); err != nil {
		t.Fatal(err)
	}
	locker.MarkFinishing("upload")
	inner.requestRelease()()
	if released.Load() != 0 {
		t.Fatalf("requestRelease calls = %d during finish", released.Load())
	}
	if err := holder.Unlock(); err != nil {
		t.Fatal(err)
	}

	// A later holder of the same id is not marked as finishing.
	next, err := locker.NewLock("upload")
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Lock(context.Background(), func() { released.Add(1) }); err != nil {
		t.Fatal(err)
	}
	inner.requestRelease()()
	if released.Load() != 1 {
		t.Fatalf("requestRelease calls after re-lock = %d", released.Load())
	}
	if err := next.Unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestCompletionSafeLockerMarkFinishingWithoutHolderIsNoop(t *testing.T) {
	inner := &spyLocker{}
	locker := NewCompletionSafeLocker(inner)
	locker.MarkFinishing("missing")
	lock, err := locker.NewLock("missing")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Lock(context.Background(), func() {}); err != nil {
		t.Fatal(err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
}
