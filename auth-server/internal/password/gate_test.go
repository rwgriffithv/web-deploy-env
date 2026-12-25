package password

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type gateLimits struct {
	mu          sync.Mutex
	concurrency int
	maxQueue    int
}

func newGateLimits(concurrency, maxQueue int) *gateLimits {
	return &gateLimits{concurrency: concurrency, maxQueue: maxQueue}
}

func (l *gateLimits) snapshot() (int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.concurrency, l.maxQueue
}

func (l *gateLimits) set(concurrency, maxQueue int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.concurrency = concurrency
	l.maxQueue = maxQueue
}

func queueLen(gate *Gate) int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return len(gate.queue)
}

func activeCount(gate *Gate) int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.active
}

func waitForQueue(t *testing.T, gate *Gate, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gate.mu.Lock()
		got := len(gate.queue)
		gate.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue length did not reach %d (currently %d)", want, queueLen(gate))
}

func acquireAsync(gate *Gate, ctx context.Context) <-chan struct {
	release func()
	err     error
} {
	result := make(chan struct {
		release func()
		err     error
	}, 1)
	go func() {
		release, err := gate.Acquire(ctx)
		result <- struct {
			release func()
			err     error
		}{release: release, err: err}
	}()
	return result
}

func receiveRelease(t *testing.T, result <-chan struct {
	release func()
	err     error
}) func() {
	t.Helper()
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatalf("Acquire failed: %v", got.err)
		}
		return got.release
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gate grant")
		return nil
	}
}

func TestGateFIFOAndQueueBound(t *testing.T) {
	gate := NewGate(newGateLimits(1, 2).snapshot)
	ctx := context.Background()
	first, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 1)
	third := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 2)
	if _, err := gate.Acquire(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("full queue error = %v, want ErrBusy", err)
	}
	if activeCount(gate) != 1 {
		t.Fatalf("active before release = %d, want 1", activeCount(gate))
	}

	first()
	releaseSecond := receiveRelease(t, second)
	if queueLen(gate) != 1 || activeCount(gate) != 1 {
		t.Fatalf("after first release queue=%d active=%d", queueLen(gate), activeCount(gate))
	}
	releaseSecond()
	releaseThird := receiveRelease(t, third)
	if queueLen(gate) != 0 || activeCount(gate) != 1 {
		t.Fatalf("after second release queue=%d active=%d", queueLen(gate), activeCount(gate))
	}
	releaseThird()
	if activeCount(gate) != 0 {
		t.Fatalf("active after all releases = %d", activeCount(gate))
	}
}

func TestGateRaiseDoesNotBypassQueuedWaiters(t *testing.T) {
	limits := newGateLimits(1, 3)
	gate := NewGate(limits.snapshot)
	ctx := context.Background()
	releaseActive, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waiterA := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 1)
	waiterB := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 2)

	limits.set(3, 3)
	newcomer := acquireAsync(gate, ctx)
	releaseA := receiveRelease(t, waiterA)
	releaseB := receiveRelease(t, waiterB)
	if activeCount(gate) != 3 {
		t.Fatalf("active after raise = %d, want 3 (active + two older waiters)", activeCount(gate))
	}
	select {
	case got := <-newcomer:
		t.Fatalf("newcomer bypassed older waiters: %+v", got)
	default:
	}
	waitForQueue(t, gate, 1)

	releaseActive()
	releaseNewcomer := receiveRelease(t, newcomer)
	releaseA()
	releaseB()
	releaseNewcomer()
	if activeCount(gate) != 0 || queueLen(gate) != 0 {
		t.Fatalf("final active=%d queue=%d", activeCount(gate), queueLen(gate))
	}
}

func TestGateLowerConcurrencyClampsGrants(t *testing.T) {
	limits := newGateLimits(3, 1)
	gate := NewGate(limits.snapshot)
	ctx := context.Background()
	releaseA, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	releaseB, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	releaseC, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waiter := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 1)

	limits.set(1, 1)
	releaseA()
	if activeCount(gate) != 2 || queueLen(gate) != 1 {
		t.Fatalf("after first release active=%d queue=%d", activeCount(gate), queueLen(gate))
	}
	releaseB()
	if activeCount(gate) != 1 || queueLen(gate) != 1 {
		t.Fatalf("after second release active=%d queue=%d", activeCount(gate), queueLen(gate))
	}
	select {
	case got := <-waiter:
		t.Fatalf("waiter was granted while lowered concurrency was still saturated: %+v", got)
	default:
	}
	releaseC()
	releaseWaiter := receiveRelease(t, waiter)
	if activeCount(gate) != 1 || queueLen(gate) != 0 {
		t.Fatalf("after drain active=%d queue=%d", activeCount(gate), queueLen(gate))
	}
	releaseWaiter()
	if activeCount(gate) != 0 {
		t.Fatalf("final active=%d", activeCount(gate))
	}
}

func TestGateLowerQueueLimitKeepsExistingWaiters(t *testing.T) {
	limits := newGateLimits(1, 3)
	gate := NewGate(limits.snapshot)
	ctx := context.Background()
	releaseActive, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	firstWaiter := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 1)
	secondWaiter := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 2)

	limits.set(1, 0)
	if _, err := gate.Acquire(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("new admission under lowered zero queue = %v, want ErrBusy", err)
	}
	releaseActive()
	releaseFirst := receiveRelease(t, firstWaiter)
	releaseFirst()
	releaseSecond := receiveRelease(t, secondWaiter)
	releaseSecond()
	if activeCount(gate) != 0 || queueLen(gate) != 0 {
		t.Fatalf("final active=%d queue=%d", activeCount(gate), queueLen(gate))
	}
}

func TestGateCancelWhileWaiting(t *testing.T) {
	gate := NewGate(newGateLimits(1, 1).snapshot)
	releaseActive, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	waiter := acquireAsync(gate, ctx)
	waitForQueue(t, gate, 1)
	cancel()
	select {
	case got := <-waiter:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled acquire error = %v, want context.Canceled", got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter did not return")
	}
	if queueLen(gate) != 0 || activeCount(gate) != 1 {
		t.Fatalf("after cancel queue=%d active=%d", queueLen(gate), activeCount(gate))
	}
	releaseActive()
	releaseNext, ok := gate.TryAcquire()
	if !ok {
		t.Fatal("slot was leaked after canceled waiter")
	}
	releaseNext()
}

func TestGateCancelRacingGrantDoesNotLeak(t *testing.T) {
	for i := 0; i < 200; i++ {
		gate := NewGate(newGateLimits(1, 1).snapshot)
		releaseActive, err := gate.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		waiter := acquireAsync(gate, ctx)
		waitForQueue(t, gate, 1)
		releaseActive()
		cancel()
		select {
		case got := <-waiter:
			if got.err == nil {
				if got.release == nil {
					t.Fatal("nil release with nil error")
				}
				got.release()
			} else if !errors.Is(got.err, context.Canceled) {
				t.Fatalf("unexpected error: %v", got.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("racing waiter did not return")
		}
		if activeCount(gate) != 0 || queueLen(gate) != 0 {
			t.Fatalf("iteration %d final active=%d queue=%d", i, activeCount(gate), queueLen(gate))
		}
	}
}

func TestGateReleaseIdempotentAndTryAcquireNoBypass(t *testing.T) {
	limits := newGateLimits(1, 1)
	gate := NewGate(limits.snapshot)
	release, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := gate.TryAcquire(); ok {
		t.Fatal("TryAcquire succeeded while the only slot was active")
	}
	release()
	release()
	releaseAgain, ok := gate.TryAcquire()
	if !ok {
		t.Fatal("TryAcquire failed after release")
	}
	releaseAgain()
	if activeCount(gate) != 0 {
		t.Fatalf("active = %d after idempotent releases", activeCount(gate))
	}

	releaseActive, err := gate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	waiter := acquireAsync(gate, context.Background())
	waitForQueue(t, gate, 1)
	limits.set(2, 1)
	if _, ok := gate.TryAcquire(); ok {
		t.Fatal("TryAcquire bypassed an older queued waiter")
	}
	releaseWaiter := receiveRelease(t, waiter)
	releaseActive()
	releaseWaiter()
	if activeCount(gate) != 0 || queueLen(gate) != 0 {
		t.Fatalf("final active=%d queue=%d", activeCount(gate), queueLen(gate))
	}
}

func TestGateNormalizesInvalidLimits(t *testing.T) {
	gate := NewGate(newGateLimits(0, -5).snapshot)
	ctx := context.Background()
	release, err := gate.Acquire(ctx)
	if err != nil {
		t.Fatalf("zero concurrency should normalize to one slot: %v", err)
	}
	if _, err := gate.Acquire(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("second acquire with normalized one slot/zero queue = %v, want ErrBusy", err)
	}
	if _, ok := gate.TryAcquire(); ok {
		t.Fatal("TryAcquire succeeded with normalized zero queue and full slot")
	}
	release()
}

func TestGateStressReturnsToZero(t *testing.T) {
	gate := NewGate(newGateLimits(2, 4).snapshot)
	var wg sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				release, err := gate.Acquire(ctx)
				cancel()
				if err != nil {
					if errors.Is(err, ErrBusy) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						continue
					}
					t.Errorf("unexpected Acquire error: %v", err)
					return
				}
				release()
			}
		}()
	}
	wg.Wait()
	if activeCount(gate) != 0 || queueLen(gate) != 0 {
		t.Fatalf("stress final active=%d queue=%d", activeCount(gate), queueLen(gate))
	}
}
