// Package tus wires the tus 1.0 resumable-upload protocol to the media
// service: capability validation, durable session admission, concurrency and
// byte-rate limits, ingest on completion, and expiration of abandoned uploads.
package tus

import (
	"context"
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
	"sync"
	"time"

	tusdfilestore "github.com/tus/tusd/v2/pkg/filestore"
	tusdhandler "github.com/tus/tusd/v2/pkg/handler"
	"github.com/tus/tusd/v2/pkg/memorylocker"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/uploadguard"
)

const (
	basePath           = "/media/uploads"
	networkTimeout     = 60 * time.Second
	acquireLockTimeout = 60 * time.Second
	staleTusGrace      = 60 * time.Second
	sessionWriteGrace  = 5 * time.Second
)

type Service struct {
	cfg      config.Config
	db       *store.Store
	settings *settings.Store
	ingest   *ingest.Service
	counters *metrics.Counters
	guard    *uploadguard.Guard
	locker   *uploadguard.CompletionSafeLocker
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
	guard *uploadguard.Guard,
	verifier authcap.UploadVerifier,
	logger *slog.Logger,
) (*Service, error) {
	if verifier == nil {
		return nil, errors.New("capability verifier is required")
	}
	if guard == nil {
		return nil, errors.New("upload guard is required")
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
		guard:    guard,
		verifier: verifier,
		logger:   logger,
	}
	fileStore := tusdfilestore.New(cfg.TusDir)
	locker := uploadguard.NewCompletionSafeLocker(memorylocker.New())
	service.locker = locker

	composer := tusdhandler.NewStoreComposer()
	composer.UseCore(&sessionDataStore{DataStore: fileStore, service: service})
	composer.UseTerminater(fileStore)
	composer.UseLocker(locker)

	tusHandler, err := tusdhandler.NewUnroutedHandler(tusdhandler.Config{
		StoreComposer:             composer,
		BasePath:                  basePath,
		DisableDownload:           true,
		DisableConcatenation:      true,
		Cors:                      &tusdhandler.CorsConfig{Disable: true},
		PreUploadCreateCallback:   service.onUploadCreate,
		PreFinishResponseCallback: service.onUploadFinish,
		AcquireLockTimeout:        acquireLockTimeout,
		NetworkTimeout:            networkTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("create tus handler: %w", err)
	}
	service.handler = tusHandler
	return service, nil
}

// sessionDataStore CASes a just-created session to failed when the core store
// cannot create the tus resource after the create hook inserted the row.
type sessionDataStore struct {
	tusdhandler.DataStore
	service *Service
}

func (d *sessionDataStore) NewUpload(
	ctx context.Context,
	info tusdhandler.FileInfo,
) (tusdhandler.Upload, error) {
	upload, err := d.DataStore.NewUpload(ctx, info)
	if err != nil && info.ID != "" {
		d.service.failSessionAsync(ctx, info.ID)
	}
	return upload, err
}

func (s *Service) failSessionAsync(ctx context.Context, uploadID string) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionWriteGrace)
	defer cancel()
	if _, err := s.guard.FailSession(writeCtx, uploadID); err != nil {
		s.logger.Warn("tus failed-create session cleanup", "id", uploadID, "err", err)
	}
}

func (s *Service) writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	message := "internal_error"
	retryAfter := 0
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		status = apiErr.Status
		message = apiErr.Message
		retryAfter = apiErr.RetryAfter
	}
	if status == http.StatusServiceUnavailable && message == "upload_capacity_exhausted" {
		s.counters.Overloaded().Add(1)
	}
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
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

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(payload []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(payload)
}

type requestStateKey struct{}

type requestState struct {
	uploadID string
	grant    *authcap.UploadGrant
	isCreate bool
	paced    *uploadguard.PacedReader
}

func stateFromContext(ctx context.Context) *requestState {
	state, _ := ctx.Value(requestStateKey{}).(*requestState)
	return state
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
		s.serve(w, r, tusHandler)
	})
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request, tusHandler http.Handler) {
	pathID := strings.TrimPrefix(r.URL.Path, basePath+"/")
	if pathID == r.URL.Path {
		pathID = ""
	}
	isCreate := r.Method == http.MethodPost && pathID == ""
	uploadID := pathID
	if isCreate {
		generated, err := uploadguard.NewUploadID()
		if err != nil {
			s.writeError(w, err)
			return
		}
		uploadID = generated
	}

	var releaseOnce sync.Once
	releaseRequest := func() {}
	if uploadID != "" {
		release := s.guard.BeginRequest(uploadID)
		releaseRequest = func() { releaseOnce.Do(release) }
		defer releaseRequest()
	}

	grant, err := s.uploadGrant(r.Context(), r.Header.Get("Authorization"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	state := &requestState{uploadID: uploadID, grant: grant, isCreate: isCreate}

	if r.Method == http.MethodPost && strings.TrimSpace(r.Header.Get("Upload-Concat")) != "" {
		s.writeError(w, apierr.New(400, "concatenation_unsupported"))
		return
	}
	if isCreate {
		if err := s.validateCreateHeaders(r, grant); err != nil {
			s.writeError(w, err)
			return
		}
	} else if uploadID != "" {
		session, err := s.guard.LookupBoundSession(r.Context(), grant.JTI, uploadID)
		if err != nil {
			s.writeError(w, err)
			return
		}
		expired, err := s.guard.IsExpired(session)
		if err != nil {
			s.writeError(w, err)
			return
		}
		switch {
		case session.State == store.UploadExpired || (session.State == store.UploadActive && expired):
			// Release this request before asking for the exclusive cleanup
			// claim; the claim requires that no request remains in flight.
			releaseRequest()
			s.expireClaimed(r.Context(), uploadID)
			s.writeError(w, apierr.New(410, "upload_expired"))
			return
		case session.State.Terminal():
			s.writeError(w, apierr.New(404, "not_found"))
			return
		}
	}

	containsChunk := r.Method == http.MethodPost &&
		r.Header.Get("Content-Type") == "application/offset+octet-stream"
	if (isCreate && containsChunk) || (r.Method == http.MethodPatch && !isCreate) {
		releaseSlot, ok := s.guard.TryAcquireStream()
		if !ok {
			s.writeError(w, apierr.NewRetryAfter(503, "upload_capacity_exhausted", 1))
			return
		}
		paced := s.guard.Pace(r.Context(), r.Body, grant.Subject, releaseSlot, refreshDeadlines(w))
		state.paced = paced
		r.Body = paced
		defer paced.Finish()
	}

	if state.paced != nil {
		defer func() {
			delivered := state.paced.BytesRead()
			if delivered <= 0 {
				return
			}
			writeCtx, cancel := context.WithTimeout(
				context.WithoutCancel(r.Context()), sessionWriteGrace,
			)
			defer cancel()
			if err := s.guard.AddBytes(writeCtx, uploadID, delivered); err != nil {
				s.logger.Warn("tus bytes accounting failed", "id", uploadID, "err", err)
			}
		}()
	}

	ctx := context.WithValue(r.Context(), requestStateKey{}, state)
	r = r.WithContext(ctx)
	recorder := &statusWriter{ResponseWriter: w}
	tusHandler.ServeHTTP(&relativeLocationWriter{ResponseWriter: recorder}, r)

	if r.Method == http.MethodDelete && recorder.status == http.StatusNoContent {
		writeCtx, cancel := context.WithTimeout(
			context.WithoutCancel(r.Context()), sessionWriteGrace,
		)
		defer cancel()
		if _, err := s.guard.Transition(writeCtx, uploadID, store.UploadAborted); err != nil {
			s.logger.Warn("tus abort session transition failed", "id", uploadID, "err", err)
		}
	}
}

func (s *Service) validateCreateHeaders(r *http.Request, grant *authcap.UploadGrant) error {
	length, err := strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
	if err != nil || length <= 0 {
		return apierr.New(411, "upload_length_required")
	}
	if length > grant.MaxBytes || length > s.maxUploadBytes() {
		return apierr.New(413, "upload_too_large")
	}
	return nil
}

func refreshDeadlines(w http.ResponseWriter) func() {
	return func() {
		controller := http.NewResponseController(w)
		now := time.Now()
		_ = controller.SetReadDeadline(now.Add(networkTimeout))
		_ = controller.SetWriteDeadline(now.Add(2 * networkTimeout))
	}
}

func toTusError(err error) error {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		encoded, _ := json.Marshal(map[string]string{"error": apiErr.Message})
		header := tusdhandler.HTTPHeader{"Content-Type": "application/json; charset=utf-8"}
		if apiErr.RetryAfter > 0 {
			header["Retry-After"] = strconv.Itoa(apiErr.RetryAfter)
		}
		return tusdhandler.Error{
			ErrorCode: "ERR_MEDIA",
			Message:   apiErr.Message,
			HTTPResponse: tusdhandler.HTTPResponse{
				StatusCode: apiErr.Status,
				Body:       string(encoded),
				Header:     header,
			},
		}
	}
	return err
}

func (s *Service) emitAdmissionError(err error) error {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == http.StatusTooManyRequests &&
			apiErr.Message == "too_many_active_uploads":
			s.counters.RateLimited().Add(1)
		case apiErr.Status == http.StatusServiceUnavailable &&
			apiErr.Message == "upload_capacity_exhausted":
			s.counters.Overloaded().Add(1)
		}
	}
	return toTusError(err)
}

func (s *Service) onUploadCreate(
	hook tusdhandler.HookEvent,
) (tusdhandler.HTTPResponse, tusdhandler.FileInfoChanges, error) {
	state := stateFromContext(hook.Context)
	var grant *authcap.UploadGrant
	uploadID := ""
	if state != nil {
		grant = state.grant
		uploadID = state.uploadID
	}
	if grant == nil {
		verified, err := s.uploadGrant(hook.Context, hook.HTTPRequest.Header.Get("Authorization"))
		if err != nil {
			return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, toTusError(err)
		}
		grant = verified
	}
	if uploadID == "" {
		generated, err := uploadguard.NewUploadID()
		if err != nil {
			return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{}, err
		}
		uploadID = generated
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
	if _, err := s.guard.AdmitTus(
		hook.Context, uploadID, grant.JTI, grant.Subject, hook.Upload.Size,
	); err != nil {
		return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{},
			s.emitAdmissionError(err)
	}
	return tusdhandler.HTTPResponse{}, tusdhandler.FileInfoChanges{ID: uploadID}, nil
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

func (s *Service) failUpload(ctx context.Context, uploadID string) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionWriteGrace)
	defer cancel()
	if _, err := s.guard.FailSession(writeCtx, uploadID); err != nil {
		s.logger.Warn("tus failed-session cleanup", "id", uploadID, "err", err)
	}
}

func (s *Service) onUploadFinish(
	hook tusdhandler.HookEvent,
) (tusdhandler.HTTPResponse, error) {
	uploadID := hook.Upload.ID
	s.locker.MarkFinishing(uploadID)
	infoPath := filepath.Join(s.cfg.TusDir, uploadID+".info")

	storagePath := hook.Upload.Storage[tusdfilestore.StorageKeyPath]
	if storagePath == "" {
		s.failUpload(hook.Context, uploadID)
		return tusdhandler.HTTPResponse{}, errors.New("tus upload has no storage path")
	}
	state := stateFromContext(hook.Context)
	var grant *authcap.UploadGrant
	if state != nil {
		grant = state.grant
	}
	if grant == nil {
		verified, err := s.uploadGrant(hook.Context, hook.HTTPRequest.Header.Get("Authorization"))
		if err != nil {
			s.discardUpload(hook, infoPath)
			s.failUpload(hook.Context, uploadID)
			s.logger.Warn("tus capability rejected at completion", "id", uploadID, "err", err)
			return tusdhandler.HTTPResponse{}, toTusError(err)
		}
		grant = verified
	}
	if err := validateUploadMetadata(grant, hook.Upload.MetaData); err != nil {
		s.discardUpload(hook, infoPath)
		s.failUpload(hook.Context, uploadID)
		s.logger.Warn("tus metadata mismatch at completion", "id", uploadID, "err", err)
		return tusdhandler.HTTPResponse{}, toTusError(err)
	}
	filename := hook.Upload.MetaData["filename"]
	if filename == "" {
		filename = hook.Upload.ID
	}
	options := ingest.Options{
		OriginalName:    filename,
		Visibility:      store.Visibility(grant.Visibility),
		UploadSessionID: uploadID,
	}
	if grant.Kind != "" {
		options.AllowedKinds = []store.MediaKind{store.MediaKind(grant.Kind)}
	}
	media, err := s.ingest.Ingest(hook.Context, storagePath, options)
	if err != nil {
		s.failUpload(hook.Context, uploadID)
		if removeErr := os.Remove(infoPath); removeErr != nil && !os.IsNotExist(removeErr) {
			s.logger.Warn("tus failed-ingest cleanup", "id", uploadID, "err", removeErr)
		}
		s.logger.Warn("tus ingest failed", "id", uploadID, "err", err)
		if errors.Is(err, store.ErrUploadSessionNotActive) {
			return tusdhandler.HTTPResponse{}, toTusError(apierr.New(404, "not_found"))
		}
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

func (s *Service) expireClaimed(ctx context.Context, uploadID string) {
	claim, ok := s.guard.TryClaimExclusive(uploadID)
	if !ok {
		return
	}
	defer claim()
	session, err := s.db.GetUploadSession(ctx, uploadID)
	if err != nil {
		s.logger.Warn("upload expiry lookup failed", "id", uploadID, "err", err)
		return
	}
	if session != nil && session.State == store.UploadActive {
		if _, err := s.guard.Transition(ctx, uploadID, store.UploadExpired); err != nil {
			s.logger.Warn("upload expiry transition failed", "id", uploadID, "err", err)
		}
	}
	if _, err := s.removeUploadFiles(uploadID); err != nil {
		s.logger.Warn("upload expiry file cleanup failed", "id", uploadID, "err", err)
	}
}

func (s *Service) tusFilePath(uploadID, suffix string) string {
	return filepath.Join(s.cfg.TusDir, uploadID+suffix)
}

func (s *Service) safeTusPath(path string) bool {
	relative, err := filepath.Rel(s.cfg.TusDir, path)
	return err == nil && filepath.IsLocal(relative)
}

// removeUploadFiles removes the tus binary and .info metadata for uploadID.
// It is only called while the caller holds the upload's exclusive claim.
func (s *Service) removeUploadFiles(uploadID string) (bool, error) {
	infoPath := s.tusFilePath(uploadID, ".info")
	binaryPath := s.tusFilePath(uploadID, "")
	if data, err := os.ReadFile(infoPath); err == nil {
		var info tusdhandler.FileInfo
		if json.Unmarshal(data, &info) == nil {
			if custom := info.Storage[tusdfilestore.StorageKeyPath]; custom != "" && s.safeTusPath(custom) {
				binaryPath = custom
			}
		}
	}
	removed := false
	errs := []error{}
	for _, path := range []string{binaryPath, infoPath} {
		if err := os.Remove(path); err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("remove %s: %w", path, err))
			}
			continue
		}
		removed = true
	}
	return removed, errors.Join(errs...)
}

// ReconcileStartup fails internal service sessions left active by a previous
// process and active tus sessions whose .info file has been missing past the
// grace window. No request survives a restart, so the service rows can be
// failed immediately.
func (s *Service) ReconcileStartup(ctx context.Context) error {
	now := s.guard.Now()
	failed, err := s.db.ReconcileActiveServiceSessions(ctx, uploadguard.ServicePrincipal, now)
	if err != nil {
		return err
	}
	sessions, err := s.db.ListActiveUploadSessions(ctx)
	if err != nil {
		return err
	}
	reconciled := 0
	errs := []error{}
	for _, session := range sessions {
		if session.Principal == uploadguard.ServicePrincipal {
			continue
		}
		infoPath := s.tusFilePath(session.UploadID, ".info")
		if _, statErr := os.Stat(infoPath); statErr == nil || !os.IsNotExist(statErr) {
			continue
		}
		created, err := session.CreatedTime()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if now.Sub(created) <= staleTusGrace {
			continue
		}
		changed, err := s.guard.FailSession(ctx, session.UploadID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if changed {
			reconciled++
		}
	}
	if failed > 0 || reconciled > 0 {
		s.logger.Info("upload startup reconciliation",
			"failedServiceSessions", failed, "failedTusSessions", reconciled)
	}
	return errors.Join(errs...)
}

// SweepUploads expires abandoned sessions, reconciles missing tus metadata,
// and removes terminal/expired upload files. Every transition or unlink runs
// under the per-upload exclusive claim, so an in-flight request is never
// expired or deleted underneath.
func (s *Service) SweepUploads(ctx context.Context) (int, error) {
	removed := 0
	errs := []error{}

	active, err := s.db.ListActiveUploadSessions(ctx)
	if err != nil {
		return 0, err
	}
	for _, listed := range active {
		claim, ok := s.guard.TryClaimExclusive(listed.UploadID)
		if !ok {
			continue
		}
		session, err := s.db.GetUploadSession(ctx, listed.UploadID)
		if err != nil {
			errs = append(errs, err)
			claim()
			continue
		}
		if session == nil || session.State != store.UploadActive {
			claim()
			continue
		}
		expired, err := s.guard.IsExpired(session)
		if err != nil {
			errs = append(errs, err)
			claim()
			continue
		}
		if expired {
			changed, err := s.guard.Transition(ctx, session.UploadID, store.UploadExpired)
			if err != nil {
				errs = append(errs, err)
				claim()
				continue
			}
			fileRemoved, removeErr := s.removeUploadFiles(session.UploadID)
			if removeErr != nil {
				errs = append(errs, removeErr)
			}
			if changed || fileRemoved {
				removed++
			}
			claim()
			continue
		}
		if session.GrantJTI != nil {
			infoPath := s.tusFilePath(session.UploadID, ".info")
			if _, statErr := os.Stat(infoPath); os.IsNotExist(statErr) {
				created, err := session.CreatedTime()
				if err != nil {
					errs = append(errs, err)
				} else if s.guard.Now().Sub(created) > staleTusGrace {
					if _, err := s.guard.FailSession(ctx, session.UploadID); err != nil {
						errs = append(errs, err)
					}
				}
			}
		}
		claim()
	}

	terminal, err := s.db.ListTerminalUploadSessions(ctx)
	if err != nil {
		return removed, errors.Join(append(errs, err)...)
	}
	for _, session := range terminal {
		claim, ok := s.guard.TryClaimExclusive(session.UploadID)
		if !ok {
			continue
		}
		fileRemoved, removeErr := s.removeUploadFiles(session.UploadID)
		if removeErr != nil {
			errs = append(errs, removeErr)
		}
		if fileRemoved {
			removed++
		}
		claim()
	}

	entries, err := os.ReadDir(s.cfg.TusDir)
	if err != nil {
		return removed, errors.Join(append(errs, err)...)
	}
	cutoff := s.guard.Now().Add(-s.guard.Expiration())
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".info") {
			continue
		}
		uploadID := entry.Name()
		session, err := s.db.GetUploadSession(ctx, uploadID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if session != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %s: %w", uploadID, err))
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		claim, ok := s.guard.TryClaimExclusive(uploadID)
		if !ok {
			continue
		}
		path := filepath.Join(s.cfg.TusDir, uploadID)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove %s: %w", path, err))
			claim()
			continue
		}
		removed++
		claim()
	}
	return removed, errors.Join(errs...)
}
