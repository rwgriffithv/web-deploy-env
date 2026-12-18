package uploadguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

func bucketKey(name, principal string) string {
	return name + "\x00" + principal
}

func waitForQueue(t *testing.T, bucket *tokenBucket, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bucket.mu.Lock()
		length := len(bucket.queue)
		bucket.mu.Unlock()
		if length == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("bucket queue never reached %d waiters", want)
}

func TestTokenBucketServesWaitersFIFO(t *testing.T) {
	clock := newFakeClock()
	bucket := &tokenBucket{
		rate: 1000, burst: 1000, last: clock.Now(), now: clock.Now,
	}
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- bucket.take(context.Background(), 1000, 1000, 1000, nil)
	}()
	waitForQueue(t, bucket, 1)

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- bucket.take(context.Background(), 1000, 1000, 1000, nil)
	}()
	waitForQueue(t, bucket, 2)

	clock.Advance(time.Second)
	if err := <-firstDone; err != nil {
		t.Fatalf("first waiter = %v", err)
	}
	select {
	case err := <-secondDone:
		t.Fatalf("second waiter overtook FIFO order: %v", err)
	default:
	}

	clock.Advance(time.Second)
	if err := <-secondDone; err != nil {
		t.Fatalf("second waiter = %v", err)
	}
}

func TestTokenBucketCancellationRemovesWaiter(t *testing.T) {
	clock := newFakeClock()
	bucket := &tokenBucket{rate: 1, burst: 1, last: clock.Now(), now: clock.Now}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- bucket.take(ctx, 1, 1, 1, nil)
	}()
	waitForQueue(t, bucket, 1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wait error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	bucket.mu.Lock()
	queue := len(bucket.queue)
	bucket.mu.Unlock()
	if queue != 0 {
		t.Fatalf("queue length = %d after cancellation", queue)
	}
}

func TestTokenBucketWaitCallbackRefreshesDeadline(t *testing.T) {
	clock := newFakeClock()
	bucket := &tokenBucket{rate: 100000, burst: 100, last: clock.Now(), now: clock.Now}
	var calls atomic.Int64
	err := bucket.take(context.Background(), 100, 100000, 100, func() {
		calls.Add(1)
		clock.Advance(time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() == 0 {
		t.Fatal("deadline refresh callback was never invoked")
	}
}

func TestTokenBucketZeroAmountNeedsNoTokens(t *testing.T) {
	bucket := &tokenBucket{rate: 1, burst: 1}
	if err := bucket.take(context.Background(), 0, 1, 1, nil); err != nil {
		t.Fatal(err)
	}
}

func TestBucketManagerSeparatesProfilesAndPrincipals(t *testing.T) {
	clock := newFakeClock()
	manager := newBucketManager(clock.Now)
	capability := Profile{
		Name: "capability", PrincipalKey: "user:a",
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}
	service := Profile{
		Name: "service", PrincipalKey: ServicePrincipal,
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}
	other := Profile{
		Name: "capability", PrincipalKey: "user:b",
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}

	first, releaseFirst := manager.acquire(capability)
	second, releaseSecond := manager.acquire(capability)
	if first != second {
		t.Fatal("same profile/principal must share one bucket")
	}
	serviceBucket, releaseService := manager.acquire(service)
	if serviceBucket == first {
		t.Fatal("service and capability buckets must not be shared")
	}
	otherBucket, releaseOther := manager.acquire(other)
	if otherBucket == first {
		t.Fatal("capability subjects must not share buckets")
	}
	releaseFirst()
	releaseSecond()
	releaseService()
	releaseOther()
}

func TestBucketManagerEvictsIdleBucketsButNotActiveOnes(t *testing.T) {
	clock := newFakeClock()
	manager := newBucketManager(clock.Now)
	profile := Profile{
		Name: "capability", PrincipalKey: "user:idle",
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}
	other := Profile{
		Name: "capability", PrincipalKey: "user:other",
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}
	_, release := manager.acquire(profile)
	release()
	key := bucketKey(profile.Name, profile.PrincipalKey)

	clock.Advance(bucketIdleTTL - time.Second)
	_, releaseOther := manager.acquire(other)
	releaseOther()
	manager.mu.Lock()
	_, present := manager.buckets[key]
	manager.mu.Unlock()
	if !present {
		t.Fatal("bucket evicted before idle TTL")
	}

	clock.Advance(2 * time.Second)
	third := Profile{
		Name: "capability", PrincipalKey: "user:third",
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}
	_, releaseThird := manager.acquire(third)
	releaseThird()
	manager.mu.Lock()
	_, present = manager.buckets[key]
	manager.mu.Unlock()
	if present {
		t.Fatal("idle bucket was not evicted")
	}

	heldManager := newBucketManager(clock.Now)
	heldProfile := Profile{
		Name: "capability", PrincipalKey: "user:held",
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}
	_, releaseHeld := heldManager.acquire(heldProfile)
	clock.Advance(bucketIdleTTL + time.Minute)
	_, releaseOther = heldManager.acquire(other)
	releaseOther()
	heldKey := bucketKey(heldProfile.Name, heldProfile.PrincipalKey)
	heldManager.mu.Lock()
	_, present = heldManager.buckets[heldKey]
	heldManager.mu.Unlock()
	if !present {
		t.Fatal("bucket with active references was evicted")
	}
	releaseHeld()
}

func TestBucketManagerBoundsBucketCount(t *testing.T) {
	clock := newFakeClock()
	manager := newBucketManager(clock.Now)
	for index := 0; index < maxBuckets; index++ {
		manager.buckets[fmt.Sprintf("key-%d", index)] = &tokenBucket{
			lastUsed: clock.Now().Add(time.Duration(index) * time.Millisecond),
		}
	}
	profile := Profile{
		Name: "capability", PrincipalKey: "user:new",
		RateBytesPerMin: 60000, BurstBytes: 1000,
	}
	_, release := manager.acquire(profile)
	release()
	manager.mu.Lock()
	length := len(manager.buckets)
	_, inserted := manager.buckets[bucketKey(profile.Name, profile.PrincipalKey)]
	_, oldest := manager.buckets["key-0"]
	manager.mu.Unlock()
	if length != maxBuckets || !inserted {
		t.Fatalf("length = %d, inserted = %v", length, inserted)
	}
	if oldest {
		t.Fatal("oldest idle bucket was not evicted")
	}

	heldManager := newBucketManager(clock.Now)
	for index := 0; index < maxBuckets; index++ {
		heldManager.buckets[fmt.Sprintf("held-%d", index)] = &tokenBucket{
			refs: 1, lastUsed: clock.Now(),
		}
	}
	_, release = heldManager.acquire(profile)
	release()
	heldManager.mu.Lock()
	length = len(heldManager.buckets)
	_, inserted = heldManager.buckets[bucketKey(profile.Name, profile.PrincipalKey)]
	heldManager.mu.Unlock()
	if length != maxBuckets || inserted {
		t.Fatalf("active buckets were evicted: length = %d, inserted = %v", length, inserted)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("source failed")
}

func (failingReader) Close() error { return nil }

func TestPacedReaderCapsReadsAndReleasesSlotAtEOF(t *testing.T) {
	guard := newGuard(t, nil)
	payload := bytes.Repeat([]byte("x"), 40*1024)
	var releases atomic.Int64
	reader := guard.Pace(
		context.Background(),
		io.NopCloser(bytes.NewReader(payload)),
		"user:alice",
		func() { releases.Add(1) },
		nil,
	)
	buffer := make([]byte, 64*1024)
	total := 0
	for {
		read, err := reader.Read(buffer)
		if read > maxPacedReadBytes {
			t.Fatalf("read = %d, cap = %d", read, maxPacedReadBytes)
		}
		total += read
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if total != len(payload) {
		t.Fatalf("total = %d", total)
	}
	if reader.BytesRead() != int64(len(payload)) {
		t.Fatalf("bytes read = %d", reader.BytesRead())
	}
	if releases.Load() != 1 {
		t.Fatalf("slot releases = %d", releases.Load())
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if releases.Load() != 1 {
		t.Fatalf("slot releases after close = %d", releases.Load())
	}
}

func TestPacedReaderReleasesSlotOnSourceError(t *testing.T) {
	guard := newGuard(t, nil)
	var releases atomic.Int64
	reader := guard.Pace(
		context.Background(),
		failingReader{},
		"user:alice",
		func() { releases.Add(1) },
		nil,
	)
	if _, err := reader.Read(make([]byte, 1024)); err == nil {
		t.Fatal("source error was swallowed")
	}
	if releases.Load() != 1 {
		t.Fatalf("slot releases = %d", releases.Load())
	}
	if reader.BytesRead() != 0 {
		t.Fatalf("bytes read = %d", reader.BytesRead())
	}
}

func TestPacedReaderCloseCancelsTokenWaitAndReleasesSlot(t *testing.T) {
	guard := newGuard(t, map[string]string{
		"upload_rate_mb_per_min": "1",
		"upload_rate_burst_mb":   "1",
	})
	payload := bytes.Repeat([]byte("x"), 2*1024*1024)
	var releases atomic.Int64
	reader := guard.Pace(
		context.Background(),
		io.NopCloser(bytes.NewReader(payload)),
		"user:alice",
		func() { releases.Add(1) },
		nil,
	)
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = reader.Close()
	}()
	buffer := make([]byte, maxPacedReadBytes)
	for {
		_, err := reader.Read(buffer)
		if err == nil {
			continue
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blocked read error = %v", err)
		}
		break
	}
	if releases.Load() != 1 {
		t.Fatalf("slot releases = %d", releases.Load())
	}
}
