// Package ingest validates uploaded bytes, derives their identity, dedupes
// them against stored media, and records the metadata row.
package ingest

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/gabriel-vasile/mimetype"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/variants"
)

var defaultAllowedMime = map[string]bool{
	"image/jpeg":      true,
	"image/png":       true,
	"image/webp":      true,
	"image/avif":      true,
	"image/gif":       true,
	"application/pdf": true,
	"video/mp4":       true,
	"video/webm":      true,
	"video/quicktime": true,
	"audio/mpeg":      true,
	"audio/ogg":       true,
	"audio/wav":       true,
	"audio/webm":      true,
	"text/plain":      true,
}

var extByMime = map[string]string{
	"image/jpeg":      "jpg",
	"image/png":       "png",
	"image/webp":      "webp",
	"image/avif":      "avif",
	"image/gif":       "gif",
	"image/svg+xml":   "png",
	"application/pdf": "pdf",
	"video/mp4":       "mp4",
	"video/webm":      "webm",
	"video/quicktime": "mov",
	"audio/mpeg":      "mp3",
	"audio/ogg":       "ogg",
	"audio/wav":       "wav",
	"audio/webm":      "weba",
	"text/plain":      "txt",
}

type Options struct {
	OriginalName string
	Visibility   store.Visibility
	AllowedKinds []store.MediaKind
}

type Service struct {
	storage  *storage.FileStorage
	db       *store.Store
	cfg      config.Config
	settings *settings.Store
	sem      *semaphore.Semaphore
	proc     variants.Processor
}

func New(
	fileStorage *storage.FileStorage,
	db *store.Store,
	cfg config.Config,
	policy *settings.Store,
	sem *semaphore.Semaphore,
) *Service {
	return &Service{
		storage:  fileStorage,
		db:       db,
		cfg:      cfg,
		settings: policy,
		sem:      sem,
		proc:     variants.NewProcessor(),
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

func (s *Service) assertQuota(incomingBytes int64) error {
	maxGB := s.settings.Get("max_total_gb")
	if maxGB == 0 {
		return nil
	}
	usage, err := s.db.UsageBytes()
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

	allowed := defaultAllowedMime
	if len(s.cfg.AllowedMime) > 0 {
		allowed = make(map[string]bool, len(s.cfg.AllowedMime))
		for _, entry := range s.cfg.AllowedMime {
			allowed[entry] = true
		}
	}
	if !allowed[mime] {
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
		out := s.storage.CreateTempPath("." + extByMime[mime])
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
		if mapped, found := extByMime[mime]; found {
			ext = mapped
		}
		width, height = &result.Width, &result.Height
	}

	hash, err := storage.HashFile(workingPath)
	if err != nil {
		return nil, err
	}
	if existing, err := s.db.GetMedia(hash); err != nil {
		return nil, err
	} else if existing != nil {
		if storedPath, pathErr := s.storage.OriginalPath(hash, existing.Ext); pathErr == nil && s.storage.Exists(storedPath) {
			revived, err := s.db.ReviveMedia(hash, options.Visibility)
			if err != nil {
				return nil, err
			}
			if revived != nil {
				return revived, nil
			}
		}
		// Metadata without matching bytes (or an inconsistent row): discard
		// the row and its variants, then store the upload fresh below.
		stale, err := s.db.DeleteVariants(hash)
		if err != nil {
			return nil, err
		}
		for _, variant := range stale {
			if variantPath, pathErr := s.storage.VariantPath(hash, variant.Variant, variant.Format); pathErr == nil {
				_ = s.storage.Remove(variantPath)
			}
		}
		if err := s.db.DeleteMedia(hash); err != nil {
			return nil, err
		}
	}

	destination, err := s.storage.OriginalPath(hash, ext)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(workingPath)
	if err != nil {
		return nil, err
	}
	if err := s.assertQuota(info.Size()); err != nil {
		return nil, err
	}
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
	row, err := s.db.InsertMedia(store.NewMedia{
		ID:           hash,
		OriginalName: cleanName(options.OriginalName),
		Mime:         mime,
		Ext:          ext,
		Size:         stored.Size(),
		Width:        width,
		Height:       height,
		Kind:         kindFor(mime),
		Visibility:   options.Visibility,
	})
	if err != nil {
		return nil, fmt.Errorf("record media: %w", err)
	}
	return row, nil
}

// BaseName keeps the original-name normalization testable.
func BaseName(name string) string { return cleanName(name) }
