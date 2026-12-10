package variants

import (
	"context"
	"errors"
	"sync"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

type Result struct {
	Row  store.VariantRow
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
	filePath, err := g.storage.VariantPath(media.BlobID, variant, string(format))
	if err != nil {
		return Result{}, err
	}
	existing, err := g.db.GetVariant(ctx, media.BlobID, variant, string(format))
	if err != nil {
		return Result{}, err
	}
	if existing != nil && g.storage.Exists(filePath) {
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
	if existing, err := g.db.GetVariant(ctx, media.BlobID, variant, string(format)); err != nil {
		return Result{}, err
	} else if existing != nil && g.storage.Exists(filePath) {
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
	if err := g.storage.PutFromTemp(temp, filePath); err != nil {
		_ = g.storage.Remove(temp)
		return Result{}, err
	}
	g.counters.Transforms().Add(1)
	if err := g.db.UpsertVariant(ctx, store.VariantRow{
		BlobID:  media.BlobID,
		Variant: variant,
		Format:  string(format),
		Width:   generated.Width,
		Height:  generated.Height,
		Size:    generated.Size,
	}); err != nil {
		// The metadata did not commit, so the derivative on disk has no owner.
		// Remove it now; reconciliation would otherwise keep it forever while
		// the blob row exists.
		_ = g.storage.Remove(filePath)
		return Result{}, err
	}
	row, err := g.db.GetVariant(ctx, media.BlobID, variant, string(format))
	if err != nil {
		return Result{}, err
	}
	if row == nil {
		return Result{}, errors.New("variant row missing after generation")
	}
	return Result{Row: *row, Path: filePath}, nil
}
