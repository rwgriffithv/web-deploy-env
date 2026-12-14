package httpapi

import (
	"context"
	"testing"
	"time"
)

func TestSynthesisGateQueueAndBusy(t *testing.T) {
	gate := newSynthesisGate(1)
	if !gate.admit(context.Background()) {
		t.Fatal("first admit failed")
	}
	admitted := make(chan bool, 1)
	go func() { admitted <- gate.admit(context.Background()) }()
	deadline := time.Now().Add(2 * time.Second)
	for len(gate.queue) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(gate.queue) != 1 {
		t.Fatal("second caller did not enter the wait queue")
	}
	if gate.admit(context.Background()) {
		t.Fatal("third caller was admitted past the queue depth")
	}
	gate.release()
	select {
	case ok := <-admitted:
		if !ok {
			t.Fatal("queued caller was not admitted after release")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued caller did not finish")
	}
	gate.release()
}

func TestSynthesisGateZeroQueueRejectsWaiters(t *testing.T) {
	gate := newSynthesisGate(0)
	if !gate.admit(context.Background()) {
		t.Fatal("first admit failed")
	}
	if gate.admit(context.Background()) {
		t.Fatal("a waiter was admitted with queue depth 0")
	}
	gate.release()
}

func TestSynthesisGateCanceledWaiterDoesNotLeak(t *testing.T) {
	gate := newSynthesisGate(1)
	if !gate.admit(context.Background()) {
		t.Fatal("first admit failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan bool, 1)
	go func() { result <- gate.admit(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for len(gate.queue) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case ok := <-result:
		if ok {
			t.Fatal("canceled waiter acquired the slot")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter did not return")
	}
	if len(gate.queue) != 0 {
		t.Fatalf("queue still holds %d waiters", len(gate.queue))
	}
	gate.release()
	if !gate.admit(context.Background()) {
		t.Fatal("slot was not released after the canceled waiter")
	}
	gate.release()
}

func TestSynthesisGateChargeLimits(t *testing.T) {
	now := time.Now()
	expires := now.Add(time.Hour)
	t.Run("request budget", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code := gate.charge("jti-a", "user:a", 2, 10, expires, now); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		if code := gate.charge("jti-a", "user:a", 2, 10, expires, now); code != "" {
			t.Fatalf("second charge = %q", code)
		}
		if code := gate.charge("jti-a", "user:a", 2, 10, expires, now); code != "tts_request_limit" {
			t.Fatalf("over-budget charge = %q", code)
		}
	})
	t.Run("rate limit is shared per subject", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code := gate.charge("jti-a", "user:a", 100, 2, expires, now); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		if code := gate.charge("jti-b", "user:a", 100, 2, expires, now); code != "" {
			t.Fatalf("second subject charge = %q", code)
		}
		// A different JTI for the same subject is still over the subject rate.
		if code := gate.charge("jti-c", "user:a", 100, 2, expires, now); code != "rate_limited" {
			t.Fatalf("subject rate charge = %q", code)
		}
	})
	t.Run("rejection does not consume budget", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code := gate.charge("jti-a", "user:a", 100, 1, expires, now); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		// Over the rate limit; the request budget must not grow.
		if code := gate.charge("jti-a", "user:a", 100, 1, expires, now); code != "rate_limited" {
			t.Fatalf("rate charge = %q", code)
		}
		if code := gate.charge("jti-a", "user:b", 2, 100, expires, now); code != "" {
			t.Fatalf("next window charge = %q", code)
		}
		// jti-a has two charged requests, so the cap is now reached even
		// though the first charge was outside the current subject's window.
		if code := gate.charge("jti-a", "user:b", 2, 100, expires, now); code != "tts_request_limit" {
			t.Fatalf("budget after rate rejection = %q", code)
		}
	})
	t.Run("rate window resets", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code := gate.charge("jti-a", "user:a", 100, 1, expires, now); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		later := now.Add(synthesisRateWindow)
		if code := gate.charge("jti-a", "user:a", 100, 1, expires, later); code != "" {
			t.Fatalf("charge after window = %q", code)
		}
	})
	t.Run("expired budget resets", func(t *testing.T) {
		gate := newSynthesisGate(2)
		shortExpiry := now.Add(time.Minute)
		if code := gate.charge("jti-a", "user:a", 1, 100, shortExpiry, now); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		later := shortExpiry.Add(time.Second)
		if code := gate.charge("jti-a", "user:a", 1, 100, later.Add(time.Hour), later); code != "" {
			t.Fatalf("charge after expiry = %q", code)
		}
	})
}
