// Package ingest validates uploaded bytes, derives their identity, dedupes
// them against stored media, and records the metadata row.
package ingest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/gabriel-vasile/mimetype"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/poster"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/variants"
)

func defaultAllowedMime(mime string) bool {
	switch mime {
	case "image/jpeg", "image/png", "image/webp", "image/avif",
		"application/pdf",
		"video/mp4", "video/webm", "video/quicktime",
		"audio/mpeg", "audio/ogg", "audio/wav", "audio/webm",
		"text/plain":
		return true
	default:
		return false
	}
}

// extensionForMime returns the storage extension for a validated MIME type.
// SVG maps to png because it is never accepted or served; the mapping exists
// only for the deliberate rejection path.
func extensionForMime(mime string) string {
	switch mime {
	case "image/jpeg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/avif":
		return "avif"
	case "image/svg+xml":
		return "png"
	case "application/pdf":
		return "pdf"
	case "video/mp4":
		return "mp4"
	case "video/webm":
		return "webm"
	case "video/quicktime":
		return "mov"
	case "audio/mpeg":
		return "mp3"
	case "audio/ogg":
		return "ogg"
	case "audio/wav":
		return "wav"
	case "audio/webm":
		return "weba"
	case "text/plain":
		return "txt"
	default:
		return ""
	}
}

type Options struct {
	OriginalName string
	Visibility   store.Visibility
	AllowedKinds []store.MediaKind
}

type Service struct {
	storage   *storage.FileStorage
	db        *store.Store
	cfg       config.Config
	settings  *settings.Store
	sem       *semaphore.Semaphore
	locks     *storage.HashLocks
	proc      variants.Processor
	extractor poster.Extractor
	logger    *slog.Logger
}

func New(
	fileStorage *storage.FileStorage,
	db *store.Store,
	cfg config.Config,
	policy *settings.Store,
	sem *semaphore.Semaphore,
	locks *storage.HashLocks,
) *Service {
	return &Service{
		storage:   fileStorage,
		db:        db,
		cfg:       cfg,
		settings:  policy,
		sem:       sem,
		locks:     locks,
		proc:      variants.NewProcessor(),
		extractor: poster.NewFFmpeg(),
		logger:    slog.New(slog.DiscardHandler),
	}
}

// SetLogger lets the HTTP layer attach the process logger after construction.
func (s *Service) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

func kindFor(mime string) store.MediaKind {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return store.KindImage
	case strings.HasPrefix(mime, "video/"):
		return store.KindVideo
	case strings.HasPrefix(mime, "audio/"):
		return store.KindAudio
	default:
		return store.KindDocument
	}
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

func detectMime(filePath string) (mime, ext string, ok bool) {
	if info, err := os.Stat(filePath); err == nil && info.Size() == 0 {
		// file-type reports nothing for empty input; do not let the text
		// sniffer turn an empty body into a "valid" text upload.
		return "", "", false
	}
	if detected, err := mimetype.DetectFile(filePath); err == nil && detected != nil {
		// file-type (the TS detector) reports the bare media type; mimetype
		// appends parameters such as "; charset=utf-8".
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

func (s *Service) assertQuota(ctx context.Context, incomingBytes int64) error {
	maxGB := s.settings.Get("max_total_gb")
	if maxGB == 0 {
		return nil
	}
	usage, err := s.db.UsageBytes(ctx)
	if err != nil {
		return err
	}
	if usage+incomingBytes > int64(maxGB)*1024*1024*1024 {
		return apierr.New(507, "storage_quota_exceeded")
	}
	return nil
}

func (s *Service) withTransformSlot(ctx context.Context, task func() (variants.SanitizeResult, error)) (variants.SanitizeResult, error) {
	release, err := s.sem.Acquire(ctx, s.settings.Get("transform_concurrency"), s.settings.Get("transform_queue"))
	if err != nil {
		return variants.SanitizeResult{}, err
	}
	defer release()
	return task()
}

// extractPoster runs ffmpeg under the same transform slot as image work so
// video decoding cannot starve or overcommit the service.
func (s *Service) extractPoster(ctx context.Context, sourcePath string) (string, poster.Result, error) {
	release, err := s.sem.Acquire(ctx, s.settings.Get("transform_concurrency"), s.settings.Get("transform_queue"))
	if err != nil {
		return "", poster.Result{}, err
	}
	defer release()

	outputPath := s.storage.CreateTempPath("." + poster.Format)
	result, err := s.extractor.Extract(ctx, poster.Request{
		SourcePath: sourcePath,
		OutputPath: outputPath,
		Width:      s.cfg.PosterWidth,
		Quality:    s.cfg.PosterQuality,
		Seek:       s.cfg.PosterSeek,
	})
	if err != nil {
		_ = s.storage.Remove(outputPath)
		return "", poster.Result{}, err
	}
	return outputPath, result, nil
}

// posterError maps extraction failures to the API contract. A missing tool is
// an operator problem (503); an undecodable video is a bad upload (422).
func (s *Service) posterError(err error) error {
	switch {
	case errors.Is(err, poster.ErrUnavailable):
		return apierr.New(503, "video_pipeline_unavailable")
	case errors.Is(err, poster.ErrDecode):
		s.logger.Warn("video poster extraction failed", "err", err)
		return apierr.New(422, "video_decode_failed")
	default:
		return err
	}
}

func (s *Service) Ingest(ctx context.Context, sourcePath string, options Options) (*store.MediaRow, error) {
	workingPath := sourcePath
	cleanupPath := ""
	defer func() {
		if cleanupPath != "" {
			_ = s.storage.Remove(cleanupPath)
		}
		_ = s.storage.Remove(sourcePath)
	}()

	mime, ext, ok := detectMime(sourcePath)
	if !ok {
		mime, ext = "application/octet-stream", "bin"
	}
	var width, height *int

	allowed := defaultAllowedMime(mime)
	if len(s.cfg.AllowedMime) > 0 {
		allowed = slices.Contains(s.cfg.AllowedMime, mime)
	}
	if !allowed {
		return nil, apierr.New(415, "unsupported_media_type: "+mime)
	}
	kind := kindFor(mime)
	if len(options.AllowedKinds) > 0 {
		permitted := false
		for _, candidate := range options.AllowedKinds {
			if candidate == kind {
				permitted = true
				break
			}
		}
		if !permitted {
			return nil, apierr.New(415, "unsupported_media_kind: "+string(kind))
		}
	}

	switch {
	case mime == "image/svg+xml":
		// Deliberate: SVG can carry script, so it is never accepted or served.
		return nil, apierr.New(415, "unsupported_media_type: image/svg+xml")
	case s.cfg.StripMetadata && variants.CanSanitize(mime):
		out := s.storage.CreateTempPath("." + extensionForMime(mime))
		result, err := s.withTransformSlot(ctx, func() (variants.SanitizeResult, error) {
			return s.proc.Sanitize(workingPath, out, mime, s.cfg.MaxPixels)
		})
		if err != nil {
			_ = s.storage.Remove(out)
			return nil, err
		}
		cleanupPath = out
		workingPath = out
		ext = result.Ext
		width, height = &result.Width, &result.Height
	case strings.HasPrefix(mime, "image/"):
		result, err := s.proc.Dimensions(workingPath, s.cfg.MaxPixels)
		if err != nil {
			return nil, err
		}
		if mapped := extensionForMime(mime); mapped != "" {
			ext = mapped
		}
		width, height = &result.Width, &result.Height
	}

	hash, err := storage.HashFile(workingPath)
	if err != nil {
		return nil, err
	}

	// Extract the poster before taking the hash lock: decoding is the slow part
	// and two uploads of the same new bytes must not serialize on it. The lock
	// still decides which poster file and row commit.
	var posterTemp string
	var posterResult poster.Result
	if kind == store.KindVideo {
		variantPath, err := s.storage.VariantPath(hash, poster.VariantName, poster.Format)
		if err != nil {
			return nil, err
		}
		existing, err := s.db.GetVariant(ctx, hash, poster.VariantName, poster.Format)
		if err != nil {
			return nil, err
		}
		// Existing videos created before posters, and blobs whose poster file
		// disappeared, are filled in by the next upload of the same bytes.
		if existing == nil || !s.storage.Exists(variantPath) {
			posterTemp, posterResult, err = s.extractPoster(ctx, workingPath)
			if err != nil {
				return nil, s.posterError(err)
			}
			defer func() {
				if posterTemp != "" {
					_ = s.storage.Remove(posterTemp)
				}
			}()
		}
	}

	// The hash lock covers "check bytes -> write file -> commit metadata ->
	// release". Purge and the deletion worker take the same lock.
	unlock := s.locks.Lock(hash)
	defer unlock()

	existingBlob, err := s.db.GetBlob(ctx, hash)
	if err != nil {
		return nil, err
	}
	blobExt := ext
	blobMime := mime
	blobWidth, blobHeight := width, height
	if existingBlob != nil {
		blobExt = existingBlob.Ext
		blobMime = existingBlob.Mime
		blobWidth = existingBlob.Width
		blobHeight = existingBlob.Height
	}
	destination, err := s.storage.OriginalPath(hash, blobExt)
	if err != nil {
		return nil, err
	}
	size := int64(0)
	if existingBlob != nil && s.storage.Exists(destination) {
		size = existingBlob.Size
	} else {
		info, err := os.Stat(workingPath)
		if err != nil {
			return nil, err
		}
		if err := s.assertQuota(ctx, info.Size()); err != nil {
			return nil, err
		}
		// Dedupe is storage-level: identical bytes keep one original and one
		// variant set. Only the asset row is new per upload.
		if err := s.storage.PutFromTemp(workingPath, destination); err != nil {
			return nil, err
		}
		if cleanupPath == workingPath {
			cleanupPath = ""
		}
		stored, err := os.Stat(destination)
		if err != nil {
			return nil, err
		}
		size = stored.Size()
	}

	// Commit the poster under the same lock. Another upload may have won the
	// race while this one decoded; then its row and file are authoritative.
	var posterVariant *store.VariantRow
	if posterTemp != "" {
		variantPath, err := s.storage.VariantPath(hash, poster.VariantName, poster.Format)
		if err != nil {
			return nil, err
		}
		existing, err := s.db.GetVariant(ctx, hash, poster.VariantName, poster.Format)
		if err != nil {
			return nil, err
		}
		if existing != nil && s.storage.Exists(variantPath) {
			_ = s.storage.Remove(posterTemp)
			posterTemp = ""
		} else {
			if err := s.storage.PutFromTemp(posterTemp, variantPath); err != nil {
				return nil, err
			}
			posterTemp = ""
			posterVariant = &store.VariantRow{
				BlobID:  hash,
				Variant: poster.VariantName,
				Format:  poster.Format,
				Width:   posterResult.Width,
				Height:  posterResult.Height,
				Size:    posterResult.Size,
			}
		}
	}

	assetID, err := newAssetID()
	if err != nil {
		return nil, err
	}
	row, err := s.db.IngestAssetWithVariant(ctx, store.NewBlob{
		ID:     hash,
		Mime:   blobMime,
		Ext:    blobExt,
		Size:   size,
		Width:  blobWidth,
		Height: blobHeight,
		Kind:   kindFor(blobMime),
	}, store.NewAsset{
		ID:           assetID,
		BlobID:       hash,
		OriginalName: cleanName(options.OriginalName),
		Visibility:   options.Visibility,
	}, posterVariant)
	if err != nil {
		if posterVariant != nil {
			// The row did not commit, so the derivative on disk has no owner.
			if variantPath, pathErr := s.storage.VariantPath(hash, poster.VariantName, poster.Format); pathErr == nil {
				_ = s.storage.Remove(variantPath)
			}
		}
		return nil, fmt.Errorf("record asset: %w", err)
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
