package metrics

import (
	"encoding/json"
	"sync"
	"testing"
)

func TestSnapshotExactJSONKeySet(t *testing.T) {
	var counters Counters
	snapshot := counters.Snapshot()
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"requests", "rateLimited", "httpServerErrors",
		"emailSent", "emailRetried", "emailFailed", "emailSkipped", "emailReclaimed",
		"fanoutBatches", "fanoutCompleted", "fanoutFailed",
		"gcStarted", "gcCompleted", "gcFailed", "gcInterrupted",
	}
	if len(object) != len(want) {
		t.Fatalf("snapshot keys = %v, want %v", object, want)
	}
	for _, key := range want {
		value, ok := object[key]
		if !ok {
			t.Fatalf("snapshot missing %q: %s", key, raw)
		}
		if number, ok := value.(float64); !ok || number != 0 {
			t.Fatalf("snapshot %q = %#v, want 0", key, value)
		}
	}
}

func TestCounterIncrementsAndNilSnapshot(t *testing.T) {
	var counters Counters
	increments := []struct {
		getter func() *countersAccessor
	}{}
	_ = increments
	counters.Requests().Add(1)
	counters.RateLimited().Add(2)
	counters.HTTPServerErrors().Add(3)
	counters.EmailSent().Add(4)
	counters.EmailRetried().Add(5)
	counters.EmailFailed().Add(6)
	counters.EmailSkipped().Add(7)
	counters.EmailReclaimed().Add(8)
	counters.FanoutBatches().Add(9)
	counters.FanoutCompleted().Add(10)
	counters.FanoutFailed().Add(11)
	counters.GcStarted().Add(12)
	counters.GcCompleted().Add(13)
	counters.GcFailed().Add(14)
	counters.GcInterrupted().Add(15)
	snapshot := counters.Snapshot()
	if snapshot.Requests != 1 || snapshot.RateLimited != 2 || snapshot.HTTPServerErrors != 3 ||
		snapshot.EmailSent != 4 || snapshot.EmailRetried != 5 || snapshot.EmailFailed != 6 ||
		snapshot.EmailSkipped != 7 || snapshot.EmailReclaimed != 8 ||
		snapshot.FanoutBatches != 9 || snapshot.FanoutCompleted != 10 || snapshot.FanoutFailed != 11 ||
		snapshot.GcStarted != 12 || snapshot.GcCompleted != 13 || snapshot.GcFailed != 14 ||
		snapshot.GcInterrupted != 15 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	var nilCounters *Counters
	if got := nilCounters.Snapshot(); got != (CounterSnapshot{}) {
		t.Fatalf("nil snapshot = %+v", got)
	}
}

func TestCounterConcurrentIncrements(t *testing.T) {
	var counters Counters
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				counters.Requests().Add(1)
				counters.RateLimited().Add(1)
				counters.HTTPServerErrors().Add(1)
				counters.EmailSent().Add(1)
				counters.EmailRetried().Add(1)
				counters.EmailFailed().Add(1)
				counters.EmailSkipped().Add(1)
				counters.EmailReclaimed().Add(1)
				counters.FanoutBatches().Add(1)
				counters.FanoutCompleted().Add(1)
				counters.FanoutFailed().Add(1)
				counters.GcStarted().Add(1)
				counters.GcCompleted().Add(1)
				counters.GcFailed().Add(1)
				counters.GcInterrupted().Add(1)
				_ = counters.Snapshot()
			}
		}()
	}
	wg.Wait()
	snapshot := counters.Snapshot()
	const want = 5000
	values := map[string]int64{
		"requests": snapshot.Requests, "rateLimited": snapshot.RateLimited,
		"httpServerErrors": snapshot.HTTPServerErrors,
		"emailSent":        snapshot.EmailSent, "emailRetried": snapshot.EmailRetried,
		"emailFailed": snapshot.EmailFailed, "emailSkipped": snapshot.EmailSkipped,
		"emailReclaimed": snapshot.EmailReclaimed,
		"fanoutBatches":  snapshot.FanoutBatches, "fanoutCompleted": snapshot.FanoutCompleted,
		"fanoutFailed": snapshot.FanoutFailed,
		"gcStarted":    snapshot.GcStarted, "gcCompleted": snapshot.GcCompleted,
		"gcFailed": snapshot.GcFailed, "gcInterrupted": snapshot.GcInterrupted,
	}
	for key, value := range values {
		if value != want {
			t.Fatalf("%s = %d, want %d", key, value, want)
		}
	}
}

type countersAccessor struct{}

func (countersAccessor) Add(int64) {}
