package variants

import (
	"context"
	"errors"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

type Result struct {
	Row  store.DerivativeRow
	Path string
}

type call struct {
	done   chan struct{}
	result Result
	err    error
}

// Generator produces derivatives on demand, deduplicating concurrent
// requests for the same media/variant/format.
type Generator struct {
	storage   *storage.FileStorage
	db        *store.Store
	maxPixels int
	settings  *settings.Store
	sem       *semaphore.Semaphore
	counters  *metrics.Counters
	locks     *storage.HashLocks
	proc      Processor

	mu       sync.Mutex
	inflight map[string]*call
}

func NewGenerator(
	fileStorage *storage.FileStorage,
	db *store.Store,
	maxPixels int,
	policy *settings.Store,
	sem *semaphore.Semaphore,
	counters *metrics.Counters,
	locks *storage.HashLocks,
) *Generator {
	return &Generator{
		storage:   fileStorage,
		db:        db,
		maxPixels: maxPixels,
		settings:  policy,
		sem:       sem,
		counters:  counters,
		locks:     locks,
		proc:      NewProcessor(),
		inflight:  map[string]*call{},
	}
}

func (g *Generator) Get(ctx context.Context, media *store.MediaRow, variant string, width int, format Format) (Result, error) {
	filePath, err := g.storage.DerivativePath(media.BlobID, variant, string(format))
	if err != nil {
		return Result{}, err
	}
	existing, err := g.db.GetDerivative(ctx, media.BlobID, variant, string(format))
	if err != nil {
		return Result{}, err
	}
	if existing != nil && existing.Status == "ready" && g.storage.Exists(filePath) {
		return Result{Row: *existing, Path: filePath}, nil
	}

	key := media.BlobID + ":" + variant + ":" + string(format)
	g.mu.Lock()
	if running, ok := g.inflight[key]; ok {
		g.mu.Unlock()
		select {
		case <-running.done:
			return running.result, running.err
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	current := &call{done: make(chan struct{})}
	g.inflight[key] = current
	g.mu.Unlock()

	current.result, current.err = g.generate(ctx, media, variant, width, format, filePath)

	g.mu.Lock()
	delete(g.inflight, key)
	g.mu.Unlock()
	close(current.done)
	return current.result, current.err
}

func (g *Generator) generate(
	ctx context.Context,
	media *store.MediaRow,
	variant string,
	width int,
	format Format,
	filePath string,
) (Result, error) {
	release, err := g.sem.Acquire(ctx, g.settings.Get("transform_concurrency"), g.settings.Get("transform_queue"))
	if err != nil {
		return Result{}, err
	}
	defer release()

	// Hold the same per-hash lock used by ingest and purge for the whole
	// read/generate/write/upsert sequence.
	unlock := g.locks.Lock(media.BlobID)
	defer unlock()

	blob, err := g.db.GetBlob(ctx, media.BlobID)
	if err != nil {
		return Result{}, err
	}
	if blob == nil {
		return Result{}, errors.New("media blob no longer exists")
	}
	if blob.Kind != store.KindImage {
		return Result{}, errors.New("derivative generation requires an image blob")
	}
	if existing, err := g.db.GetDerivative(ctx, media.BlobID, variant, string(format)); err != nil {
		return Result{}, err
	} else if existing != nil && existing.Status == "ready" && g.storage.Exists(filePath) {
		return Result{Row: *existing, Path: filePath}, nil
	}

	source, err := g.storage.OriginalPath(media.BlobID, media.Ext)
	if err != nil {
		return Result{}, err
	}
	temp := g.storage.CreateTempPath("." + string(format))
	generated, err := g.proc.Generate(source, temp, width, format, g.maxPixels)
	if err != nil {
		_ = g.storage.Remove(temp)
		return Result{}, err
	}
	maxTotalBytes := int64(0)
	if maxGB := g.settings.Get("max_total_gb"); maxGB > 0 {
		maxTotalBytes = int64(maxGB) * 1024 * 1024 * 1024
	}
	published := false
	err = g.db.PublishImageDerivative(ctx, store.PublishImageDerivativeRequest{
		BlobID: media.BlobID, Variant: variant, Format: string(format),
		Mime: derivatives.ImageMIME(format), Width: generated.Width, Height: generated.Height,
		Size: generated.Size, MaxTotalBytes: maxTotalBytes,
		Publish: func() error {
			if err := g.storage.PutFromTemp(temp, filePath); err != nil {
				return err
			}
			published = true
			return nil
		},
	})
	if err != nil {
		if !published {
			_ = g.storage.Remove(temp)
		} else {
			_ = g.storage.Remove(filePath)
		}
		if errors.Is(err, store.ErrStorageQuotaExceeded) {
			return Result{}, apierr.New(507, "storage_quota_exceeded")
		}
		return Result{}, err
	}
	g.counters.Transforms().Add(1)
	row, err := g.db.GetDerivative(ctx, media.BlobID, variant, string(format))
	if err != nil {
		return Result{}, err
	}
	if row == nil {
		return Result{}, errors.New("derivative row missing after generation")
	}
	return Result{Row: *row, Path: filePath}, nil
}
