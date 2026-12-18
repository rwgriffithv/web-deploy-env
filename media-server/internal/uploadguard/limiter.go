package uploadguard

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxPacedReadBytes = 32 * 1024
	maxBuckets        = 10000
	bucketIdleTTL     = 10 * time.Minute
	maxWaitSlice      = 500 * time.Millisecond
)

type streamLimiter struct {
	mu    sync.Mutex
	inUse int
}

func (l *streamLimiter) tryAcquire(limit int) (func(), bool) {
	if limit < 1 {
		limit = 1
	}
	l.mu.Lock()
	if l.inUse >= limit {
		l.mu.Unlock()
		return nil, false
	}
	l.inUse++
	l.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if l.inUse > 0 {
				l.inUse--
			}
			l.mu.Unlock()
		})
	}, true
}

type bucketManager struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	now     func() time.Time
}

func newBucketManager(now func() time.Time) *bucketManager {
	if now == nil {
		now = time.Now
	}
	return &bucketManager{buckets: map[string]*tokenBucket{}, now: now}
}

func (m *bucketManager) acquire(profile Profile) (*tokenBucket, func()) {
	now := m.now().UTC()
	key := profile.Name + "\x00" + profile.PrincipalKey
	m.mu.Lock()
	m.sweepLocked(now)
	bucket := m.buckets[key]
	if bucket == nil {
		if len(m.buckets) >= maxBuckets {
			m.evictOldestIdleLocked()
		}
		bucket = &tokenBucket{
			tokens: float64(profile.BurstBytes),
			rate:   float64(profile.RateBytesPerMin) / 60,
			burst:  float64(profile.BurstBytes),
			last:   now,
			now:    m.now,
		}
		if len(m.buckets) < maxBuckets {
			m.buckets[key] = bucket
		}
	}
	bucket.mu.Lock()
	bucket.refs++
	bucket.lastUsed = now
	bucket.configureLocked(
		float64(profile.RateBytesPerMin)/60,
		float64(profile.BurstBytes),
		now,
	)
	bucket.mu.Unlock()
	m.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			m.mu.Lock()
			bucket.mu.Lock()
			if bucket.refs > 0 {
				bucket.refs--
			}
			bucket.lastUsed = m.now().UTC()
			bucket.mu.Unlock()
			m.mu.Unlock()
		})
	}
	return bucket, release
}

func (m *bucketManager) sweepLocked(now time.Time) {
	for key, bucket := range m.buckets {
		bucket.mu.Lock()
		idle := bucket.refs == 0 && now.Sub(bucket.lastUsed) >= bucketIdleTTL
		bucket.mu.Unlock()
		if idle {
			delete(m.buckets, key)
		}
	}
}

func (m *bucketManager) evictOldestIdleLocked() {
	oldestKey := ""
	var oldest time.Time
	found := false
	for key, bucket := range m.buckets {
		bucket.mu.Lock()
		eligible := bucket.refs == 0
		lastUsed := bucket.lastUsed
		bucket.mu.Unlock()
		if !eligible {
			continue
		}
		if !found || lastUsed.Before(oldest) {
			found = true
			oldest = lastUsed
			oldestKey = key
		}
	}
	if found {
		delete(m.buckets, oldestKey)
	}
}

type tokenBucket struct {
	mu       sync.Mutex
	tokens   float64
	rate     float64 // bytes per second
	burst    float64
	last     time.Time
	refs     int
	lastUsed time.Time
	queue    []*bucketWaiter
	now      func() time.Time
}

type bucketWaiter struct {
	ready chan struct{}
}

func (b *tokenBucket) refillLocked(now time.Time) {
	if now.After(b.last) {
		if b.rate > 0 {
			b.tokens += now.Sub(b.last).Seconds() * b.rate
			if b.tokens > b.burst {
				b.tokens = b.burst
			}
		}
		b.last = now
	}
}

func (b *tokenBucket) configureLocked(rateBytesPerSec, burstBytes float64, now time.Time) {
	b.refillLocked(now)
	if burstBytes < 1 {
		burstBytes = 1
	}
	if rateBytesPerSec < 0 {
		rateBytesPerSec = 0
	}
	b.rate = rateBytesPerSec
	b.burst = burstBytes
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
	if b.last.IsZero() {
		b.last = now
	}
}

// take reserves amount tokens, waiting in FIFO order when the bucket is empty.
// Only the front waiter may consume tokens, so concurrent streams of one
// principal cannot starve each other. onWait is called before every intentional
// wait so the HTTP layer can refresh read deadlines.
func (b *tokenBucket) take(
	ctx context.Context,
	amount, rateBytesPerSec, burstBytes float64,
	onWait func(),
) error {
	if amount <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := b.now().UTC()
	b.mu.Lock()
	b.configureLocked(rateBytesPerSec, burstBytes, now)
	if amount > b.burst {
		// Defensive only: production reads are <= 32 KiB while min burst is 1 MiB.
		b.burst = amount
	}
	if len(b.queue) == 0 && b.tokens >= amount {
		b.tokens -= amount
		b.lastUsed = now
		b.mu.Unlock()
		return nil
	}
	waiter := &bucketWaiter{ready: make(chan struct{})}
	b.queue = append(b.queue, waiter)
	b.mu.Unlock()

	for {
		if err := ctx.Err(); err != nil {
			b.removeWaiter(waiter)
			return err
		}
		b.mu.Lock()
		if len(b.queue) == 0 || b.queue[0] != waiter {
			b.mu.Unlock()
			if onWait != nil {
				onWait()
			}
			select {
			case <-ctx.Done():
				b.removeWaiter(waiter)
				return ctx.Err()
			case <-waiter.ready:
			}
			continue
		}
		now = b.now().UTC()
		b.configureLocked(rateBytesPerSec, burstBytes, now)
		if b.tokens >= amount {
			b.tokens -= amount
			b.lastUsed = now
			b.popFrontLocked()
			b.mu.Unlock()
			return nil
		}
		wait := time.Millisecond
		if b.rate > 0 {
			wait = time.Duration((amount - b.tokens) / b.rate * float64(time.Second))
			if wait < time.Millisecond {
				wait = time.Millisecond
			}
			if wait > maxWaitSlice {
				wait = maxWaitSlice
			}
		}
		b.lastUsed = now
		b.mu.Unlock()
		if onWait != nil {
			onWait()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			b.removeWaiter(waiter)
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (b *tokenBucket) popFrontLocked() {
	if len(b.queue) == 0 {
		return
	}
	b.queue = b.queue[1:]
	if len(b.queue) > 0 {
		close(b.queue[0].ready)
	}
}

func (b *tokenBucket) removeWaiter(waiter *bucketWaiter) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for index, queued := range b.queue {
		if queued != waiter {
			continue
		}
		copy(b.queue[index:], b.queue[index+1:])
		b.queue = b.queue[:len(b.queue)-1]
		if index == 0 && len(b.queue) > 0 {
			close(b.queue[0].ready)
		}
		return
	}
}

// PacedReader caps reads, charges bytes actually delivered to its consumer,
// and releases the stream slot at body EOF/error before synchronous ingest runs.
type PacedReader struct {
	ctx           context.Context
	cancel        context.CancelFunc
	source        io.ReadCloser
	guard         *Guard
	principal     string
	bucket        *tokenBucket
	releaseBucket func()
	releaseSlot   func()
	refresh       func()

	bytesRead  atomic.Int64
	finishOnce sync.Once
}

// Pace starts a paced body stream for principal. releaseSlot is called at body
// EOF/error and on Finish, whichever comes first. refresh (optional) is called
// only while intentionally waiting for tokens.
func (g *Guard) Pace(
	ctx context.Context,
	body io.ReadCloser,
	principal string,
	releaseSlot func(),
	refresh func(),
) *PacedReader {
	profile := g.ProfileFor(principal)
	bucket, releaseBucket := g.buckets.acquire(profile)
	pacedCtx, cancel := context.WithCancel(ctx)
	return &PacedReader{
		ctx:           pacedCtx,
		cancel:        cancel,
		source:        body,
		guard:         g,
		principal:     principal,
		bucket:        bucket,
		releaseBucket: releaseBucket,
		releaseSlot:   releaseSlot,
		refresh:       refresh,
	}
}

func (r *PacedReader) Read(p []byte) (int, error) {
	if len(p) > maxPacedReadBytes {
		p = p[:maxPacedReadBytes]
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := r.source.Read(p)
	if n > 0 {
		profile := r.guard.ProfileFor(r.principal)
		if waitErr := r.bucket.take(
			r.ctx,
			float64(n),
			float64(profile.RateBytesPerMin)/60,
			float64(profile.BurstBytes),
			r.refresh,
		); waitErr != nil {
			r.Finish()
			return 0, waitErr
		}
		r.bytesRead.Add(int64(n))
	}
	if err != nil {
		r.Finish()
	}
	return n, err
}

// Close cancels an intentional token wait, releases the stream slot and bucket,
// and closes the source body.
func (r *PacedReader) Close() error {
	r.cancel()
	r.Finish()
	return r.source.Close()
}

// BytesRead is the number of bytes successfully delivered to the consumer.
func (r *PacedReader) BytesRead() int64 {
	return r.bytesRead.Load()
}

// Finish releases the bucket reference and stream slot exactly once.
func (r *PacedReader) Finish() {
	r.finishOnce.Do(func() {
		if r.releaseSlot != nil {
			r.releaseSlot()
		}
		if r.releaseBucket != nil {
			r.releaseBucket()
		}
	})
}
