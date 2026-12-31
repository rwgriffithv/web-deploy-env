package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

const (
	defaultFanoutInterval    = 2 * time.Second
	fanoutMaxBatchesPerClaim = 10
	fanoutMaxJobsPerTick     = 50
)

// FanoutDeps configures the durable fan-out worker.
type FanoutDeps struct {
	DB           *store.Store
	Settings     Policy
	Logger       *slog.Logger
	Now          func() time.Time
	Interval     time.Duration
	Jitter       func(delay int64) int64
	EmailEnabled bool
	Counters     *metrics.Counters
}

// FanoutWorker drains durable fan-out jobs in bounded batch transactions.
type FanoutWorker struct {
	db           *store.Store
	settings     Policy
	logger       *slog.Logger
	now          func() time.Time
	interval     time.Duration
	jitter       func(int64) int64
	emailEnabled bool
	counters     *metrics.Counters

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func NewFanout(deps FanoutDeps) *FanoutWorker {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	interval := deps.Interval
	if interval <= 0 {
		interval = defaultFanoutInterval
	}
	jitter := deps.Jitter
	if jitter == nil {
		jitter = defaultFanoutJitter
	}
	return &FanoutWorker{
		db:           deps.DB,
		settings:     deps.Settings,
		logger:       logger,
		now:          now,
		interval:     interval,
		jitter:       jitter,
		emailEnabled: deps.EmailEnabled,
		counters:     deps.Counters,
	}
}

func defaultFanoutJitter(delay int64) int64 {
	if delay <= 1 {
		return 0
	}
	return rand.Int64N(delay/2 + 1)
}

func (w *FanoutWorker) Start(ctx context.Context) {
	w.mu.Lock()
	if w.cancel != nil {
		w.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	w.cancel = cancel
	w.done = done
	w.mu.Unlock()
	go func() {
		defer close(done)
		w.tick(loopCtx)
		ticker := time.NewTicker(w.interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				w.tick(loopCtx)
			}
		}
	}()
}

func (w *FanoutWorker) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	cancel := w.cancel
	done := w.done
	w.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		w.mu.Lock()
		if w.done == done {
			w.cancel = nil
			w.done = nil
		}
		w.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *FanoutWorker) maxAttempts() int {
	value := w.settings.Get("fanout_max_attempts")
	if value < 1 {
		value = 1
	}
	return value
}

func (w *FanoutWorker) batchSize() int {
	value := w.settings.Get("fanout_batch_size")
	if value < 1 {
		value = 1
	}
	return value
}

func (w *FanoutWorker) reclaim(ctx context.Context) {
	now := w.now().Unix()
	if n, err := w.db.ReclaimExpiredFanoutJobs(ctx, now, w.maxAttempts()); err != nil {
		w.logger.Warn("fanout lease reclaim failed", "code", "db_error")
	} else if n > 0 {
		w.logger.Info("fanout leases reclaimed", "count", n)
	}
}

// RunOnce reclaims expired leases and drains up to fanoutMaxJobsPerTick jobs.
func (w *FanoutWorker) RunOnce(ctx context.Context) error {
	w.reclaim(ctx)
	for i := 0; i < fanoutMaxJobsPerTick; i++ {
		processed, err := w.ProcessNext(ctx)
		if err != nil {
			return err
		}
		if !processed {
			return nil
		}
	}
	return nil
}

func (w *FanoutWorker) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	w.reclaim(ctx)
	for i := 0; i < fanoutMaxJobsPerTick; i++ {
		if ctx.Err() != nil {
			return
		}
		processed, err := w.ProcessNext(ctx)
		if err != nil {
			w.logger.Warn("fanout worker tick failed", "code", "db_error")
			return
		}
		if !processed {
			return
		}
	}
}

// ProcessNext claims one due fan-out job and processes a bounded number of
// batches. It returns false when no job is due.
func (w *FanoutWorker) ProcessNext(ctx context.Context) (bool, error) {
	now := w.now().Unix()
	job, err := w.db.ClaimNextFanoutJob(ctx, now, w.maxAttempts())
	if err != nil {
		return false, err
	}
	if job == nil {
		return false, nil
	}
	if w.counters != nil {
		w.counters.FanoutBatches().Add(1)
	}
	if job.ClaimToken == nil {
		return true, nil
	}
	token := *job.ClaimToken
	attempts := job.Attempts
	batches := 0
	for batches < fanoutMaxBatchesPerClaim {
		if ctx.Err() != nil {
			w.release(ctx, job.MessageID, token)
			return true, nil
		}
		now = w.now().Unix()
		res, err := w.db.ProcessFanoutBatch(ctx, job.MessageID, token, now,
			w.batchSize(), w.emailEnabled)
		if err != nil {
			if errors.Is(err, store.ErrClaimLost) {
				w.logger.Info("stale fanout result discarded", "message_id", job.MessageID, "attempt", attempts)
				return true, nil
			}
			if ctx.Err() != nil {
				w.release(ctx, job.MessageID, token)
				return true, nil
			}
			state, retryErr := w.retryOrFail(job.MessageID, token, attempts, now)
			if errors.Is(retryErr, store.ErrClaimLost) {
				w.logger.Info("stale fanout result discarded", "message_id", job.MessageID, "attempt", attempts)
				return true, nil
			}
			if retryErr != nil {
				return true, retryErr
			}
			w.recordFanoutTerminalState(state)
			w.logger.Warn("fanout batch failed",
				"message_id", job.MessageID,
				"group_id", job.GroupID,
				"attempt", attempts,
				"state", state,
				"code", "db_error",
			)
			return true, nil
		}
		batches++
		if res.Selected < w.batchSize() {
			terminalState, done, finishErr := w.db.FinishFanoutIfExhausted(ctx, job.MessageID, token, now)
			if finishErr != nil {
				if errors.Is(finishErr, store.ErrClaimLost) {
					w.logger.Info("stale fanout result discarded", "message_id", job.MessageID, "attempt", attempts)
					return true, nil
				}
				if ctx.Err() != nil {
					w.release(ctx, job.MessageID, token)
					return true, nil
				}
				state, retryErr := w.retryOrFail(job.MessageID, token, attempts, now)
				if errors.Is(retryErr, store.ErrClaimLost) {
					return true, nil
				}
				if retryErr != nil {
					return true, retryErr
				}
				w.recordFanoutTerminalState(state)
				w.logger.Warn("fanout completion failed",
					"message_id", job.MessageID,
					"group_id", job.GroupID,
					"attempt", attempts,
					"state", state,
					"code", "db_error",
				)
				return true, nil
			}
			if done {
				w.recordFanoutTerminalState(terminalState)
				w.logger.Info("fanout job finished",
					"message_id", job.MessageID,
					"group_id", job.GroupID,
					"attempt", attempts,
					"delivered", res.Delivered,
					"target", res.Target,
				)
				return true, nil
			}
		}
	}
	// Bounded batches per claim: return to pending without consuming a retry
	// attempt so normal continuation never exhausts fanout_max_attempts.
	now = w.now().Unix()
	nextAt := now + int64(w.interval/time.Second)
	if nextAt <= now {
		nextAt = now + 1
	}
	releaseCtx := context.WithoutCancel(ctx)
	if err := w.db.ReleaseFanoutJob(releaseCtx, job.MessageID, token, nextAt, now); err != nil &&
		!errors.Is(err, store.ErrClaimLost) {
		return true, err
	}
	return true, nil
}

func (w *FanoutWorker) recordFanoutTerminalState(state string) {
	if w.counters == nil {
		return
	}
	switch state {
	case store.FanoutStateComplete:
		w.counters.FanoutCompleted().Add(1)
	case store.FanoutStateFailed:
		w.counters.FanoutFailed().Add(1)
	}
}

func (w *FanoutWorker) release(ctx context.Context, messageID, token string) {
	releaseCtx := context.WithoutCancel(ctx)
	now := w.now().Unix()
	nextAt := now + int64(w.interval/time.Second)
	if nextAt <= now {
		nextAt = now + 1
	}
	if err := w.db.ReleaseFanoutJob(releaseCtx, messageID, token, nextAt, now); err != nil &&
		!errors.Is(err, store.ErrClaimLost) {
		w.logger.Warn("fanout release failed", "message_id", messageID, "code", "db_error")
	}
}

func (w *FanoutWorker) retryOrFail(messageID, token string, attempts int, now int64) (string, error) {
	maxAttempts := w.maxAttempts()
	nextAttempt := int64(0)
	if attempts < maxAttempts {
		nextAttempt = now + w.backoffSeconds(attempts)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return w.db.RetryOrFailFanoutJob(ctx, messageID, token, "db_error", attempts, maxAttempts, nextAttempt, now)
}

func (w *FanoutWorker) backoffSeconds(attempts int) int64 {
	base := int64(w.settings.Get("fanout_retry_base_seconds"))
	if base < 1 {
		base = 1
	}
	maxBackoff := int64(w.settings.Get("fanout_retry_max_seconds"))
	if maxBackoff < base {
		maxBackoff = base
	}
	delay := base
	for i := 1; i < attempts; i++ {
		if delay >= maxBackoff/2 {
			delay = maxBackoff
			break
		}
		delay *= 2
	}
	if delay > maxBackoff {
		delay = maxBackoff
	}
	extra := w.jitter(delay)
	if extra < 0 {
		extra = 0
	}
	if extra > delay/2 {
		extra = delay / 2
	}
	if delay+extra > maxBackoff {
		return maxBackoff
	}
	return delay + extra
}
