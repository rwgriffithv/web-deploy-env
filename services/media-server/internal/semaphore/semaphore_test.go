package semaphore

import (
	"context"
	"errors"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

func TestBoundsConcurrencyAndDrainsQueue(t *testing.T) {
	sem := New()
	release1, err := sem.Acquire(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan func(), 1)
	go func() {
		release, err := sem.Acquire(context.Background(), 1, 1)
		if err == nil {
			acquired <- release
		}
	}()
	select {
	case <-acquired:
		t.Fatal("second acquire should wait")
	default:
	}
	release1()
	release2 := <-acquired
	release2()
}

func TestRejectsWhenQueueFull(t *testing.T) {
	sem := New()
	release, err := sem.Acquire(context.Background(), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = sem.Acquire(context.Background(), 1, 0)
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.Message != "transform_queue_full" || apiErr.RetryAfter != 1 {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestContextCancellationLeavesQueue(t *testing.T) {
	sem := New()
	release, err := sem.Acquire(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan error, 1)
	go func() {
		_, err := sem.Acquire(ctx, 1, 1)
		waiting <- err
	}()
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected error: %v", err)
	}
	release()
	// The cancelled waiter must not have consumed the slot.
	releaseAgain, err := sem.Acquire(context.Background(), 1, 0)
	if err != nil {
		t.Fatalf("slot lost after cancellation: %v", err)
	}
	releaseAgain()
}
