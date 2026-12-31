// Package maintenance owns the reference-aware garbage collection of
// unreferenced media, durable file deletion retries, and filesystem repair.
// Every destructive pass is leader-gated by the shared maintenance advisory
// lock, fenced by a maintenance_status run token, and rechecks backup holds.
package maintenance

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

const (
	gcTimeout        = 10 * time.Minute
	workerInterval   = 45 * time.Second
	startupDelay     = time.Minute
	purgeBatch       = 500
	maintenanceLease = 60 * time.Second
	maintenanceTick  = 15 * time.Second
	scratchGrace     = 10*time.Minute + 30*time.Second
	maxSkew          = 5 * time.Second
)

type GcResult struct {
	PurgedAssets       int   `json:"purgedAssets"`
	PurgedBlobs        int   `json:"purgedBlobs"`
	RemovedFiles       int   `json:"removedFiles"`
	FailedFiles        int   `json:"failedFiles"`
	RemovedOrphanFiles int   `json:"removedOrphanFiles"`
	RemovedSessions    int64 `json:"removedSessions"`
	RemovedUploads     int   `json:"removedUploads"`
	RemovedTmp         int   `json:"removedTmp"`
	MissingFiles       int   `json:"missingFiles"`
}

type Status struct {
	LastRunAt     *time.Time `json:"lastRunAt"`
	LastSuccessAt *time.Time `json:"lastSuccessAt"`
	LastError     string     `json:"lastError,omitempty"`
	Runs          int64      `json:"runs"`
	Failures      int64      `json:"failures"`
	MissingFiles  int        `json:"missingFiles"`
}

type Deps struct {
	DB                      *store.Store
	Storage                 *storage.FileStorage
	Settings                *settings.Store
	Flight                  *singleflight.Flight
	SweepUploads            func(context.Context) (int, error)
	UploadTerminalRetention time.Duration
	Logger                  *slog.Logger
	// RemoveFile overrides Storage.RemoveFileAndSync when set (test fault injection).
	RemoveFile func(path string) error
}

func (d Deps) removeAndSync(path string) error {
	if d.RemoveFile != nil {
		return d.RemoveFile(path)
	}
	return d.Storage.RemoveFileAndSync(path)
}

func hours(value int) time.Duration { return time.Duration(value) * time.Hour }
func days(value int) time.Duration  { return time.Duration(value) * 24 * time.Hour }

type leaderRun struct {
	ctx      context.Context
	cancel   context.CancelFunc
	lock     *store.HeldLock
	token    string
	deps     *Deps
	stopHB   chan struct{}
	hbDone   chan struct{}
	finished atomic.Bool
}

func randomToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := cryptorand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func alreadyRunning() error {
	return apierr.New(409, "already_running")
}

// acquireLeaderRun takes the single maintenance leader advisory lock, creates
// a fenced maintenance_status run, and starts its heartbeat. When the lock is
// held by a live leader it fails closed; a stale status row whose lease has
// expired has its recorded backend verified and evicted before one retry.
func acquireLeaderRun(ctx context.Context, deps Deps, incrementRuns bool) (*leaderRun, error) {
	if deps.DB == nil || deps.DB.Locks() == nil {
		return nil, errors.New("maintenance leader lock is unavailable")
	}
	lock, err := deps.DB.Locks().TryAcquire(ctx, store.LockClassMaintenance, store.GCLeaderLockKey)
	if err != nil {
		if errors.Is(err, store.ErrLockBusy) {
			evicted := tryEvictStaleLeader(ctx, deps)
			if evicted {
				lock, err = deps.DB.Locks().TryAcquire(ctx, store.LockClassMaintenance, store.GCLeaderLockKey)
			}
		}
		if err != nil {
			if errors.Is(err, store.ErrLockBusy) || errors.Is(err, store.ErrLockExhausted) ||
				errors.Is(err, store.ErrLockTimeout) {
				return nil, alreadyRunning()
			}
			return nil, err
		}
	}
	holder, err := store.HolderFromLock(ctx, lock)
	if err != nil {
		_ = lock.Release()
		return nil, err
	}
	token, err := randomToken()
	if err != nil {
		_ = lock.Release()
		return nil, err
	}
	runID, err := randomToken()
	if err != nil {
		_ = lock.Release()
		return nil, err
	}
	if err := deps.DB.BeginMaintenanceRun(ctx, runID, token, holder, maintenanceLease, incrementRuns); err != nil {
		_ = lock.Release()
		if errors.Is(err, store.ErrMaintenanceAlreadyRunning) {
			return nil, alreadyRunning()
		}
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	run := &leaderRun{
		ctx: runCtx, cancel: cancel, lock: lock, token: token,
		deps: &deps, stopHB: make(chan struct{}), hbDone: make(chan struct{}),
	}
	go func() {
		defer close(run.hbDone)
		ticker := time.NewTicker(maintenanceTick)
		defer ticker.Stop()
		for {
			select {
			case <-run.stopHB:
				return
			case <-runCtx.Done():
				return
			case <-ticker.C:
				hbCtx, hbCancel := context.WithTimeout(runCtx, 5*time.Second)
				ok, hbErr := deps.DB.HeartbeatMaintenanceRun(hbCtx, token, maintenanceLease)
				hbCancel()
				if hbErr != nil || !ok {
					lock.Poison()
					cancel()
					return
				}
			}
		}
	}()
	return run, nil
}

func tryEvictStaleLeader(ctx context.Context, deps Deps) bool {
	status, err := deps.DB.GetMaintenanceStatus(ctx)
	if err != nil || status == nil || status.Owner == "" {
		return false
	}
	now, err := deps.DB.Now(ctx)
	if err != nil {
		return false
	}
	if status.LeaseExpiresAt == nil || status.LeaseExpiresAt.After(now) {
		return false
	}
	if status.HolderBackendPID == nil || status.HolderBackendStart == nil || status.HolderInstanceID == "" {
		_, _ = deps.DB.ReconcileStaleMaintenanceRun(ctx)
		return true
	}
	evicted, evictErr := deps.DB.VerifyAndEvictBackend(
		ctx, status.HolderInstanceID, *status.HolderBackendPID,
		*status.HolderBackendStart, store.GCLeaderLockKey,
	)
	if evictErr != nil || !evicted {
		// Fail closed: the recorded backend could not be proven dead/evicted.
		return false
	}
	_, _ = deps.DB.ReconcileStaleMaintenanceRun(ctx)
	return true
}

func (r *leaderRun) finish(success bool, err error, missing *int) {
	if r == nil || !r.finished.CompareAndSwap(false, true) {
		return
	}
	close(r.stopHB)
	r.cancel()
	<-r.hbDone
	fresh, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	message := ""
	if err != nil {
		message = err.Error()
		if len(message) > 1024 {
			message = message[:1024]
		}
	}
	_, _ = r.deps.DB.FinishMaintenanceRun(fresh, r.token, success, message, missing)
	_ = r.lock.Release()
}

// RunGC runs every maintenance task independently under one fenced leader run.
func RunGC(ctx context.Context, deps Deps) (GcResult, error) {
	ctx, cancel := context.WithTimeout(ctx, gcTimeout)
	defer cancel()
	run, err := acquireLeaderRun(ctx, deps, true)
	if err != nil {
		return GcResult{}, err
	}
	result, runErr := runGCWithLeader(run.ctx, deps, run.token)
	missing := result.MissingFiles
	run.finish(runErr == nil, runErr, &missing)
	return result, runErr
}

func checkPublishSkew(ctx context.Context, deps Deps) error {
	now, err := deps.DB.Now(ctx)
	if err != nil {
		return err
	}
	probe, err := deps.Storage.VerifyPublishFilesystem()
	if err != nil {
		return err
	}
	skew := now.Sub(probe.ModTime)
	if skew < 0 {
		skew = -skew
	}
	if skew > maxSkew {
		return errors.New("filesystem/database clock skew exceeds 5s")
	}
	return nil
}

func runGCWithLeader(ctx context.Context, deps Deps, runToken string) (GcResult, error) {
	result := GcResult{}
	errs := []error{}
	if err := checkPublishSkew(ctx, deps); err != nil {
		return result, err
	}

	assets, blobs, batchErr := purgeUnreferencedAssets(ctx, deps, runToken)
	result.PurgedAssets += assets
	result.PurgedBlobs += blobs
	if batchErr != nil {
		errs = append(errs, batchErr)
	}
	blobs, batchErr = reclaimOrphanBlobs(ctx, deps, runToken)
	result.PurgedBlobs += blobs
	if batchErr != nil {
		errs = append(errs, batchErr)
	}
	removed, failed, drainErr := DrainFileDeletions(ctx, deps, runToken)
	result.RemovedFiles += removed
	result.FailedFiles += failed
	if drainErr != nil {
		errs = append(errs, drainErr)
	}
	removed, failed, reconcileErr := ReconcileFiles(ctx, deps, runToken)
	result.RemovedOrphanFiles += removed
	result.FailedFiles += failed
	if reconcileErr != nil {
		errs = append(errs, reconcileErr)
	}
	if deps.SweepUploads != nil {
		uploadCount, sweepErr := deps.SweepUploads(ctx)
		if sweepErr != nil {
			errs = append(errs, sweepErr)
		}
		result.RemovedUploads += uploadCount
	}
	retention := deps.UploadTerminalRetention
	if retention <= 0 {
		retention = 24 * time.Hour
	}
	sessionCount, sessionErr := deps.DB.CleanupTerminalUploadSessions(ctx, retention)
	if sessionErr != nil {
		errs = append(errs, sessionErr)
	} else {
		result.RemovedSessions += sessionCount
	}
	tmpCount, tmpFailed, tmpErr := SweepTemp(ctx, deps, runToken)
	result.RemovedTmp += tmpCount
	result.FailedFiles += tmpFailed
	if tmpErr != nil {
		errs = append(errs, tmpErr)
	}
	_, _ = deps.DB.CleanupExpiredPendingPublications(ctx, 60*time.Second, 500)
	_, _ = deps.DB.CleanupExpiredBackupHolds(ctx, 500)
	_, _ = deps.DB.CleanupIdleUploadByteRates(ctx, 24*time.Hour)
	_, _ = deps.DB.DeleteExpiredRateLimits(ctx, 60*time.Second, 500)
	missingFiles, missingErr := DiagnoseMissingFiles(ctx, deps)
	result.MissingFiles += missingFiles
	if missingErr != nil {
		errs = append(errs, missingErr)
	}
	missingDerivatives, missingDerivErr := DiagnoseMissingDerivatives(ctx, deps)
	result.MissingFiles += missingDerivatives
	if missingDerivErr != nil {
		errs = append(errs, missingDerivErr)
	}
	return result, errors.Join(errs...)
}

func purgeUnreferencedAssets(ctx context.Context, deps Deps, runToken string) (int, int, error) {
	orphanGrace := hours(deps.Settings.Get("orphan_grace_hours"))
	retention := days(deps.Settings.Get("unreferenced_retention_days"))
	totalAssets, totalBlobs := 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return totalAssets, totalBlobs, err
		}
		assets, blobs, err := deps.DB.PurgeUnreferencedAssetsBatch(
			ctx, orphanGrace, retention, runToken, purgeBatch,
		)
		if err != nil {
			return totalAssets, totalBlobs, err
		}
		totalAssets += assets
		totalBlobs += blobs
		if assets < purgeBatch {
			return totalAssets, totalBlobs, nil
		}
	}
}

func reclaimOrphanBlobs(ctx context.Context, deps Deps, runToken string) (int, error) {
	grace := hours(deps.Settings.Get("orphan_grace_hours"))
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		purged, err := deps.DB.ReclaimOrphanBlobsBatch(ctx, grace, runToken, purgeBatch)
		if err != nil {
			return total, err
		}
		total += purged
		if purged < purgeBatch {
			return total, nil
		}
	}
}

// Runner owns the leader-gated deletion worker and periodic GC loop.
type Runner struct {
	deps   Deps
	logger *slog.Logger
	wake   chan struct{}
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func Start(ctx context.Context, deps Deps, logger *slog.Logger) *Runner {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ctx, cancel := context.WithCancel(ctx)
	runner := &Runner{
		deps:   deps,
		logger: logger,
		wake:   make(chan struct{}, 1),
		cancel: cancel,
	}
	runner.wg.Add(2)
	go runner.workerLoop(ctx)
	go runner.gcLoop(ctx)
	return runner
}

func (r *Runner) Stop() {
	r.cancel()
	r.wg.Wait()
}

func (r *Runner) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Status reads the shared maintenance_status row (DB-time state, not pod-local).
func (r *Runner) Status(ctx context.Context) Status {
	status := Status{}
	row, err := r.deps.DB.GetMaintenanceStatus(ctx)
	if err != nil || row == nil {
		return status
	}
	status.LastRunAt = row.LastRunAt
	status.LastSuccessAt = row.LastSuccessAt
	status.LastError = row.LastError
	status.Runs = row.Runs
	status.Failures = row.Failures
	status.MissingFiles = int(row.MissingFiles)
	return status
}

// Run executes one GC pass through the shared singleflight. Leader contention
// returns 409 already_running.
func (r *Runner) Run(ctx context.Context) (GcResult, error) {
	return singleflight.Run(r.deps.Flight, func() (GcResult, error) {
		return RunGC(ctx, r.deps)
	})
}

func (r *Runner) workerLoop(ctx context.Context) {
	defer r.wg.Done()
	r.drain(ctx)
	ticker := time.NewTicker(workerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.drain(ctx)
		case <-r.wake:
			r.drain(ctx)
		}
	}
}

func (r *Runner) drain(ctx context.Context) {
	run, err := acquireLeaderRun(ctx, r.deps, false)
	if err != nil {
		return
	}
	if err := checkPublishSkew(run.ctx, r.deps); err != nil {
		r.logger.Warn("deletion drain skipped", "err", err)
		run.finish(false, err, nil)
		return
	}
	if r.deps.SweepUploads != nil {
		removed, err := r.deps.SweepUploads(run.ctx)
		if removed > 0 {
			r.logger.Info("upload session sweep", "removedUploads", removed)
		}
		if err != nil {
			r.logger.Warn("upload session sweep failed", "err", err, "removedUploads", removed)
		}
	}
	removed, failed, err := DrainFileDeletions(run.ctx, r.deps, run.token)
	if removed > 0 {
		r.logger.Info("file deletion drain", "removed", removed, "failed", failed)
	}
	if err != nil {
		r.logger.Warn("file deletion drain failed", "err", err, "failed", failed)
	}
	run.finish(err == nil, err, nil)
}

func (r *Runner) gcLoop(ctx context.Context) {
	defer r.wg.Done()
	timer := time.NewTimer(startupDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		interval := hours(r.deps.Settings.Get("gc_interval_hours"))
		if interval <= 0 {
			timer.Reset(time.Hour)
			continue
		}
		result, err := r.Run(ctx)
		if err != nil {
			var apiErr *apierr.Error
			if !(errors.As(err, &apiErr) && apiErr.Status == 409) {
				r.logger.Warn("maintenance gc failed", "err", err)
			}
			retry := interval / 4
			if retry < 5*time.Minute {
				retry = 5 * time.Minute
			}
			if retry > time.Hour {
				retry = time.Hour
			}
			timer.Reset(retry)
			continue
		}
		r.logger.Info("maintenance gc complete",
			"purgedAssets", result.PurgedAssets,
			"purgedBlobs", result.PurgedBlobs,
			"removedFiles", result.RemovedFiles,
			"failedFiles", result.FailedFiles,
			"removedOrphanFiles", result.RemovedOrphanFiles,
			"removedSessions", result.RemovedSessions,
			"removedUploads", result.RemovedUploads,
			"removedTmp", result.RemovedTmp,
			"missingFiles", result.MissingFiles,
		)
		timer.Reset(jitter(interval))
	}
}

func jitter(interval time.Duration) time.Duration {
	if interval <= 0 {
		return interval
	}
	delta := float64(interval) * 0.1
	offset := (mathrand.Float64()*2 - 1) * delta
	return time.Duration(float64(interval) + offset)
}
