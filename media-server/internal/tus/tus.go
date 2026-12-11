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
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

const basePath = "/media/uploads"

type Service struct {
	cfg      config.Config
	db       *store.Store
	settings *settings.Store
	ingest   *ingest.Service
	counters *metrics.Counters
	verifier authcap.UploadVerifier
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
	verifier authcap.UploadVerifier,
	logger *slog.Logger,
) (*Service, error) {
	if verifier == nil {
		return nil, errors.New("capability verifier is required")
	}
	if err := os.MkdirAll(cfg.TusDir, 0o755); err != nil {
		return nil, fmt.Errorf("create tus directory: %w", err)
	}
	service := &Service{
		cfg:      cfg,
		db:       db,
		settings: policy,
		ingest:   ingestService,
		counters: counters,
		verifier: verifier,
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

func (s *Service) maxUploadBytes() int64 {
	return int64(s.settings.Get("max_upload_mb")) * 1024 * 1024
}

func (s *Service) uploadGrant(ctx context.Context, header string) (*authcap.UploadGrant, error) {
	raw, err := authcap.UploadCapabilityFromHeader(header)
	if err != nil {
		return nil, err
	}
	grant, err := s.verifier.VerifyUpload(ctx, raw)
	if err != nil {
		return nil, err
	}
	if grant.LifetimeSeconds() > int64(s.settings.Get("upload_grant_max_ttl")) {
		return nil, authcap.ErrInvalid
	}
	return grant, nil
}

func (s *Service) authorize(r *http.Request) error {
	grant, err := s.uploadGrant(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	uploadID := strings.TrimPrefix(r.URL.Path, basePath+"/")
	if uploadID != "" && uploadID != r.URL.Path {
		bound, found, err := s.db.GetUploadGrant(r.Context(), grant.JTI)
		if err != nil {
			return err
		}
		if !found || bound != uploadID {
			return apierr.New(403, "upload_grant_mismatch")
		}
		return nil
	}
	length, err := strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
	if err != nil || length <= 0 {
		return apierr.New(411, "upload_length_required")
	}
	if length > grant.MaxBytes || length > s.maxUploadBytes() {
		return apierr.New(413, "upload_too_large")
	}
	return nil
}

func validateUploadMetadata(grant *authcap.UploadGrant, metadata tusdhandler.MetaData) error {
	visibility := metadata["visibility"]
	if visibility == "" || visibility != grant.Visibility {
		return apierr.New(403, "upload_claim_mismatch")
	}
	if grant.Kind != "" && metadata["kind"] != grant.Kind {
		return apierr.New(403, "upload_claim_mismatch")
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
	grant, err := s.uploadGrant(hook.Context, hook.HTTPRequest.Header.Get("Authorization"))
	if err != nil {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, toTusError(err)
	}
	if hook.Upload.Size <= 0 {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{},
			toTusError(apierr.New(411, "upload_length_required"))
	}
	if hook.Upload.Size > grant.MaxBytes || hook.Upload.Size > s.maxUploadBytes() {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{},
			toTusError(apierr.New(413, "upload_too_large"))
	}
	if err := validateUploadMetadata(grant, hook.Upload.MetaData); err != nil {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, toTusError(err)
	}
	maxGB := s.settings.Get("max_total_gb")
	if maxGB > 0 {
		usage, err := s.db.UsageBytes(hook.Context)
		if err != nil {
			return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, err
		}
		if usage+hook.Upload.Size > int64(maxGB)*1024*1024*1024 {
			return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{},
				toTusError(apierr.New(507, "storage_quota_exceeded"))
		}
	}
	// The hook runs before the store assigns an ID, so choose one here and
	// claim the capability's jti against it (the TypeScript hook already had
	// upload.id).
	id, err := newUploadID()
	if err != nil {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, err
	}
	claimed, err := s.db.ClaimUploadGrant(hook.Context, grant.JTI, id)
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

func (s *Service) discardUpload(hook tusdhandler.HookEvent, infoPath string) {
	if storagePath := hook.Upload.Storage[tusdfilestore.StorageKeyPath]; storagePath != "" {
		if err := os.Remove(storagePath); err != nil && !os.IsNotExist(err) {
			s.logger.Warn("tus cleanup failed", "id", hook.Upload.ID, "err", err)
		}
	}
	if err := os.Remove(infoPath); err != nil && !os.IsNotExist(err) {
		s.logger.Warn("tus metadata cleanup failed", "id", hook.Upload.ID, "err", err)
	}
}

func (s *Service) onUploadFinish(hook tusdhandler.HookEvent) (tusdhandler.HTTPResponse, error) {
	infoPath := filepath.Join(s.cfg.TusDir, hook.Upload.ID+".info")

	storagePath := hook.Upload.Storage[tusdfilestore.StorageKeyPath]
	if storagePath == "" {
		return tusdhandler.HTTPResponse{}, errors.New("tus upload has no storage path")
	}
	grant, err := s.uploadGrant(hook.Context, hook.HTTPRequest.Header.Get("Authorization"))
	if err != nil {
		s.discardUpload(hook, infoPath)
		s.logger.Warn("tus capability rejected at completion", "id", hook.Upload.ID, "err", err)
		return tusdhandler.HTTPResponse{}, toTusError(err)
	}
	if err := validateUploadMetadata(grant, hook.Upload.MetaData); err != nil {
		s.discardUpload(hook, infoPath)
		s.logger.Warn("tus metadata mismatch at completion", "id", hook.Upload.ID, "err", err)
		return tusdhandler.HTTPResponse{}, toTusError(err)
	}
	filename := hook.Upload.MetaData["filename"]
	if filename == "" {
		filename = hook.Upload.ID
	}
	options := ingest.Options{
		OriginalName: filename,
		Visibility:   store.Visibility(grant.Visibility),
	}
	if grant.Kind != "" {
		options.AllowedKinds = []store.MediaKind{store.MediaKind(grant.Kind)}
	}
	media, err := s.ingest.Ingest(hook.Context, storagePath, options)
	if err != nil {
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
	return tusdhandler.HTTPResponse{Header: tusdhandler.HTTPHeader{
		"X-Media-Asset-Id": media.ID,
		"X-Media-Kind":     string(media.Kind),
		"X-Media-Mime":     media.Mime,
		"X-Media-Ext":      media.Ext,
	}}, nil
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
