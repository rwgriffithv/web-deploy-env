package variants

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

const (
	lazyMaxAttempts = 5
	lazyLeaseTTL    = 60 * time.Second
	lazyWait        = 10 * time.Second
)

type Result struct {
	Row  store.DerivativeRow
	Path string
}

// Generator produces image derivatives on demand. Concurrent requests across
// replicas coordinate through durable derivative claims; no process-local lock
// or deterministic publish path participates in correctness.
type Generator struct {
	storage   *storage.FileStorage
	db        *store.Store
	maxPixels int
	settings  *settings.Store
	sem       *semaphore.Semaphore
	counters  *metrics.Counters
	proc      Processor
	owner     string
}

func NewGenerator(
	fileStorage *storage.FileStorage,
	db *store.Store,
	maxPixels int,
	policy *settings.Store,
	sem *semaphore.Semaphore,
	counters *metrics.Counters,
) *Generator {
	host, _ := os.Hostname()
	if host == "" {
		host = "media"
	}
	return &Generator{
		storage:   fileStorage,
		db:        db,
		maxPixels: maxPixels,
		settings:  policy,
		sem:       sem,
		counters:  counters,
		proc:      NewProcessor(),
		owner:     fmt.Sprintf("%s-%d", host, os.Getpid()),
	}
}

func (g *Generator) Get(ctx context.Context, media *store.MediaRow, variant string, width int, format Format) (Result, error) {
	key := media.BlobID + ":" + variant + ":" + string(format)
	if existing, err := g.db.GetDerivative(ctx, media.BlobID, variant, string(format)); err != nil {
		return Result{}, err
	} else if existing != nil && existing.Status == "ready" && existing.PublishedPath != nil && *existing.PublishedPath != "" {
		absolute, pathErr := g.storage.AbsDataPath(*existing.PublishedPath)
		if pathErr == nil && g.storage.Exists(absolute) {
			return Result{Row: *existing, Path: absolute}, nil
		}
	}
	deadline := time.Now().Add(lazyWait)
	for {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		row, claimed, err := g.db.EnsureAndClaimImageDerivative(
			ctx, media.BlobID, variant, string(format),
			derivatives.ImageMIME(format), g.owner,
			lazyMaxAttempts, lazyLeaseTTL,
			func(blobID, claimToken, v, f string) (string, string, error) {
				return g.storage.DerivativeTokenPaths(blobID, v, f, claimToken)
			},
		)
		if err != nil {
			return Result{}, err
		}
		if row == nil {
			// Another replica holds the row lock; poll with bounded wait.
		} else if row.Status == "ready" {
			if row.PublishedPath == nil || *row.PublishedPath == "" {
				return Result{}, apierr.New(503, "image_derivative_unavailable")
			}
			absolute, pathErr := g.storage.AbsDataPath(*row.PublishedPath)
			if pathErr != nil || !g.storage.Exists(absolute) {
				_, _ = g.db.MarkDerivativeMissing(ctx, row.ID)
				return Result{}, apierr.New(503, "image_derivative_unavailable")
			}
			return Result{Row: *row, Path: absolute}, nil
		} else if row.Status == "failed" {
			return Result{}, apierr.New(503, "image_derivative_unavailable")
		} else if claimed && row.Status == "running" && row.ClaimOwner != nil &&
			*row.ClaimOwner == g.owner && row.ClaimToken != nil && row.LeaseExpiresAt != nil {
			return g.generate(ctx, media, row, variant, width, format)
		}
		if time.Now().After(deadline) {
			return Result{}, apierr.NewRetryAfter(503, "image_derivative_pending", 1)
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		_ = key
	}
}

func (g *Generator) generate(
	ctx context.Context,
	media *store.MediaRow,
	row *store.DerivativeRow,
	variant string,
	width int,
	format Format,
) (Result, error) {
	if row.PublishedPath == nil || *row.PublishedPath == "" || row.StagedPath == nil || *row.StagedPath == "" {
		return Result{}, errors.New("derivative claim is missing reserved token paths")
	}
	claimToken := *row.ClaimToken
	release, err := g.sem.Acquire(ctx, g.settings.Get("transform_concurrency"), g.settings.Get("transform_queue"))
	if err != nil {
		_, _ = g.db.ReleaseDerivativeClaim(context.Background(), row.ID, claimToken)
		return Result{}, err
	}
	defer release()

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopHeartbeat := startClaimHeartbeat(workCtx, cancel, g.db, row.ID, claimToken)
	defer stopHeartbeat()

	blob, err := g.db.GetBlob(workCtx, media.BlobID)
	if err != nil {
		return Result{}, g.fail(row, claimToken, err)
	}
	if blob == nil {
		return Result{}, g.fail(row, claimToken, errors.New("media blob no longer exists"))
	}
	if blob.Kind != store.KindImage {
		return Result{}, g.fail(row, claimToken, errors.New("derivative generation requires an image blob"))
	}
	source, err := g.storage.AbsDataPath(blob.OriginalPath)
	if err != nil || !g.storage.Exists(source) {
		if err == nil {
			err = errors.New("source original file missing")
		}
		return Result{}, g.fail(row, claimToken, err)
	}
	temp := g.storage.CreateTempPath("." + string(format))
	generated, err := g.proc.Generate(source, temp, width, format, g.maxPixels)
	if err != nil {
		_ = g.storage.Remove(temp)
		return Result{}, g.fail(row, claimToken, err)
	}
	if generated.Width <= 0 || generated.Height <= 0 || generated.Size <= 0 {
		_ = g.storage.Remove(temp)
		return Result{}, g.fail(row, claimToken, errors.New("generated image derivative is empty"))
	}
	sha, err := storage.HashFile(temp)
	if err != nil {
		_ = g.storage.Remove(temp)
		return Result{}, g.fail(row, claimToken, err)
	}
	stagedRel, publishedRel := *row.StagedPath, *row.PublishedPath
	if err := g.storage.PublishTemp(temp, stagedRel); err != nil {
		_ = g.storage.Remove(temp)
		return Result{}, err
	}
	stagedAbs, err := g.storage.AbsDataPath(stagedRel)
	if err != nil {
		_ = g.storage.Remove(temp)
		return Result{}, err
	}
	publishedAbs, err := g.storage.AbsDataPath(publishedRel)
	if err != nil {
		_ = g.storage.Remove(temp)
		return Result{}, err
	}
	if err := g.storage.PublishStaged(stagedAbs, publishedAbs); err != nil {
		_ = g.storage.RemoveFileAndSync(stagedAbs)
		return Result{}, err
	}
	maxTotalBytes := int64(0)
	if maxGB := g.settings.Get("max_total_gb"); maxGB > 0 {
		maxTotalBytes = int64(maxGB) * 1024 * 1024 * 1024
	}
	widthValue, heightValue := generated.Width, generated.Height
	err = g.db.MarkDerivativeReady(workCtx, store.MarkDerivativeReadyRequest{
		ID:            row.ID,
		BlobID:        media.BlobID,
		ClaimToken:    claimToken,
		Mime:          derivatives.ImageMIME(format),
		Width:         &widthValue,
		Height:        &heightValue,
		Size:          generated.Size,
		SHA256:        sha,
		MaxTotalBytes: maxTotalBytes,
	})
	if err != nil {
		_ = g.storage.RemoveFileAndSync(publishedAbs)
		if errors.Is(err, store.ErrStorageQuotaExceeded) {
			return Result{}, apierr.New(507, "storage_quota_exceeded")
		}
		return Result{}, err
	}
	g.counters.Transforms().Add(1)
	updated, err := g.db.GetDerivative(ctx, media.BlobID, variant, string(format))
	if err != nil {
		return Result{}, err
	}
	if updated == nil {
		return Result{}, errors.New("derivative row missing after generation")
	}
	return Result{Row: *updated, Path: publishedAbs}, nil
}

func (g *Generator) fail(row *store.DerivativeRow, claimToken string, cause error) error {
	failCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = g.db.FailDerivativeClaim(failCtx, row.ID, claimToken, cause.Error(), lazyMaxAttempts)
	var apiErr *apierr.Error
	if errors.As(cause, &apiErr) {
		return cause
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return apierr.New(422, "image_derivative_failed")
}

func startClaimHeartbeat(
	parent context.Context,
	cancel context.CancelFunc,
	db *store.Store,
	id int64,
	claimToken string,
) func() {
	ctx, stop := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				hbCtx, hbCancel := context.WithTimeout(ctx, 5*time.Second)
				ok, err := db.HeartbeatDerivativeClaim(hbCtx, id, claimToken, lazyLeaseTTL)
				hbCancel()
				if err != nil || !ok {
					cancel()
					return
				}
			}
		}
	}()
	return func() {
		stop()
		<-done
	}
}
