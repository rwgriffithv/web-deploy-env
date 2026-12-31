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
