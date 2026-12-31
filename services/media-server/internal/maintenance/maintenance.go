// Package maintenance owns the reference-aware garbage collection of
// unreferenced media, durable file deletion retries, and filesystem repair.
package maintenance

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

const (
	gcTimeout      = 10 * time.Minute
	workerInterval = 45 * time.Second
	startupDelay   = time.Minute
	purgeBatch     = 500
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
	DB                   *store.Store
	Storage              *storage.FileStorage
	Settings             *settings.Store
	Flight               *singleflight.Flight
	Locks                *storage.HashLocks
	SweepUploads         func(context.Context) (int, error)
	AuthClockSkewSeconds int
	Logger               *slog.Logger
	// RemoveFile overrides Storage.RemoveFileAndSync when set. It exists so
	// tests can inject unlink failures without weakening the production path.
	RemoveFile func(path string) error
}

func (d Deps) removeAndSync(path string) error {
	if d.RemoveFile != nil {
		return d.RemoveFile(path)
	}
	return d.Storage.RemoveFileAndSync(path)
}

func hours(value int) time.Duration {
	return time.Duration(value) * time.Hour
}

func days(value int) time.Duration {
	return time.Duration(value) * 24 * time.Hour
}

// PurgeUnreferencedAssets removes assets with no references once their grace
// or retention window has elapsed. Blob metadata and outbox rows commit in the
// same transaction.
func PurgeUnreferencedAssets(ctx context.Context, deps Deps) (assets int, blobs int, failed int, err error) {
	orphanGrace := hours(deps.Settings.Get("orphan_grace_hours"))
	retention := days(deps.Settings.Get("unreferenced_retention_days"))
	items, err := deps.DB.ListPurgeableAssets(ctx, orphanGrace, retention, purgeBatch)
	if err != nil {
		return 0, 0, 0, err
	}
	errs := []error{}
	for _, asset := range items {
		unlock := deps.Locks.Lock(asset.BlobID)
		result, deleteErr := deps.DB.DeleteUnreferencedAsset(ctx, asset.ID)
		unlock()
		switch {
		case errors.Is(deleteErr, store.ErrAssetReferenced), errors.Is(deleteErr, store.ErrAssetNotFound):
			continue
		case deleteErr != nil:
			failed++
			errs = append(errs, deleteErr)
			continue
		}
		assets++
		if result.BlobPurged {
			blobs++
		}
	}
	return assets, blobs, failed, errors.Join(errs...)
}

// ReclaimOrphanBlobs removes blob rows with no assets after the shared upload
// grace. This is only a crash-leftover path because ingest is transactional.
func ReclaimOrphanBlobs(ctx context.Context, deps Deps) (int, error) {
	grace := hours(deps.Settings.Get("orphan_grace_hours"))
	blobs, err := deps.DB.ListOrphanedBlobsOlderThan(ctx, grace)
	if err != nil {
		return 0, err
	}
	purged := 0
	errs := []error{}
	for _, blob := range blobs {
		unlock := deps.Locks.Lock(blob.ID)
		removed, purgeErr := deps.DB.PurgeBlobIfOrphaned(ctx, blob.ID)
		unlock()
		if purgeErr != nil {
			errs = append(errs, purgeErr)
			continue
		}
		if removed {
			purged++
		}
	}
	return purged, errors.Join(errs...)
}

// SweepSessions removes stale terminal upload session rows after the
// retention window required to preserve single-use capability bindings.
func SweepSessions(ctx context.Context, deps Deps) (int64, error) {
	retention := hours(deps.Settings.Get("upload_session_retention_hours"))
	binding := time.Duration(
		deps.Settings.Get("upload_grant_max_ttl")+deps.AuthClockSkewSeconds,
	) * time.Second
	if binding > retention {
		retention = binding
	}
	return deps.DB.CleanupTerminalUploadSessions(ctx, retention+time.Second, time.Now())
}

// SweepTemp removes abandoned non-tus temporary files.
func SweepTemp(deps Deps) (int, int, error) {
	grace := hours(deps.Settings.Get("temp_file_grace_hours"))
	return deps.Storage.RemoveStaleTempFiles(time.Now().Add(-grace))
}

// RunGC runs every maintenance task independently. A failure in one task is
// reported but does not stop the others.
func RunGC(ctx context.Context, deps Deps) (GcResult, error) {
	ctx, cancel := context.WithTimeout(ctx, gcTimeout)
	defer cancel()

	result := GcResult{}
	errs := []error{}

	assets, blobs, failed, err := PurgeUnreferencedAssets(ctx, deps)
	result.PurgedAssets += assets
	result.PurgedBlobs += blobs
	result.FailedFiles += failed
	if err != nil {
		errs = append(errs, err)
	}

	blobs, err = ReclaimOrphanBlobs(ctx, deps)
	result.PurgedBlobs += blobs
	if err != nil {
		errs = append(errs, err)
	}

	removed, failed, err := DrainFileDeletions(ctx, deps)
	result.RemovedFiles += removed
	result.FailedFiles += failed
	if err != nil {
		errs = append(errs, err)
	}

	removed, failed, err = ReconcileFiles(ctx, deps)
	result.RemovedOrphanFiles += removed
	result.FailedFiles += failed
	if err != nil {
		errs = append(errs, err)
	}

	uploadCount := 0
	if deps.SweepUploads != nil {
		uploadCount, err = deps.SweepUploads(ctx)
		if err != nil {
			errs = append(errs, err)
		}
	}
	result.RemovedUploads += uploadCount

	sessionCount, err := SweepSessions(ctx, deps)
	result.RemovedSessions += sessionCount
	if err != nil {
		errs = append(errs, err)
	}

	tmpCount, tmpFailed, err := SweepTemp(deps)
	result.RemovedTmp += tmpCount
	result.FailedFiles += tmpFailed
	if err != nil {
		errs = append(errs, err)
	}

	missing, err := DiagnoseMissingFiles(ctx, deps)
	result.MissingFiles += missing
	if err != nil {
		errs = append(errs, err)
	}

	missingDerivatives, err := DiagnoseMissingDerivatives(ctx, deps)
	result.MissingFiles += missingDerivatives
	if err != nil {
		errs = append(errs, err)
	}

	return result, errors.Join(errs...)
}

// Runner owns the deletion worker (always) and the periodic GC loop (when
// enabled). The worker must not be disabled by gc_interval_hours=0 because it
// drains durable deletion intents created by normal operations.
type Runner struct {
	deps   Deps
	logger *slog.Logger
	wake   chan struct{}

	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	status Status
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

// Wake nudges the deletion worker after an enqueue. A pending wake is enough.
func (r *Runner) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Run executes one GC pass through the shared singleflight. The result covers
// all tasks; err joins partial failures.
func (r *Runner) Run(ctx context.Context) (GcResult, error) {
	result, err := singleflight.Run(r.deps.Flight, func() (GcResult, error) {
		run, runErr := RunGC(ctx, r.deps)
		r.record(run, runErr)
		return run, runErr
	})
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) && apiErr.Status == 409 {
		return GcResult{}, err
	}
	return result, err
}

func (r *Runner) record(result GcResult, err error) {
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.LastRunAt = &now
	r.status.Runs++
	r.status.MissingFiles = result.MissingFiles
	if err != nil {
		r.status.Failures++
		r.status.LastError = err.Error()
		return
	}
	r.status.LastSuccessAt = &now
	r.status.LastError = ""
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
	if r.deps.SweepUploads != nil {
		removed, err := r.deps.SweepUploads(ctx)
		if removed > 0 {
			r.logger.Info("upload session sweep", "removedUploads", removed)
		}
		if err != nil {
			r.logger.Warn("upload session sweep failed", "err", err, "removedUploads", removed)
		}
	}
	removed, failed, err := DrainFileDeletions(ctx, r.deps)
	if removed > 0 {
		r.logger.Info("file deletion drain", "removed", removed, "failed", failed)
	}
	if err != nil {
		r.logger.Warn("file deletion drain failed", "err", err, "failed", failed)
	}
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
			r.logger.Warn("maintenance gc failed", "err", err)
			// Retry sooner than a full interval, but keep it bounded.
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
	offset := (rand.Float64()*2 - 1) * delta
	return time.Duration(float64(interval) + offset)
}
