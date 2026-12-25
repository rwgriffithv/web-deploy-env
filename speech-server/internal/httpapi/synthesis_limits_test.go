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
	now := time.Unix(10_000, 0)
	expires := now.Add(time.Hour)
	t.Run("request budget", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code, _ := gate.charge("jti-a", "user:a", 2, 10, expires, now, 100); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		if code, _ := gate.charge("jti-a", "user:a", 2, 10, expires, now, 100); code != "" {
			t.Fatalf("second charge = %q", code)
		}
		code, reset := gate.charge("jti-a", "user:a", 2, 10, expires, now, 100)
		if code != "tts_request_limit" || !reset.IsZero() {
			t.Fatalf("over-budget charge = %q reset=%v", code, reset)
		}
	})
	t.Run("rate limit is shared per subject", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code, _ := gate.charge("jti-a", "user:a", 100, 2, expires, now, 100); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		if code, _ := gate.charge("jti-b", "user:a", 100, 2, expires, now, 100); code != "" {
			t.Fatalf("second subject charge = %q", code)
		}
		code, reset := gate.charge("jti-c", "user:a", 100, 2, expires, now, 100)
		if code != "rate_limited" || !reset.Equal(now.Add(synthesisRateWindow)) {
			t.Fatalf("subject rate charge = %q reset=%v", code, reset)
		}
		if _, ok := gate.budgets["jti-c"]; ok {
			t.Fatal("rate rejection created a JTI budget")
		}
		if code, _ := gate.charge("jti-c", "user:b", 100, 2, expires, now, 100); code != "" {
			t.Fatalf("other subject charge = %q", code)
		}
	})
	t.Run("rate rejection consumes no budget", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code, _ := gate.charge("jti-a", "user:a", 100, 1, expires, now, 100); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		if code, _ := gate.charge("jti-a", "user:a", 100, 1, expires, now, 100); code != "rate_limited" {
			t.Fatalf("rate charge = %q", code)
		}
		if got := gate.budgets["jti-a"].count; got != 1 {
			t.Fatalf("budget count after rate rejection = %d, want 1", got)
		}
		if code, _ := gate.charge("jti-a", "user:b", 2, 100, expires, now, 100); code != "" {
			t.Fatalf("next subject charge = %q", code)
		}
		if code, _ := gate.charge("jti-a", "user:b", 2, 100, expires, now, 100); code != "tts_request_limit" {
			t.Fatalf("budget after two admitted requests = %q", code)
		}
	})
	t.Run("budget rejection consumes no subject rate", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code, _ := gate.charge("jti-a", "user:a", 1, 2, expires, now, 100); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		if code, _ := gate.charge("jti-a", "user:a", 1, 2, expires, now, 100); code != "tts_request_limit" {
			t.Fatalf("budget rejection = %q", code)
		}
		if got := gate.subjectRates["user:a"].count; got != 1 {
			t.Fatalf("subject count after budget rejection = %d, want 1", got)
		}
		if code, _ := gate.charge("jti-b", "user:a", 100, 2, expires, now, 100); code != "" {
			t.Fatalf("second subject charge = %q", code)
		}
		if code, _ := gate.charge("jti-c", "user:a", 100, 2, expires, now, 100); code != "rate_limited" {
			t.Fatalf("third subject charge = %q", code)
		}
	})
	t.Run("rate window resets", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code, _ := gate.charge("jti-a", "user:a", 100, 1, expires, now, 100); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		later := now.Add(59 * time.Second)
		code, reset := gate.charge("jti-a", "user:a", 100, 1, expires, later, 100)
		if code != "rate_limited" || !reset.Equal(now.Add(synthesisRateWindow)) {
			t.Fatalf("near-window rejection = %q reset=%v", code, reset)
		}
		boundary := now.Add(synthesisRateWindow)
		if code, _ := gate.charge("jti-a", "user:a", 100, 1, expires, boundary, 100); code != "" {
			t.Fatalf("charge after window = %q", code)
		}
		code, reset = gate.charge("jti-a", "user:a", 100, 1, expires, boundary.Add(10*time.Second), 100)
		if code != "rate_limited" || !reset.Equal(boundary.Add(synthesisRateWindow)) {
			t.Fatalf("new window rejection = %q reset=%v", code, reset)
		}
	})
	t.Run("expired budget resets", func(t *testing.T) {
		gate := newSynthesisGate(2)
		shortExpiry := now.Add(time.Minute)
		if code, _ := gate.charge("jti-a", "user:a", 1, 100, shortExpiry, now, 100); code != "" {
			t.Fatalf("first charge = %q", code)
		}
		later := shortExpiry.Add(time.Second)
		if code, _ := gate.charge("jti-a", "user:a", 1, 100, later.Add(time.Hour), later, 100); code != "" {
			t.Fatalf("charge after expiry = %q", code)
		}
	})
}

func TestSynthesisGateBoundsAndEviction(t *testing.T) {
	now := time.Unix(20_000, 0)
	expires := now.Add(time.Hour)
	t.Run("per-map live cap preserves current caller", func(t *testing.T) {
		gate := newSynthesisGate(2)
		for i := 0; i < 5; i++ {
			jti := "jti-" + string(rune('a'+i))
			subject := "user:" + string(rune('a'+i))
			if code, _ := gate.charge(jti, subject, 100, 100, expires, now, 2); code != "" {
				t.Fatalf("charge %d = %q", i, code)
			}
			if len(gate.budgets) > 2 || len(gate.subjectRates) > 2 {
				t.Fatalf("maps exceed cap: budgets=%d subjects=%d", len(gate.budgets), len(gate.subjectRates))
			}
			if _, ok := gate.budgets[jti]; !ok {
				t.Fatalf("current JTI %q evicted", jti)
			}
			if _, ok := gate.subjectRates[subject]; !ok {
				t.Fatalf("current subject %q evicted", subject)
			}
		}
	})
	t.Run("live lowering evicts down to new cap", func(t *testing.T) {
		gate := newSynthesisGate(2)
		for i := 0; i < 3; i++ {
			if code, _ := gate.charge("old-jti-"+string(rune('a'+i)), "user:old-"+string(rune('a'+i)),
				100, 100, expires, now, 10); code != "" {
				t.Fatalf("seed charge %d = %q", i, code)
			}
		}
		if len(gate.budgets) != 3 || len(gate.subjectRates) != 3 {
			t.Fatalf("seed maps = %d/%d", len(gate.budgets), len(gate.subjectRates))
		}
		if code, _ := gate.charge("jti-new", "user:new", 100, 100, expires, now, 2); code != "" {
			t.Fatalf("new charge = %q", code)
		}
		if len(gate.budgets) > 2 || len(gate.subjectRates) > 2 {
			t.Fatalf("lowered cap not enforced: %d/%d", len(gate.budgets), len(gate.subjectRates))
		}
		if _, ok := gate.budgets["jti-new"]; !ok {
			t.Fatal("current JTI evicted after lowering")
		}
		if _, ok := gate.subjectRates["user:new"]; !ok {
			t.Fatal("current subject evicted after lowering")
		}
	})
	t.Run("expired entries are swept", func(t *testing.T) {
		gate := newSynthesisGate(2)
		if code, _ := gate.charge("jti-old", "user:old", 100, 100, now.Add(time.Minute), now, 10); code != "" {
			t.Fatalf("old charge = %q", code)
		}
		later := now.Add(2 * time.Minute)
		if code, _ := gate.charge("jti-new", "user:new", 100, 100, later.Add(time.Hour), later, 10); code != "" {
			t.Fatalf("new charge = %q", code)
		}
		if len(gate.budgets) != 1 || len(gate.subjectRates) != 1 {
			t.Fatalf("expired entries retained: %d/%d", len(gate.budgets), len(gate.subjectRates))
		}
		if _, ok := gate.budgets["jti-old"]; ok {
			t.Fatal("expired JTI budget retained")
		}
		if _, ok := gate.subjectRates["user:old"]; ok {
			t.Fatal("expired subject window retained")
		}
	})
}
