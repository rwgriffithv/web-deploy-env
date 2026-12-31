// Package jobs owns the durable video and audio derivative workers. Jobs are
// claimed from SQLite with short BEGIN IMMEDIATE transactions, run outside any
// database transaction, and publish validated outputs under the blob hash lock.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/transcode"
)

const (
	MaxAttempts     = 3
	defaultPoll     = 250 * time.Millisecond
	failureTimeout  = 5 * time.Second
	recoveryTimeout = 10 * time.Second
)

// Engine is the transcode adapter surface the workers depend on. It is an
// interface so tests can inject deterministic failures without invoking
// ffmpeg.
type Engine interface {
	Probe(ctx context.Context, path string) (transcode.MediaInfo, error)
	TranscodeVideo(ctx context.Context, request transcode.VideoRequest) error
	TranscodeAudio(ctx context.Context, request transcode.AudioRequest) error
	ValidateOutput(ctx context.Context, path, variant string, expectedWidth, expectedHeight int, hasAudio bool) (transcode.MediaInfo, error)
	VideoAvailable() bool
	AudioAvailable() bool
	HDRReady() bool
}

type Deps struct {
	DB           *store.Store
	Storage      *storage.FileStorage
	Engine       Engine
	Settings     *settings.Store
	Locks        *storage.HashLocks
	Logger       *slog.Logger
	PollInterval time.Duration
}

type classSpec struct {
	role           string
	concurrencyKey string
	maxConcurrent  int
}

var classSpecs = []classSpec{
	{role: "video", concurrencyKey: "video_transcode_concurrency", maxConcurrent: 8},
	{role: "audio", concurrencyKey: "audio_transcode_concurrency", maxConcurrent: 8},
}

// Runner owns the worker class goroutines and their lifecycle.
type Runner struct {
	deps      Deps
	poll      time.Duration
	videoWake chan struct{}
	audioWake chan struct{}

	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

func New(deps Deps) *Runner {
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	poll := deps.PollInterval
	if poll <= 0 {
		poll = defaultPoll
	}
	return &Runner{
		deps:      deps,
		poll:      poll,
		videoWake: make(chan struct{}, 1),
		audioWake: make(chan struct{}, 1),
	}
}

// SetLogger attaches the process logger after construction.
func (r *Runner) SetLogger(logger *slog.Logger) {
	if logger != nil {
		r.deps.Logger = logger
	}
}

func (r *Runner) enabled(role string) bool {
	if r.deps.Engine == nil {
		return false
	}
	switch role {
	case "video":
		return r.deps.Engine.VideoAvailable()
	case "audio":
		return r.deps.Engine.AudioAvailable()
	default:
		return false
	}
}

// Wake nudges both worker classes to check for pending rows.
func (r *Runner) Wake() {
	r.WakeRole("video")
	r.WakeRole("audio")
}

// WakeRole nudges one worker class.
func (r *Runner) WakeRole(role string) {
	var channel chan struct{}
	switch role {
	case "video":
		channel = r.videoWake
	case "audio":
		channel = r.audioWake
	default:
		return
	}
	select {
	case channel <- struct{}{}:
	default:
	}
}

// Start runs the startup crash recovery pass and launches the enabled worker
// classes. A class whose required tools/capabilities are missing stays stopped.
func (r *Runner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return nil
	}
	recoverCtx, cancel := context.WithTimeout(ctx, recoveryTimeout)
	reset, failed, err := r.deps.DB.RecoverInterruptedDerivatives(recoverCtx, MaxAttempts)
	cancel()
	if err != nil {
		return fmt.Errorf("recover interrupted derivatives: %w", err)
	}
	if reset > 0 || failed > 0 {
		r.deps.Logger.Info("recovered interrupted derivative jobs", "reset", reset, "failed", failed)
	}
	loopCtx, loopCancel := context.WithCancel(ctx)
	r.cancel = loopCancel
	r.started = true
	for _, spec := range classSpecs {
		if !r.enabled(spec.role) {
			r.deps.Logger.Warn("derivative worker disabled: pipeline unavailable", "role", spec.role)
			continue
		}
		r.wg.Add(1)
		go r.classLoop(loopCtx, spec)
	}
	return nil
}

// Shutdown cancels and waits for every worker (including active ffmpeg
// children), then resets interrupted running rows with the fresh reset context.
func (r *Runner) Shutdown(resetCtx context.Context) error {
	r.mu.Lock()
	cancel := r.cancel
	started := r.started
	r.started = false
	r.cancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if started {
		r.wg.Wait()
	}
	if resetCtx == nil {
		var cancelReset context.CancelFunc
		resetCtx, cancelReset = context.WithTimeout(context.Background(), recoveryTimeout)
		defer cancelReset()
	}
	reset, failed, err := r.deps.DB.RecoverInterruptedDerivatives(resetCtx, MaxAttempts)
	if err != nil {
		return fmt.Errorf("reset interrupted derivatives: %w", err)
	}
	if reset > 0 || failed > 0 {
		r.deps.Logger.Info("reset interrupted derivative jobs on shutdown", "reset", reset, "failed", failed)
	}
	return nil
}

func (r *Runner) wakeChannel(role string) <-chan struct{} {
	if role == "audio" {
		return r.audioWake
	}
	return r.videoWake
}

func (r *Runner) classLoop(ctx context.Context, spec classSpec) {
	defer r.wg.Done()
	var jobsWG sync.WaitGroup
	defer jobsWG.Wait()
	completions := make(chan struct{}, spec.maxConcurrent)
	active := 0
	ticker := time.NewTicker(r.poll)
	defer ticker.Stop()
	wake := r.wakeChannel(spec.role)

	for {
		if ctx.Err() != nil {
			return
		}
		limit := r.deps.Settings.Get(spec.concurrencyKey)
		if limit < 1 {
			limit = 1
		}
		if limit > spec.maxConcurrent {
			limit = spec.maxConcurrent
		}
		for active < limit {
			claimed, err := r.deps.DB.ClaimDerivative(ctx, spec.role, MaxAttempts)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				r.deps.Logger.Error("claim derivative failed", "role", spec.role, "err", err)
				break
			}
			if claimed == nil {
				break
			}
			active++
			jobsWG.Add(1)
			go func(row *store.DerivativeRow) {
				defer jobsWG.Done()
				defer func() { completions <- struct{}{} }()
				r.runJob(ctx, spec.role, row)
			}(claimed)
		}
		select {
		case <-ctx.Done():
			return
		case <-completions:
			if active > 0 {
				active--
			}
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (r *Runner) runJob(ctx context.Context, role string, row *store.DerivativeRow) {
	defer func() {
		if recovered := recover(); recovered != nil {
			r.deps.Logger.Error("derivative job panic recovered",
				"role", role, "id", row.ID, "blobId", row.BlobID, "panic", recovered)
			if err := r.markFailed(row, fmt.Sprintf("panic: %v", recovered)); err != nil {
				r.deps.Logger.Error("mark panicked derivative failed", "id", row.ID, "err", err)
			}
		}
	}()
	err := r.process(ctx, role, row)
	if err == nil {
		return
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		// Shutdown interrupted the job; the reset pass will requeue or fail it
		// according to the attempt cap.
		return
	}
	if errors.Is(err, store.ErrDerivativeClaimLost) {
		r.deps.Logger.Warn("derivative publish skipped: claim lost",
			"role", role, "id", row.ID, "blobId", row.BlobID)
		return
	}
	if errors.Is(err, store.ErrStorageQuotaExceeded) {
		r.deps.Logger.Warn("derivative output rejected by storage quota",
			"role", role, "id", row.ID, "blobId", row.BlobID)
		return
	}
	r.deps.Logger.Warn("derivative job failed",
		"role", role, "id", row.ID, "blobId", row.BlobID,
		"variant", row.Variant, "err", err)
	if failErr := r.markFailed(row, err.Error()); failErr != nil {
		r.deps.Logger.Error("mark derivative failed", "id", row.ID, "err", failErr)
	}
}

func (r *Runner) markFailed(row *store.DerivativeRow, message string) error {
	token := ""
	if row.ClaimToken != nil {
		token = *row.ClaimToken
	}
	if token == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), failureTimeout)
	defer cancel()
	return r.deps.DB.FailDerivative(ctx, row.ID, token, message)
}

func (r *Runner) process(ctx context.Context, role string, row *store.DerivativeRow) error {
	blob, err := r.deps.DB.GetBlob(ctx, row.BlobID)
	if err != nil {
		return err
	}
	if blob == nil {
		return store.ErrDerivativeClaimLost
	}
	if role == "video" && blob.Kind != store.KindVideo {
		return fmt.Errorf("video derivative belongs to %s blob", blob.Kind)
	}
	if role == "audio" && blob.Kind != store.KindAudio {
		return fmt.Errorf("audio derivative belongs to %s blob", blob.Kind)
	}
	sourcePath, err := r.deps.Storage.OriginalPath(blob.ID, blob.Ext)
	if err != nil {
		return err
	}
	if !r.deps.Storage.Exists(sourcePath) {
		return fmt.Errorf("source original file missing for blob %s", blob.ID)
	}
	tempPath := r.deps.Storage.CreateTempPath("." + row.Format)
	defer func() { _ = r.deps.Storage.Remove(tempPath) }()

	info, err := r.deps.Engine.Probe(ctx, sourcePath)
	if err != nil {
		return fmt.Errorf("probe source: %w", err)
	}

	var (
		width      *int
		height     *int
		durationMs int64
		mime       string
		hasAudio   bool
	)
	switch role {
	case "video":
		if info.Video == nil {
			return errors.New("source video stream missing")
		}
		hasAudio = info.Audio != nil
		var audioIndex *int
		if info.Audio != nil {
			index := info.Audio.Index
			audioIndex = &index
		}
		displayWidth, displayHeight := transcode.DisplayDimensions(info.Video)
		targetWidth, targetHeight := transcode.OutputDimensions(displayWidth, displayHeight)
		if targetWidth <= 0 || targetHeight <= 0 {
			return errors.New("could not compute output dimensions")
		}
		hdr := info.HDR()
		if hdr && !r.deps.Engine.HDRReady() {
			return transcode.ErrHDRUnsupported
		}
		if err := r.deps.Engine.TranscodeVideo(ctx, transcode.VideoRequest{
			InputPath:   sourcePath,
			OutputPath:  tempPath,
			VideoIndex:  info.Video.Index,
			AudioIndex:  audioIndex,
			Variant:     row.Variant,
			Width:       targetWidth,
			Height:      targetHeight,
			CapFPS:      transcode.ExceedsThirtyFPS(info.Video),
			Deinterlace: info.Interlaced(),
			HDR:         hdr,
		}); err != nil {
			return fmt.Errorf("transcode video: %w", err)
		}
		outInfo, err := r.deps.Engine.ValidateOutput(ctx, tempPath, row.Variant, targetWidth, targetHeight, hasAudio)
		if err != nil {
			return fmt.Errorf("validate video output: %w", err)
		}
		if outInfo.Video == nil {
			return errors.New("validated video output missing video stream")
		}
		w, h := outInfo.Video.Width, outInfo.Video.Height
		width, height = &w, &h
		durationMs = transcode.DurationMillis(outInfo.Duration)
		mime = derivatives.VideoMIME(row.Variant)
	case "audio":
		if info.Audio == nil {
			return errors.New("source audio stream missing")
		}
		if err := r.deps.Engine.TranscodeAudio(ctx, transcode.AudioRequest{
			InputPath:  sourcePath,
			OutputPath: tempPath,
			AudioIndex: info.Audio.Index,
			Variant:    row.Variant,
		}); err != nil {
			return fmt.Errorf("transcode audio: %w", err)
		}
		outInfo, err := r.deps.Engine.ValidateOutput(ctx, tempPath, row.Variant, 0, 0, false)
		if err != nil {
			return fmt.Errorf("validate audio output: %w", err)
		}
		durationMs = transcode.DurationMillis(outInfo.Duration)
		mime = derivatives.AudioMIME(row.Variant)
	default:
		return fmt.Errorf("unsupported derivative role %q", role)
	}

	parsed, ok := derivatives.ParseDerivativeFile(row.Variant + "." + row.Format)
	if !ok || string(parsed.Role) != role || parsed.Variant != row.Variant || parsed.Format != row.Format {
		return fmt.Errorf("derivative file %s.%s is outside the allowlist", row.Variant, row.Format)
	}
	stat, err := os.Stat(tempPath)
	if err != nil {
		return err
	}
	if stat.Size() <= 0 {
		return errors.New("encoded output is empty")
	}
	destination, err := r.deps.Storage.DerivativePath(blob.ID, row.Variant, row.Format)
	if err != nil {
		return err
	}
	claimToken := ""
	if row.ClaimToken != nil {
		claimToken = *row.ClaimToken
	}
	maxTotalBytes := int64(0)
	if maxGB := r.deps.Settings.Get("max_total_gb"); maxGB > 0 {
		maxTotalBytes = int64(maxGB) * 1024 * 1024 * 1024
	}
	return r.publish(ctx, blob.ID, row, tempPath, destination, claimToken, mime, width, height, durationMs, stat.Size(), maxTotalBytes)
}

func (r *Runner) publish(
	ctx context.Context,
	blobID string,
	row *store.DerivativeRow,
	tempPath, destination, claimToken, mime string,
	width, height *int,
	durationMs int64,
	size, maxTotalBytes int64,
) error {
	unlock := r.deps.Locks.Lock(blobID)
	defer unlock()
	published := false
	publishErr := r.deps.DB.PublishDerivative(ctx, store.PublishDerivativeRequest{
		ID:            row.ID,
		BlobID:        blobID,
		ClaimToken:    claimToken,
		Mime:          mime,
		Width:         width,
		Height:        height,
		DurationMs:    &durationMs,
		Size:          size,
		MaxTotalBytes: maxTotalBytes,
		Publish: func() error {
			if err := r.deps.Storage.PutFromTemp(tempPath, destination); err != nil {
				return err
			}
			published = true
			return nil
		},
	})
	if publishErr != nil && published {
		if removeErr := r.deps.Storage.Remove(destination); removeErr != nil {
			r.deps.Logger.Warn("remove unpublished derivative failed",
				"path", filepath.Base(destination), "err", removeErr)
		}
	}
	return publishErr
}
