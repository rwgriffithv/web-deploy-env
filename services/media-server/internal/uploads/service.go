// Package uploads implements the first-party offset-addressed chunk upload
// protocol. It owns only HTTP parsing/validation, capability/idempotency
// prechecks, stream pacing, completion-job dispatch, and protocol response
// mapping; durable state transitions live in internal/store.
package uploads

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/token"
)

const (
	// ServicePrincipal is the fixed internal service upload principal.
	ServicePrincipal = "service:management"
	serviceIssuer    = "service"
	// UploadRoutePrefix is the mounted upload protocol prefix.
	UploadRoutePrefix = "/media/uploads"
)

var (
	uploadIDPattern    = regexp.MustCompile(`^[a-f0-9]{32}$`)
	idempotencyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)
	chunkHashPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Service owns the upload HTTP protocol and the asynchronous finish workers.
type Service struct {
	cfg      config.Config
	db       *store.Store
	storage  *storage.FileStorage
	settings *settings.Store
	ingest   *ingest.Service
	counters *metrics.Counters
	verifier authcap.UploadVerifier
	logger   *slog.Logger

	streamsInUse atomic.Int64
	finishActive atomic.Int64
	wake         chan struct{}

	finishMu      sync.Mutex
	finishCancel  context.CancelFunc
	finishWG      sync.WaitGroup
	finishStarted bool
	inFlightMu    sync.Mutex
	inFlight      map[string]bool
}

// New constructs the upload service and starts its finish worker loop.
func New(
	cfg config.Config,
	db *store.Store,
	fileStorage *storage.FileStorage,
	policy *settings.Store,
	ingestService *ingest.Service,
	counters *metrics.Counters,
	verifier authcap.UploadVerifier,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(discardWriter{}, nil))
	}
	service := &Service{
		cfg:      cfg,
		db:       db,
		storage:  fileStorage,
		settings: policy,
		ingest:   ingestService,
		counters: counters,
		verifier: verifier,
		logger:   logger,
		wake:     make(chan struct{}, 1),
		inFlight: map[string]bool{},
	}
	service.startFinishWorkers()
	return service
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// Start is retained for callers that want explicit lifecycle control; New
// already starts the finish workers.
// SetLogger attaches the process logger after construction.
func (s *Service) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

func (s *Service) Start() { s.startFinishWorkers() }

// Stop cancels finish workers and waits for them to exit.
func (s *Service) Stop() {
	s.finishMu.Lock()
	cancel := s.finishCancel
	s.finishCancel = nil
	s.finishStarted = false
	s.finishMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.finishWG.Wait()
}

func (s *Service) startFinishWorkers() {
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	if s.finishStarted {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.finishCancel = cancel
	s.finishStarted = true
	s.finishWG.Add(1)
	go s.finishLoop(ctx)
}

type authInfo struct {
	Principal           string
	Issuer              string
	Subject             string
	IdempotencyKey      string
	IsService           bool
	MaxBytes            int64
	Visibility          string
	Kind                string
	CapabilityExpiresAt time.Time
}

func (s *Service) maxUploadBytes() int64 {
	return int64(s.settings.Get("max_upload_mb")) * 1024 * 1024
}

// authenticate accepts either a verified media_upload capability (Upload
// scheme) or the internal management service token (Bearer scheme).
func (s *Service) authenticate(r *http.Request) (*authInfo, error) {
	header := r.Header.Get("Authorization")
	trimmed := strings.TrimSpace(header)
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "upload "):
		raw, err := authcap.UploadCapabilityFromHeader(r.Header)
		if err != nil {
			return nil, mapAuthError(err)
		}
		grant, err := s.verifier.VerifyUpload(r.Context(), raw)
		if err != nil {
			return nil, mapAuthError(err)
		}
		maxBytes := grant.MaxBytes
		if limit := s.maxUploadBytes(); limit > 0 && limit < maxBytes {
			maxBytes = limit
		}
		return &authInfo{
			Principal:           grant.Subject,
			Issuer:              grant.Issuer,
			Subject:             grant.Subject,
			IdempotencyKey:      grant.JTI,
			MaxBytes:            maxBytes,
			Visibility:          grant.Visibility,
			Kind:                grant.Kind,
			CapabilityExpiresAt: time.Unix(grant.ExpiresAt, 0).UTC(),
		}, nil
	case strings.HasPrefix(lower, "bearer "):
		if err := token.RequireAPIToken(r, s.cfg.APIToken); err != nil {
			var apiErr *apierr.Error
			if errors.As(err, &apiErr) {
				if apiErr.Status == http.StatusUnauthorized {
					return nil, apierr.New(401, "capability_invalid")
				}
				return nil, apiErr
			}
			return nil, apierr.New(401, "capability_invalid")
		}
		return &authInfo{
			Principal: ServicePrincipal,
			Issuer:    serviceIssuer,
			Subject:   ServicePrincipal,
			IsService: true,
			MaxBytes:  s.maxUploadBytes(),
		}, nil
	default:
		return nil, apierr.New(401, "capability_invalid")
	}
}

func mapAuthError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, authcap.ErrUnavailable) {
		return authcap.ErrUnavailable
	}
	if errors.Is(err, authcap.ErrExpired) {
		return apierr.New(401, "capability_expired")
	}
	if errors.Is(err, authcap.ErrRequired) || errors.Is(err, authcap.ErrInvalid) {
		return apierr.New(401, "capability_invalid")
	}
	return apierr.New(401, "capability_invalid")
}

func (s *Service) bindingMatches(session *store.UploadSession, auth *authInfo) bool {
	if session == nil || auth == nil {
		return false
	}
	if session.Principal != auth.Principal ||
		session.CapabilityIssuer != auth.Issuer ||
		session.CapabilitySubject != auth.Subject {
		return false
	}
	if !auth.IsService && session.IdempotencyKey != auth.IdempotencyKey {
		return false
	}
	if auth.IsService && session.Principal != ServicePrincipal {
		return false
	}
	return true
}

func newUploadID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func randomToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func normalizeFilename(raw string) (string, error) {
	if strings.ContainsAny(raw, "/\\") {
		return "", apierr.New(400, "validation_error")
	}
	value := norm.NFC.String(raw)
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	if value == "" || len([]rune(value)) > 255 {
		return "", apierr.New(400, "validation_error")
	}
	return value, nil
}

func (s *Service) loadBoundSession(ctx context.Context, auth *authInfo, uploadID string) (*store.UploadSession, error) {
	session, err := s.db.GetUploadSession(ctx, uploadID)
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, apierr.New(404, "upload_not_found")
	}
	if !s.bindingMatches(session, auth) {
		return nil, apierr.New(403, "binding_mismatch")
	}
	return session, nil
}

func (s *Service) mapStoreError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		return apiErr
	}
	var terminal *store.UploadTerminalError
	if errors.As(err, &terminal) {
		return &stateError{status: http.StatusConflict, message: "upload_terminal", state: string(terminal.State)}
	}
	var incomplete *store.UploadIncompleteError
	if errors.As(err, &incomplete) {
		return &incompleteError{offset: incomplete.Offset}
	}
	var limit *store.ActiveUploadLimitError
	if errors.As(err, &limit) {
		retry := limit.RetryAfterSeconds
		if retry < 1 {
			retry = 1
		}
		if retry > 300 {
			retry = 300
		}
		if limit.Scope == "principal" {
			return apierr.NewRetryAfter(429, "rate_limited", retry)
		}
		return apierr.NewRetryAfter(503, "storage_unavailable", retry)
	}
	switch {
	case errors.Is(err, store.ErrUploadClaimMismatch):
		return apierr.New(409, "upload_claim_mismatch")
	case errors.Is(err, store.ErrCapabilityTTLTooShort):
		return apierr.New(401, "capability_ttl_too_short")
	case errors.Is(err, store.ErrStorageQuotaExceeded):
		return apierr.NewRetryAfter(507, "storage_full", 1)
	case errors.Is(err, store.ErrUploadExpired):
		return apierr.New(409, "upload_expired")
	case errors.Is(err, store.ErrUploadFinishing):
		return apierr.New(409, "upload_finishing")
	case errors.Is(err, store.ErrUploadSessionNotActive):
		return apierr.New(409, "upload_terminal")
	case errors.Is(err, store.ErrUploadLeaseLost):
		return apierr.NewRetryAfter(503, "lock_busy", 1)
	case errors.Is(err, store.ErrFinishBudgetExceeded):
		return apierr.New(409, "upload_terminal")
	case errors.Is(err, store.ErrLockTimeout), errors.Is(err, store.ErrLockBusy),
		errors.Is(err, store.ErrLockExhausted), errors.Is(err, store.ErrEvictionUnavailable):
		return apierr.NewRetryAfter(503, "lock_busy", 1)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return apierr.NewRetryAfter(503, "storage_unavailable", 1)
	case errors.Is(err, store.ErrPendingPublicationConflict):
		return apierr.NewRetryAfter(503, "storage_unavailable", 1)
	}
	return err
}

func (s *Service) tryAcquireStream() (func(), bool) {
	limit := int64(s.settings.Get("upload_stream_concurrency"))
	if limit < 1 {
		limit = 1
	}
	for {
		current := s.streamsInUse.Load()
		if current >= limit {
			return nil, false
		}
		if s.streamsInUse.CompareAndSwap(current, current+1) {
			var once sync.Once
			return func() { once.Do(func() { s.streamsInUse.Add(-1) }) }, true
		}
	}
}
