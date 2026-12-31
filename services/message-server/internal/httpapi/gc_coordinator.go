package httpapi

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

const (
	defaultGcPoll         = time.Minute
	defaultGcMaxBatches   = 25
	gcTerminalWriteBudget = 5 * time.Second
)

type gcActiveRun struct {
	runID string
	done  chan struct{}
}

type gcCoordinator struct {
	s *Server

	mu          sync.Mutex
	gen         int
	ctx         context.Context
	cancel      context.CancelFunc
	loopRunning bool
	loopDone    chan struct{}
	active      *gcActiveRun
}

func newGcCoordinator(s *Server) *gcCoordinator {
	return &gcCoordinator{s: s}
}

func (s *Server) gcPolicy() store.GcPolicy {
	return store.GcPolicy{
		SoftDeleteRetentionDays:        s.settings.Get("soft_delete_retention_days"),
		DeliveryMaxAgeDays:             s.settings.Get("delivery_max_age_days"),
		TombstoneDays:                  s.settings.Get("idempotency_tombstone_days"),
		EmailJobRetentionDays:          s.settings.Get("email_job_retention_days"),
		GroupMembershipRetentionDays:   s.settings.Get("group_membership_retention_days"),
		AudienceRetentionDays:          s.settings.Get("audience_retention_days"),
		FanoutFailedRetentionDays:      s.settings.Get("fanout_failed_retention_days"),
		ModerationHistoryRetentionDays: s.settings.Get("moderation_history_retention_days"),
	}
}

// StartOrGet starts a manual or periodic run when idle or returns the current
// durable run when a run is already active.
func (s *Server) StartOrGet(trigger string) (store.GcRun, error) {
	return s.gc.beginOrGet(context.Background(), trigger, nil)
}

func (c *gcCoordinator) beginOrGet(ctx context.Context, trigger string, beforeBegin func() error) (store.GcRun, error) {
	if trigger != store.GcTriggerManual && trigger != store.GcTriggerPeriodic {
		return store.GcRun{}, store.ErrInvalidRequest
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != nil {
		row, err := c.s.db.GetGcRun(ctx)
		if err != nil {
			return store.GcRun{}, err
		}
		if row == nil {
			return store.GcRun{}, errors.New("active gc run row missing")
		}
		return *row, nil
	}
	if c.ctx == nil {
		c.ctx, c.cancel = context.WithCancel(context.Background())
		c.gen++
	}
	if c.ctx.Err() != nil {
		return store.GcRun{}, c.ctx.Err()
	}
	if _, _, err := c.reconcileStaleLocked(ctx); err != nil {
		return store.GcRun{}, err
	}
	return c.beginRunLocked(ctx, trigger, beforeBegin)
}

// beginRunLocked snapshots policy/run time, commits the durable running row,
// and launches the executor. The caller must hold c.mu.
func (c *gcCoordinator) beginRunLocked(ctx context.Context, trigger string, beforeBegin func() error) (store.GcRun, error) {
	if c.ctx == nil {
		c.ctx, c.cancel = context.WithCancel(context.Background())
		c.gen++
	}
	if c.ctx.Err() != nil {
		return store.GcRun{}, c.ctx.Err()
	}
	if beforeBegin != nil {
		if err := beforeBegin(); err != nil {
			return store.GcRun{}, err
		}
	}
	now := c.s.nowUnix()
	policy := c.s.gcPolicy()
	runID := store.NewID()
	run, err := c.s.db.BeginGcRun(ctx, runID, trigger, now)
	if err != nil {
		return store.GcRun{}, err
	}
	c.s.counters.GcStarted().Add(1)
	active := &gcActiveRun{runID: runID, done: make(chan struct{})}
	c.active = active
	runCtx := c.ctx
	go c.execute(runCtx, active, trigger, policy, now)
	return run, nil
}

// reconcileStaleLocked marks an idle coordinator's durable running row
// interrupted. The caller must hold c.mu.
func (c *gcCoordinator) reconcileStaleLocked(ctx context.Context) (*store.GcRun, bool, error) {
	row, err := c.s.db.GetGcRun(ctx)
	if err != nil {
		return nil, false, err
	}
	if row == nil || row.State != store.GcStateRunning {
		return row, false, nil
	}
	if c.active != nil && c.active.runID == row.RunID {
		return row, false, nil
	}
	reconciled, err := c.s.db.ReconcileGcRun(ctx, c.s.nowUnix())
	if err != nil {
		return nil, false, err
	}
	if reconciled == nil {
		return row, false, nil
	}
	c.s.counters.GcInterrupted().Add(1)
	return reconciled, true, nil
}

func (c *gcCoordinator) execute(runCtx context.Context, active *gcActiveRun, trigger string, policy store.GcPolicy, runNow int64) {
	accumulated := store.GcResult{}
	defer func() {
		c.mu.Lock()
		if c.active == active {
			c.active = nil
		}
		c.mu.Unlock()
		close(active.done)
	}()
	defer func() {
		if rec := recover(); rec != nil {
			c.s.logger.Warn("gc run panicked", "run_id", active.runID, "trigger", trigger)
			c.failRun(active, trigger, accumulated)
		}
	}()
	c.runExecutor(runCtx, active, trigger, policy, runNow, &accumulated)
}

func (c *gcCoordinator) runExecutor(runCtx context.Context, active *gcActiveRun, trigger string, policy store.GcPolicy, runNow int64, accumulated *store.GcResult) {
	maxBatches := c.s.gcMaxBatches
	if maxBatches <= 0 {
		maxBatches = defaultGcMaxBatches
	}
	for {
		if runCtx.Err() != nil {
			c.interruptRun(active, trigger, *accumulated)
			return
		}
		pass, err := c.s.db.RunGC(runCtx, policy, runNow, maxBatches)
		addGcResult(accumulated, pass.Result)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || runCtx.Err() != nil {
				c.interruptRun(active, trigger, *accumulated)
				return
			}
			c.s.logger.Warn("gc run failed",
				"run_id", active.runID, "trigger", trigger, "code", store.GcErrorCodeFailure)
			c.failRun(active, trigger, *accumulated)
			return
		}
		if runCtx.Err() != nil {
			c.interruptRun(active, trigger, *accumulated)
			return
		}
		progressCtx, cancelProgress := context.WithTimeout(context.WithoutCancel(runCtx), gcTerminalWriteBudget)
		progressErr := c.s.db.UpdateGcRunProgress(progressCtx, active.runID, *accumulated, c.s.nowUnix())
		cancelProgress()
		if progressErr != nil {
			if runCtx.Err() != nil || errors.Is(progressErr, context.Canceled) {
				c.interruptRun(active, trigger, *accumulated)
				return
			}
			c.s.logger.Warn("gc run failed",
				"run_id", active.runID, "trigger", trigger, "code", store.GcErrorCodeFailure)
			c.failRun(active, trigger, *accumulated)
			return
		}
		if runCtx.Err() != nil {
			c.interruptRun(active, trigger, *accumulated)
			return
		}
		if !pass.HasMore {
			break
		}
	}
	c.completeRun(active, trigger, *accumulated)
}

func addGcResult(dest *store.GcResult, delta store.GcResult) {
	dest.DeliveriesPurged += delta.DeliveriesPurged
	dest.MessagesPurged += delta.MessagesPurged
	dest.EmailJobsPurged += delta.EmailJobsPurged
	dest.AudiencesPurged += delta.AudiencesPurged
	dest.TombstonesCreated += delta.TombstonesCreated
	dest.TombstonesPurged += delta.TombstonesPurged
	dest.VerificationHashesCleared += delta.VerificationHashesCleared
	dest.ModerationWarningsPurged += delta.ModerationWarningsPurged
	dest.ModerationEventsPurged += delta.ModerationEventsPurged
}

func (c *gcCoordinator) completeRun(active *gcActiveRun, trigger string, result store.GcResult) {
	ctx, cancel := context.WithTimeout(context.Background(), gcTerminalWriteBudget)
	defer cancel()
	if _, err := c.s.db.CompleteGcRun(ctx, active.runID, result, c.s.nowUnix()); err != nil {
		c.logTerminalUpdateFailed(active, trigger, store.GcStateCompleted)
		return
	}
	c.s.counters.GcCompleted().Add(1)
}

func (c *gcCoordinator) failRun(active *gcActiveRun, trigger string, result store.GcResult) {
	ctx, cancel := context.WithTimeout(context.Background(), gcTerminalWriteBudget)
	defer cancel()
	if _, err := c.s.db.FailGcRun(ctx, active.runID, result, c.s.nowUnix()); err != nil {
		c.logTerminalUpdateFailed(active, trigger, store.GcStateFailed)
		return
	}
	c.s.counters.GcFailed().Add(1)
}

func (c *gcCoordinator) interruptRun(active *gcActiveRun, trigger string, result store.GcResult) {
	ctx, cancel := context.WithTimeout(context.Background(), gcTerminalWriteBudget)
	defer cancel()
	if _, err := c.s.db.InterruptGcRun(ctx, active.runID, result, c.s.nowUnix()); err != nil {
		c.logTerminalUpdateFailed(active, trigger, store.GcStateInterrupted)
		return
	}
	c.s.counters.GcInterrupted().Add(1)
}

func (c *gcCoordinator) logTerminalUpdateFailed(active *gcActiveRun, trigger, state string) {
	c.s.logger.Warn("gc terminal update failed",
		"run_id", active.runID,
		"trigger", trigger,
		"state", state,
		"code", "cas_failed",
	)
}

// Status returns the current durable run, reconciling a stale running row when
// the coordinator is idle.
func (c *gcCoordinator) Status(ctx context.Context) (*store.GcRun, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != nil {
		return c.s.db.GetGcRun(ctx)
	}
	row, _, err := c.reconcileStaleLocked(ctx)
	return row, err
}

func (c *gcCoordinator) StartMaintenance(_ context.Context) {
	c.mu.Lock()
	if c.loopRunning {
		c.mu.Unlock()
		return
	}
	if c.ctx == nil {
		c.ctx, c.cancel = context.WithCancel(context.Background())
		c.gen++
	}
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	ctx := c.ctx
	done := make(chan struct{})
	c.loopRunning = true
	c.loopDone = done
	c.mu.Unlock()
	go c.loop(ctx, done)
}

func (c *gcCoordinator) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	poll := c.s.gcPoll
	if poll <= 0 {
		poll = defaultGcPoll
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	c.periodicTick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.periodicTick(ctx)
		}
	}
}

func (c *gcCoordinator) periodicTick(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if c.active != nil {
		return
	}
	intervalHours := c.s.settings.Get("gc_interval_hours")
	if intervalHours <= 0 {
		return
	}
	row, reconciled, err := c.reconcileStaleLocked(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.s.logger.Warn("gc reconcile failed", "code", "db_error")
		}
		return
	}
	if reconciled {
		return
	}
	if row != nil && row.LastCompletedAt != nil {
		intervalSeconds := int64(intervalHours) * 3600
		if c.s.nowUnix()-*row.LastCompletedAt < intervalSeconds {
			return
		}
	}
	if _, err := c.beginRunLocked(ctx, store.GcTriggerPeriodic, nil); err != nil && ctx.Err() == nil {
		c.s.logger.Warn("periodic gc failed", "code", "gc_error")
	}
}

func (c *gcCoordinator) ShutdownMaintenance(ctx context.Context) error {
	c.mu.Lock()
	if c.ctx == nil && c.cancel == nil && c.loopDone == nil && c.active == nil {
		c.mu.Unlock()
		return nil
	}
	gen := c.gen
	cancel := c.cancel
	loopDone := c.loopDone
	var activeDone chan struct{}
	if c.active != nil {
		activeDone = c.active.done
	}
	// Cancel while holding the lock so no new trigger can observe a live
	// coordinator context after shutdown begins.
	if cancel != nil {
		cancel()
	}
	c.mu.Unlock()
	for _, done := range []chan struct{}{loopDone, activeDone} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return nil
	}
	c.ctx = nil
	c.cancel = nil
	c.loopRunning = false
	c.loopDone = nil
	if c.active != nil && (activeDone == nil || c.active.done == activeDone) {
		c.active = nil
	}
	return nil
}
