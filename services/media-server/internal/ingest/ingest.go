// Package ingest validates uploaded bytes, probes media containers, derives
// their identity, dedupes them against stored media, and atomically admits
// derivative jobs and metadata rows.
package ingest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gabriel-vasile/mimetype"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/transcode"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/variants"
)

// Engine is the media-service transcode adapter used by ingest for probes,
// poster frame extraction, and synchronous audio decode validation. It is an
// interface so tests can inject deterministic probe/validation outcomes.
type Engine interface {
	Probe(ctx context.Context, path string) (transcode.MediaInfo, error)
	ExtractPosterFrame(ctx context.Context, input string, videoIndex int, seek time.Duration, output string) error
	ValidateAudio(ctx context.Context, input string, audioIndex int) error
	VideoAvailable() bool
	AudioAvailable() bool
	HDRReady() bool
}

type Options struct {
	OriginalName string
	Visibility   store.Visibility
	AllowedKinds []store.MediaKind
	// UploadSessionID is the durable upload ledger row completed by this
	// ingest. Empty is the single-request ingest path used by internal tests.
	UploadSessionID string
}

type Service struct {
	storage  *storage.FileStorage
	db       *store.Store
	cfg      config.Config
	settings *settings.Store
	sem      *semaphore.Semaphore
	locks    *storage.HashLocks
	proc     variants.Processor
	engine   Engine
	logger   *slog.Logger
	notifier func(store.MediaKind)
}

func New(
	fileStorage *storage.FileStorage,
	db *store.Store,
	cfg config.Config,
	policy *settings.Store,
	sem *semaphore.Semaphore,
	locks *storage.HashLocks,
	engine Engine,
) *Service {
	return &Service{
		storage:  fileStorage,
		db:       db,
		cfg:      cfg,
		settings: policy,
		sem:      sem,
		locks:    locks,
		proc:     variants.NewProcessor(),
		engine:   engine,
		logger:   slog.New(slog.DiscardHandler),
	}
}

// SetLogger lets the HTTP layer attach the process logger after construction.
func (s *Service) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

// SetNotifier installs a callback invoked after an asset with derivative jobs
// commits, so workers can wake immediately instead of waiting for a poll.
func (s *Service) SetNotifier(notifier func(store.MediaKind)) {
	s.notifier = notifier
}

// cleanName mirrors the TypeScript normalization: basename only, control
// characters dropped, trimmed, defaulted, and capped at 255 characters.
func cleanName(name string) string {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	printable := strings.Map(func(r rune) rune {
		if r < 32 {
			return -1
		}
		return r
	}, base)
	printable = strings.TrimSpace(printable)
	if printable == "" {
		printable = "upload"
	}
	runes := []rune(printable)
	if len(runes) > 255 {
		printable = string(runes[:255])
	}
	return printable
}

var safeExtPattern = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

func safeExt(value string) string {
	value = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "."))
	if safeExtPattern.MatchString(value) {
		return value
	}
	return "bin"
}

func detectMime(filePath string) (mime, ext string, ok bool) {
	if info, err := os.Stat(filePath); err == nil && info.Size() == 0 {
		return "", "", false
	}
	if detected, err := mimetype.DetectFile(filePath); err == nil && detected != nil {
		mime = strings.TrimSpace(strings.Split(detected.String(), ";")[0])
		return mime, strings.TrimPrefix(detected.Extension(), "."), true
	}
	file, err := os.Open(filePath)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = file.Close() }()
	buffer := make([]byte, 4096)
	read, _ := file.Read(buffer)
	head := strings.ToLower(strings.TrimLeft(string(buffer[:read]), " \t\r\n"))
	if strings.Contains(head, "<svg") {
		return "image/svg+xml", "svg", true
	}
	if strings.HasPrefix(head, "%pdf") {
		return "application/pdf", "pdf", true
	}
	return "", "", false
}

func looksLikeSVG(filePath string) bool {
	file, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	buffer := make([]byte, 4096)
	read, _ := file.Read(buffer)
	head := buffer[:read]
	head = bytes.TrimPrefix(head, []byte{0xEF, 0xBB, 0xBF})
	head = bytes.TrimLeft(head, " \t\r\n")
	if len(head) == 0 || head[0] != '<' {
		return false
	}
	lower := bytes.ToLower(head)
	return bytes.Contains(lower, []byte("<svg"))
}

func supportedImageMime(mime string) bool {
	switch mime {
	case "image/jpeg", "image/png", "image/webp", "image/avif":
		return true
	default:
		return false
	}
}

func checkAllowedKind(kind store.MediaKind, allowed []store.MediaKind) error {
	if len(allowed) == 0 {
		return nil
	}
	for _, candidate := range allowed {
		if candidate == kind {
			return nil
		}
	}
	return apierr.New(415, "unsupported_media_kind: "+string(kind))
}

func canonicalVideoInput(sniffed string) (string, string, bool) {
	canonical := derivatives.CanonicalMime(sniffed)
	switch canonical {
	case "video/mp4", "audio/mp4":
		return "video/mp4", "mp4", true
	case "video/webm", "audio/webm":
		return "video/webm", "webm", true
	case "video/quicktime":
		return "video/quicktime", "mov", true
	default:
		ext := derivatives.ExtensionForMime(canonical)
		if strings.HasPrefix(canonical, "video/") && ext != "" {
			return canonical, ext, true
		}
		return "", "", false
	}
}

func canonicalAudioInput(sniffed string) (string, string, bool) {
	canonical := derivatives.CanonicalMime(sniffed)
	if mime, ext, ok := derivatives.AudioContainerMime(canonical); ok {
		return mime, ext, true
	}
	if canonical == "video/quicktime" {
		return "", "", false
	}
	if strings.HasPrefix(canonical, "audio/") {
		if ext := derivatives.ExtensionForMime(canonical); ext != "" {
			return canonical, ext, true
		}
	}
	return "", "", false
}

func transcodePlans(plans []derivatives.PlanRow) []store.NewDerivative {
	out := make([]store.NewDerivative, 0, len(plans))
	for _, plan := range plans {
		out = append(out, store.NewDerivative{
			Variant:    plan.Variant,
			Format:     plan.Format,
			Role:       string(plan.Role),
			Status:     string(plan.Status),
			Mime:       plan.Mime,
			VideoCodec: plan.VideoCodec,
			AudioCodec: plan.AudioCodec,
			Width:      plan.Width,
			Height:     plan.Height,
			DurationMs: plan.DurationMs,
			Size:       plan.Size,
		})
	}
	return out
}

type posterFile struct {
	Format   derivatives.ImageFormat
	TempPath string
	Width    int
	Height   int
	Size     int64
}

func posterPlans(files []posterFile) []store.NewDerivative {
	rows := make([]store.NewDerivative, 0, len(files))
	for _, file := range files {
		width, height, size := file.Width, file.Height, file.Size
		rows = append(rows, store.NewDerivative{
			Variant: "poster",
			Format:  string(file.Format),
			Role:    string(derivatives.RolePoster),
			Status:  string(derivatives.StatusReady),
			Mime:    derivatives.ImageMIME(file.Format),
			Width:   &width,
			Height:  &height,
			Size:    &size,
		})
	}
	return rows
}

func (s *Service) acquireTransform(ctx context.Context) (func(), error) {
	return s.sem.Acquire(ctx, s.settings.Get("transform_concurrency"), s.settings.Get("transform_queue"))
}

func (s *Service) probeError(sniffed string, err error) error {
	audioHint := strings.HasPrefix(sniffed, "audio/") || sniffed == "application/ogg"
	if errors.Is(err, transcode.ErrUnavailable) {
		if audioHint {
			return apierr.New(503, "audio_pipeline_unavailable")
		}
		return apierr.New(503, "video_pipeline_unavailable")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	s.logger.Warn("media probe failed", "mime", sniffed, "err", err)
	if audioHint {
		return apierr.New(422, "audio_decode_failed")
	}
	return apierr.New(422, "video_decode_failed")
}

func (s *Service) validateVideoInfo(info transcode.MediaInfo) error {
	if info.Video == nil || info.Duration <= 0 {
		return apierr.New(422, "video_decode_failed")
	}
	if info.Duration > time.Duration(s.settings.Get("video_max_duration_seconds"))*time.Second {
		return apierr.New(422, "video_too_long")
	}
	width, height := transcode.DisplayDimensions(info.Video)
	if width <= 0 || height <= 0 {
		return apierr.New(422, "video_decode_failed")
	}
	longEdge, shortEdge := width, height
	if height > width {
		longEdge, shortEdge = height, width
	}
	if longEdge > s.settings.Get("video_max_long_edge") || shortEdge > s.settings.Get("video_max_short_edge") {
		return apierr.New(422, "video_too_large")
	}
	if info.HDR() && !s.engine.HDRReady() {
		return apierr.New(422, "video_hdr_unsupported")
	}
	return nil
}

func (s *Service) validateAudioInfo(info transcode.MediaInfo) error {
	if info.Audio == nil || info.Duration <= 0 {
		return apierr.New(422, "audio_decode_failed")
	}
	if info.Duration > time.Duration(s.settings.Get("audio_max_duration_seconds"))*time.Second {
		return apierr.New(422, "audio_too_long")
	}
	return nil
}

func (s *Service) validateAudioDecode(ctx context.Context, sourcePath string, audioIndex int) error {
	release, err := s.acquireTransform(ctx)
	if err != nil {
		return err
	}
	validateErr := s.engine.ValidateAudio(ctx, sourcePath, audioIndex)
	release()
	if validateErr == nil {
		return nil
	}
	if errors.Is(validateErr, transcode.ErrUnavailable) {
		return apierr.New(503, "audio_pipeline_unavailable")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.logger.Warn("audio decode validation failed", "err", validateErr)
	return apierr.New(422, "audio_decode_failed")
}

func clampSeek(seek, duration time.Duration) time.Duration {
	if seek < 0 {
		return 0
	}
	if duration > 0 && seek > duration {
		return duration
	}
	return seek
}

func (s *Service) preparePosters(
	ctx context.Context,
	sourcePath string,
	videoIndex int,
	duration time.Duration,
) ([]posterFile, error) {
	release, err := s.acquireTransform(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	pngTemp := s.storage.CreateTempPath(".poster.png")
	defer func() { _ = s.storage.Remove(pngTemp) }()
	if err := s.engine.ExtractPosterFrame(
		ctx, sourcePath, videoIndex, clampSeek(s.cfg.PosterSeek, duration), pngTemp,
	); err != nil {
		if errors.Is(err, transcode.ErrUnavailable) {
			return nil, apierr.New(503, "video_pipeline_unavailable")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.logger.Warn("video poster extraction failed", "err", err)
		return nil, apierr.New(422, "video_decode_failed")
	}
	files := make([]posterFile, 0, len(derivatives.ImageFormats))
	cleanup := func() {
		for _, file := range files {
			_ = s.storage.Remove(file.TempPath)
		}
	}
	for _, format := range derivatives.ImageFormats {
		output := s.storage.CreateTempPath("." + string(format))
		generated, err := s.proc.GeneratePoster(
			pngTemp, output, s.cfg.PosterWidth, variants.Format(format), s.cfg.MaxPixels,
		)
		if err != nil {
			_ = s.storage.Remove(output)
			cleanup()
			var apiErr *apierr.Error
			if errors.As(err, &apiErr) && apiErr.Status == 503 {
				return nil, err
			}
			s.logger.Warn("poster encode failed", "format", format, "err", err)
			return nil, apierr.New(422, "video_decode_failed")
		}
		if generated.Width <= 0 || generated.Height <= 0 || generated.Size <= 0 {
			_ = s.storage.Remove(output)
			cleanup()
			return nil, apierr.New(422, "video_decode_failed")
		}
		files = append(files, posterFile{
			Format:   format,
			TempPath: output,
			Width:    generated.Width,
			Height:   generated.Height,
			Size:     generated.Size,
		})
	}
	return files, nil
}

func (s *Service) Ingest(ctx context.Context, sourcePath string, options Options) (*store.MediaRow, error) {
	cleanupPaths := []string{sourcePath}
	defer func() {
		for _, path := range cleanupPaths {
			if path != "" {
				_ = s.storage.Remove(path)
			}
		}
	}()

	mime, sniffedExt, ok := detectMime(sourcePath)
	if !ok {
		mime, sniffedExt = "application/octet-stream", "bin"
	}
	if looksLikeSVG(sourcePath) {
		mime, sniffedExt = "image/svg+xml", "svg"
	}
	if derivatives.BlockedInputMime(mime) {
		return nil, apierr.New(415, "unsupported_media_type: "+mime)
	}
	canonicalSniff := derivatives.CanonicalMime(mime)
	allowed := derivatives.DefaultAllowedMime(mime) || derivatives.DefaultAllowedMime(canonicalSniff)
	if len(s.cfg.AllowedMime) > 0 {
		allowed = slices.Contains(s.cfg.AllowedMime, mime) ||
			slices.Contains(s.cfg.AllowedMime, canonicalSniff)
	}
	if !allowed {
		return nil, apierr.New(415, "unsupported_media_type: "+mime)
	}

	workingPath := sourcePath
	var (
		finalMime  string
		finalExt   string
		kind       store.MediaKind
		width      *int
		height     *int
		durationMs *int64
		transcodes []store.NewDerivative
		posters    []posterFile
	)

	switch {
	case strings.HasPrefix(mime, "image/"):
		kind = store.KindImage
		if err := checkAllowedKind(kind, options.AllowedKinds); err != nil {
			return nil, err
		}
		if !supportedImageMime(canonicalSniff) {
			return nil, apierr.New(415, "unsupported_media_type: "+mime)
		}
		finalMime = canonicalSniff
		finalExt = derivatives.ExtensionForMime(finalMime)
		if finalExt == "" {
			finalExt = safeExt(sniffedExt)
		}
		var dimensions variants.Dimensions
		if s.cfg.StripMetadata && variants.CanSanitize(finalMime) {
			output := s.storage.CreateTempPath("." + finalExt)
			cleanupPaths = append(cleanupPaths, output)
			release, err := s.acquireTransform(ctx)
			if err != nil {
				return nil, err
			}
			result, err := s.proc.Sanitize(workingPath, output, finalMime, s.cfg.MaxPixels)
			release()
			if err != nil {
				return nil, err
			}
			workingPath = output
			if result.Ext != "" {
				finalExt = safeExt(result.Ext)
			}
			dimensions = result.Dimensions
		} else {
			release, err := s.acquireTransform(ctx)
			if err != nil {
				return nil, err
			}
			dimensions, err = s.proc.Dimensions(workingPath, s.cfg.MaxPixels)
			release()
			if err != nil {
				return nil, err
			}
		}
		if dimensions.Width <= 0 || dimensions.Height <= 0 {
			return nil, apierr.New(415, "invalid_image")
		}
		width, height = &dimensions.Width, &dimensions.Height

	case derivatives.IsMediaContainer(mime) || derivatives.IsMediaContainer(canonicalSniff) ||
		strings.HasPrefix(mime, "video/") || strings.HasPrefix(mime, "audio/"):
		info, err := s.engine.Probe(ctx, workingPath)
		if err != nil {
			return nil, s.probeError(mime, err)
		}
		switch {
		case info.Video != nil:
			kind = store.KindVideo
			if err := checkAllowedKind(kind, options.AllowedKinds); err != nil {
				return nil, err
			}
			if !s.engine.VideoAvailable() {
				return nil, apierr.New(503, "video_pipeline_unavailable")
			}
			if err := s.validateVideoInfo(info); err != nil {
				return nil, err
			}
			canonicalMime, ext, ok := canonicalVideoInput(mime)
			if !ok {
				return nil, apierr.New(415, "unsupported_media_type: "+mime)
			}
			finalMime, finalExt = canonicalMime, ext
			displayWidth, displayHeight := transcode.DisplayDimensions(info.Video)
			width, height = &displayWidth, &displayHeight
			ms := transcode.DurationMillis(info.Duration)
			durationMs = &ms
			transcodes = transcodePlans(derivatives.VideoPlans(info.Audio != nil))
			preparedPosters, err := s.preparePosters(ctx, workingPath, info.Video.Index, info.Duration)
			if err != nil {
				return nil, err
			}
			for _, file := range preparedPosters {
				cleanupPaths = append(cleanupPaths, file.TempPath)
			}
			posters = preparedPosters

		case info.Audio != nil:
			kind = store.KindAudio
			if err := checkAllowedKind(kind, options.AllowedKinds); err != nil {
				return nil, err
			}
			if !s.engine.AudioAvailable() {
				return nil, apierr.New(503, "audio_pipeline_unavailable")
			}
			if err := s.validateAudioInfo(info); err != nil {
				return nil, err
			}
			canonicalMime, ext, ok := canonicalAudioInput(mime)
			if !ok {
				return nil, apierr.New(415, "unsupported_media_type: "+mime)
			}
			finalMime, finalExt = canonicalMime, ext
			if err := s.validateAudioDecode(ctx, workingPath, info.Audio.Index); err != nil {
				return nil, err
			}
			ms := transcode.DurationMillis(info.Duration)
			durationMs = &ms
			transcodes = transcodePlans(derivatives.AudioPlans())

		default:
			return nil, apierr.New(422, "video_decode_failed")
		}

	default:
		kind = store.KindDocument
		if err := checkAllowedKind(kind, options.AllowedKinds); err != nil {
			return nil, err
		}
		finalMime = canonicalSniff
		if finalMime == "" {
			finalMime = mime
		}
		finalExt = derivatives.ExtensionForMime(finalMime)
		if finalExt == "" {
			finalExt = safeExt(sniffedExt)
		}
	}

	if finalMime == "" || finalExt == "" {
		return nil, apierr.New(415, "unsupported_media_type: "+mime)
	}

	hash, err := storage.HashFile(workingPath)
	if err != nil {
		return nil, err
	}

	unlock := s.locks.Lock(hash)
	defer unlock()

	existingBlob, err := s.db.GetBlob(ctx, hash)
	if err != nil {
		return nil, err
	}
	existingRows, err := s.db.ListDerivatives(ctx, hash)
	if err != nil {
		return nil, err
	}
	existingByKey := map[string]store.DerivativeRow{}
	for _, row := range existingRows {
		existingByKey[store.DerivativeKey(row.Variant, row.Format)] = row
	}

	blob := store.NewBlob{
		ID:         hash,
		Mime:       finalMime,
		Ext:        finalExt,
		Width:      width,
		Height:     height,
		DurationMs: durationMs,
		Kind:       kind,
	}
	if existingBlob != nil {
		blob.Mime = existingBlob.Mime
		blob.Ext = existingBlob.Ext
		blob.Size = existingBlob.Size
		blob.Width = existingBlob.Width
		blob.Height = existingBlob.Height
		blob.DurationMs = existingBlob.DurationMs
		blob.Kind = existingBlob.Kind
	} else {
		stat, err := os.Stat(workingPath)
		if err != nil {
			return nil, err
		}
		blob.Size = stat.Size()
	}

	originalDest, err := s.storage.OriginalPath(hash, blob.Ext)
	if err != nil {
		return nil, err
	}
	publishOriginal := existingBlob == nil || !s.storage.Exists(originalDest)

	publishPosterKeys := map[string]bool{}
	publishPosters := []posterFile{}
	for _, file := range posters {
		key := store.DerivativeKey("poster", string(file.Format))
		destination, err := s.storage.DerivativePath(hash, "poster", string(file.Format))
		if err != nil {
			return nil, err
		}
		if existing, ok := existingByKey[key]; ok && existing.Status == "ready" && s.storage.Exists(destination) {
			continue
		}
		publishPosterKeys[key] = true
		publishPosters = append(publishPosters, file)
	}

	published := []string{}
	publish := func() error {
		if publishOriginal {
			if err := s.storage.PutFromTemp(workingPath, originalDest); err != nil {
				return err
			}
			published = append(published, originalDest)
		}
		for _, file := range publishPosters {
			destination, err := s.storage.DerivativePath(hash, "poster", string(file.Format))
			if err != nil {
				return err
			}
			if err := s.storage.PutFromTemp(file.TempPath, destination); err != nil {
				return err
			}
			published = append(published, destination)
		}
		return nil
	}

	assetID, err := newAssetID()
	if err != nil {
		return nil, err
	}
	queueLimits := map[string]int{
		"video": s.settings.Get("video_transcode_queue"),
		"audio": s.settings.Get("audio_transcode_queue"),
	}
	maxTotalBytes := int64(0)
	if maxGB := s.settings.Get("max_total_gb"); maxGB > 0 {
		maxTotalBytes = int64(maxGB) * 1024 * 1024 * 1024
	}
	row, err := s.db.AdmitIngest(ctx, store.IngestRequest{
		Blob: blob,
		Asset: store.NewAsset{
			ID:           assetID,
			BlobID:       hash,
			OriginalName: cleanName(options.OriginalName),
			Visibility:   options.Visibility,
		},
		Transcodes:       transcodes,
		Posters:          posterPlans(posters),
		PublishPosters:   publishPosterKeys,
		Publish:          publish,
		QueueLimits:      queueLimits,
		MaxTotalBytes:    maxTotalBytes,
		SessionID:        options.UploadSessionID,
		UploadExpiration: time.Duration(s.settings.Get("tus_expiration_hours")) * time.Hour,
		Now:              time.Now(),
	})
	if err != nil {
		for _, destination := range published {
			_ = s.storage.Remove(destination)
		}
		var queueErr *store.QueueFullError
		if errors.As(err, &queueErr) {
			return nil, apierr.NewRetryAfter(503, queueErr.Role+"_transcode_queue_full", 1)
		}
		if errors.Is(err, store.ErrStorageQuotaExceeded) {
			return nil, apierr.New(507, "storage_quota_exceeded")
		}
		return nil, fmt.Errorf("record asset: %w", err)
	}
	if s.notifier != nil && (blob.Kind == store.KindVideo || blob.Kind == store.KindAudio) {
		s.notifier(blob.Kind)
	}
	return row, nil
}

// newAssetID returns an opaque 64-hex asset id, keeping the app and URL
// validators hash-shaped while the blob id remains the content hash.
func newAssetID() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// BaseName keeps the original-name normalization testable.
func BaseName(name string) string { return cleanName(name) }
