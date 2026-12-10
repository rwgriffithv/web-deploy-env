// Package tus wires the tus 1.0 resumable-upload protocol to the media
// service: grant validation, quota checks, ingest on completion, and
// expiration of abandoned uploads.
package tus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tusdfilestore "github.com/tus/tusd/v2/pkg/filestore"
	tusdhandler "github.com/tus/tusd/v2/pkg/handler"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/token"
)

const basePath = "/media/uploads"

type Service struct {
	cfg      config.Config
	db       *store.Store
	settings *settings.Store
	ingest   *ingest.Service
	counters *metrics.Counters
	handler  *tusdhandler.UnroutedHandler
	logger   *slog.Logger
}

func New(
	cfg config.Config,
	db *store.Store,
	fileStorage *storage.FileStorage,
	policy *settings.Store,
	ingestService *ingest.Service,
	counters *metrics.Counters,
	logger *slog.Logger,
) (*Service, error) {
	if err := os.MkdirAll(cfg.TusDir, 0o755); err != nil {
		return nil, fmt.Errorf("create tus directory: %w", err)
	}
	service := &Service{
		cfg:      cfg,
		db:       db,
		settings: policy,
		ingest:   ingestService,
		counters: counters,
		logger:   logger,
	}
	composer := tusdhandler.NewStoreComposer()
	tusdfilestore.New(cfg.TusDir).UseIn(composer)
	handler, err := tusdhandler.NewUnroutedHandler(tusdhandler.Config{
		StoreComposer:             composer,
		BasePath:                  basePath,
		DisableDownload:           true,
		Cors:                      &tusdhandler.CorsConfig{Disable: true},
		PreUploadCreateCallback:   service.onUploadCreate,
		PreFinishResponseCallback: service.onUploadFinish,
	})
	if err != nil {
		return nil, fmt.Errorf("create tus handler: %w", err)
	}
	service.handler = handler
	return service, nil
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	message := "internal_error"
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		status = apiErr.Status
		message = apiErr.Message
	}
	encoded, _ := json.Marshal(map[string]string{"error": message})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func (s *Service) authorize(r *http.Request) error {
	if s.cfg.SigningSecret == "" {
		return apierr.New(503, "signing_secret_not_configured")
	}
	grant, err := token.UploadGrantFromHeader(r.Header.Get("Authorization"), s.cfg.SigningSecret)
	if err != nil {
		return err
	}
	uploadID := strings.TrimPrefix(r.URL.Path, basePath+"/")
	if uploadID != "" && uploadID != r.URL.Path {
		bound, found, err := s.db.GetUploadGrant(r.Context(), grant.Jti)
		if err != nil {
			return err
		}
		if !found || bound != uploadID {
			return apierr.New(403, "upload_grant_mismatch")
		}
		return nil
	}
	length, err := strconv.ParseFloat(r.Header.Get("Upload-Length"), 64)
	if err != nil || length <= 0 {
		return apierr.New(411, "upload_length_required")
	}
	if length > float64(grant.MaxBytes) {
		return apierr.New(413, "upload_too_large")
	}
	return nil
}

// relativeLocationWriter strips the origin from tus Location headers so the
// contract matches the TypeScript service's relativeLocation behavior.
type relativeLocationWriter struct {
	http.ResponseWriter
}

func (w *relativeLocationWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *relativeLocationWriter) WriteHeader(status int) {
	if location := w.Header().Get("Location"); location != "" {
		if parsed, err := url.Parse(location); err == nil && parsed.IsAbs() {
			w.Header().Set("Location", parsed.RequestURI())
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (s *Service) Handler() http.Handler {
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			s.handler.PostFile(w, r)
		case http.MethodHead:
			s.handler.HeadFile(w, r)
		case http.MethodPatch:
			s.handler.PatchFile(w, r)
		case http.MethodDelete:
			s.handler.DelFile(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	tusHandler := s.handler.Middleware(http.StripPrefix(basePath, dispatch))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorize(r); err != nil {
			writeError(w, err)
			return
		}
		tusHandler.ServeHTTP(&relativeLocationWriter{ResponseWriter: w}, r)
	})
}

func toTusError(err error) error {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		return tusdhandler.Error{
			ErrorCode: "ERR_MEDIA",
			Message:   apiErr.Message,
			HTTPResponse: tusdhandler.HTTPResponse{
				StatusCode: apiErr.Status,
				Body:       apiErr.Message,
			},
		}
	}
	return err
}

func (s *Service) onUploadCreate(hook tusdhandler.HookEvent) (tusdhandler.HTTPResponse, tusdhandler.FileInfoChanges, error) {
	grant, err := token.UploadGrantFromHeader(hook.HTTPRequest.Header.Get("Authorization"), s.cfg.SigningSecret)
	if err != nil {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, toTusError(err)
	}
	maxGB := s.settings.Get("max_total_gb")
	// tusd's hook event does not carry the originating request context, so
	// these two bookkeeping calls use a background context. They are the only
	// store calls outside request/worker scope.
	hookCtx := context.Background()
	if maxGB > 0 {
		usage, err := s.db.UsageBytes(hookCtx)
		if err != nil {
			return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, err
		}
		if usage+hook.Upload.Size > int64(maxGB)*1024*1024*1024 {
			return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{},
				toTusError(apierr.New(507, "storage_quota_exceeded"))
		}
	}
	// The hook runs before the store assigns an ID, so choose one here and
	// claim the grant against it (the TypeScript hook already had upload.id).
	id, err := newUploadID()
	if err != nil {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, err
	}
	claimed, err := s.db.ClaimUploadGrant(hookCtx, grant.Jti, id)
	if err != nil {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, err
	}
	if !claimed {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{},
			toTusError(apierr.New(403, "upload_grant_reused"))
	}
	return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{ID: id}, nil
}

func newUploadID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func (s *Service) onUploadFinish(hook tusdhandler.HookEvent) (tusdhandler.HTTPResponse, error) {
	infoPath := filepath.Join(s.cfg.TusDir, hook.Upload.ID+".info")

	storagePath := hook.Upload.Storage[tusdfilestore.StorageKeyPath]
	if storagePath == "" {
		return tusdhandler.HTTPResponse{}, errors.New("tus upload has no storage path")
	}
	filename := hook.Upload.MetaData["filename"]
	if filename == "" {
		filename = hook.Upload.ID
	}
	visibility := store.VisibilityPublic
	if hook.Upload.MetaData["visibility"] == "private" {
		visibility = store.VisibilityPrivate
	}
	if _, err := s.ingest.Ingest(hook.Context, storagePath, ingest.Options{
		OriginalName: filename,
		Visibility:   visibility,
	}); err != nil {
		// Ingest removed the source bytes on every path. Remove the metadata
		// too: there is no inspect/retry path, so retaining only .info would
		// advertise a retention contract the service does not provide.
		if removeErr := os.Remove(infoPath); removeErr != nil && !os.IsNotExist(removeErr) {
			s.logger.Warn("tus failed-ingest cleanup", "id", hook.Upload.ID, "err", removeErr)
		}
		s.logger.Warn("tus ingest failed", "id", hook.Upload.ID, "err", err)
		return tusdhandler.HTTPResponse{}, toTusError(err)
	}
	// Ingest succeeded: the upload is complete and its bytes were consumed.
	_ = os.Remove(infoPath)
	s.counters.UploadsCompleted().Add(1)
	return tusdhandler.HTTPResponse{}, nil
}

// CleanUpExpiredUploads removes incomplete uploads older than the configured
// expiration, plus orphan tus binaries that have no `.info` metadata. Both the
// expiration and the orphan sweep use the same cutoff so an in-flight binary
// is never mistaken for a leftover.
func (s *Service) CleanUpExpiredUploads() (int, error) {
	hours := s.settings.Get("tus_expiration_hours")
	cutoff := time.Now().Add(-time.Duration(hours) * time.Hour)
	entries, err := os.ReadDir(s.cfg.TusDir)
	if err != nil {
		return 0, err
	}
	type expiredUpload struct {
		infoPath   string
		binaryPath string
	}
	expired := []expiredUpload{}
	live := map[string]bool{}
	errs := []error{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".info") {
			continue
		}
		infoPath := filepath.Join(s.cfg.TusDir, entry.Name())
		id := strings.TrimSuffix(entry.Name(), ".info")
		binaryPath := filepath.Join(s.cfg.TusDir, id)
		if data, err := os.ReadFile(infoPath); err == nil {
			var fileInfo tusdhandler.FileInfo
			if json.Unmarshal(data, &fileInfo) == nil && fileInfo.Storage[tusdfilestore.StorageKeyPath] != "" {
				binaryPath = fileInfo.Storage[tusdfilestore.StorageKeyPath]
			}
		}
		live[filepath.Clean(binaryPath)] = true
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %s: %w", infoPath, err))
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		expired = append(expired, expiredUpload{infoPath: infoPath, binaryPath: binaryPath})
	}
	removed := 0
	for _, upload := range expired {
		failed := false
		for _, path := range []string{upload.binaryPath, upload.infoPath} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("remove %s: %w", path, err))
				failed = true
			}
		}
		if !failed {
			removed++
		}
	}
	// A crash can leave a binary without its `.info` file. Remove those too,
	// but only when they are past the same expiration window.
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".info") {
			continue
		}
		path := filepath.Join(s.cfg.TusDir, entry.Name())
		if live[filepath.Clean(path)] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %s: %w", path, err))
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove %s: %w", path, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
