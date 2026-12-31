// Package httpapi registers the message service's routes and translates
// errors into the {"error": code} JSON contract. Every response carries
// Cache-Control: no-store and is encoded through writeJSON from a named struct.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/worker"
)

const servicePrincipal = "service:api"

type Server struct {
	cfg          config.Config
	verifier     authcap.ServiceVerifier
	db           *store.Store
	settings     *settings.Store
	counters     *metrics.Counters
	logger       *slog.Logger
	mux          *http.ServeMux
	started      time.Time
	now          func() time.Time
	cursors      *cursor.Codec
	gcPoll       time.Duration
	gcMaxBatches int
	gc           *gcCoordinator
	lifecycle    sync.Mutex
	worker       *worker.Worker
	fanout       *worker.FanoutWorker
	draining     atomic.Bool
}

func New(cfg config.Config, verifier authcap.ServiceVerifier) (*Server, error) {
	if verifier == nil {
		return nil, errors.New("capability verifier is required")
	}
	if strings.TrimSpace(cfg.APIToken) == "" {
		return nil, errors.New("MESSAGE_API_TOKEN is required for service authentication")
	}
	key, err := cursor.DeriveKey(cfg.CursorKey)
	if err != nil {
		return nil, fmt.Errorf("MESSAGE_CURSOR_KEY is required for cursor sealing: %w", err)
	}
	codec, err := cursor.New(key)
	if err != nil {
		return nil, fmt.Errorf("cursor codec: %w", err)
	}
	db, err := store.Open(context.Background(), store.Options{
		DatabaseURL:       cfg.DatabaseURL,
		MaxOpenConns:      cfg.DatabaseMaxOpenConns,
		MaxIdleConns:      cfg.DatabaseMaxIdleConns,
		LockMaxConns:      cfg.DatabaseLockMaxConns,
		ConnMaxLifetime:   cfg.DatabaseConnMaxLifetime,
		ConnMaxIdleTime:   cfg.DatabaseConnMaxIdleTime,
		HealthCheckPeriod: cfg.DatabaseHealthCheckPeriod,
	})
	if err != nil {
		return nil, err
	}
	policy, err := settings.NewWithOptions(context.Background(), db, cfg.SettingsSeeds, settings.Options{})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	policy.StartListener(context.Background())
	s := &Server{
		cfg:          cfg,
		verifier:     verifier,
		db:           db,
		settings:     policy,
		counters:     &metrics.Counters{},
		logger:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		mux:          http.NewServeMux(),
		started:      time.Now(),
		now:          time.Now,
		cursors:      codec,
		gcPoll:       defaultGcPoll,
		gcMaxBatches: defaultGcMaxBatches,
	}
	s.gc = newGcCoordinator(s)
	reconciled, err := db.ReconcileGcRun(context.Background(), s.nowUnix())
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("gc run reconciliation: %w", err)
	}
	if reconciled != nil {
		s.counters.GcInterrupted().Add(1)
	}
	s.routes()
	return s, nil
}

// BeginDrain flips readiness to 503 while in-flight requests drain.
func (s *Server) BeginDrain() { s.draining.Store(true) }

func (s *Server) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

type responseStatusWriter struct {
	http.ResponseWriter
	counters    *metrics.Counters
	wroteHeader bool
	status      int
}

func (w *responseStatusWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	if status >= http.StatusInternalServerError && w.counters != nil {
		w.counters.HTTPServerErrors().Add(1)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseStatusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *responseStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.counters.Requests().Add(1)
		w.Header().Set("Cache-Control", "no-store")
		if s.draining.Load() && (r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/message/api/")) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"shutting_down"}`))
			return
		}
		sw := &responseStatusWriter{ResponseWriter: w, counters: s.counters}
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("request failed", "code", "panic", "method", r.Method, "path", r.URL.Path)
				if !sw.wroteHeader {
					sw.Header().Set("Content-Type", "application/json; charset=utf-8")
					sw.Header().Set("Cache-Control", "no-store")
					sw.WriteHeader(http.StatusInternalServerError)
					_, _ = sw.Write([]byte(`{"error":"internal_error"}`))
				}
			}
		}()
		s.mux.ServeHTTP(sw, r)
	})
}

type handlerFunc func(http.ResponseWriter, *http.Request) error

func (s *Server) wrap(fn handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			s.writeError(w, r, err)
		}
	}
}

func (s *Server) routes() {
	api := "/message/api/v1"
	s.mux.HandleFunc("/healthz", s.wrap(s.health))
	s.mux.HandleFunc(api+"/capability-contract", s.wrap(s.contract))
	s.mux.HandleFunc(api+"/inbox", s.wrap(s.inboxList))
	s.mux.HandleFunc(api+"/inbox/{id}", s.wrap(s.inboxItem))
	s.mux.HandleFunc(api+"/outbox", s.wrap(s.outboxList))
	s.mux.HandleFunc(api+"/outbox/{id}", s.wrap(s.outboxItem))
	s.mux.HandleFunc(api+"/outbox/{id}/fanout/retry", s.wrap(s.senderRetryFanout))
	s.mux.HandleFunc(api+"/addresses", s.wrap(s.addresses))
	s.mux.HandleFunc(api+"/addresses/confirm", s.wrap(s.confirmAddress))
	s.mux.HandleFunc(api+"/preferences", s.wrap(s.preferences))
	s.mux.HandleFunc(api+"/service/messages", s.wrap(s.sendServiceMessage))
	s.mux.HandleFunc(api+"/moderation/status", s.wrap(s.moderationStatus))
	s.mux.HandleFunc(api+"/moderation/warnings/{id}/acknowledge", s.wrap(s.moderationAcknowledgeWarning))
	s.mux.HandleFunc(api+"/direct-groups", s.wrap(s.createDirectGroup))
	s.mux.HandleFunc(api+"/admin/stats", s.wrap(s.adminStats))
	s.mux.HandleFunc(api+"/admin/settings", s.wrap(s.adminSettings))
	s.mux.HandleFunc(api+"/admin/email", s.wrap(s.adminEmailJobs))
	s.mux.HandleFunc(api+"/admin/email/{job_id}/retry", s.wrap(s.adminRetryEmail))
	s.mux.HandleFunc(api+"/admin/fanout", s.wrap(s.adminFanoutList))
	s.mux.HandleFunc(api+"/admin/maintenance/gc", s.wrap(s.adminGC))
	s.mux.HandleFunc(api+"/admin/moderation/lexicon", s.wrap(s.adminModerationLexicon))
	s.mux.HandleFunc(api+"/admin/moderation/events", s.wrap(s.adminModerationEvents))
	s.mux.HandleFunc(api+"/admin/moderation/users/summaries", s.wrap(s.adminModerationSummaries))
	s.mux.HandleFunc(api+"/admin/moderation/directory", s.wrap(s.adminModerationDirectory))
	s.mux.HandleFunc(api+"/admin/moderation/users/{auth_sub}", s.wrap(s.adminModerationUser))
	s.mux.HandleFunc(api+"/admin/moderation/users/{auth_sub}/warnings", s.wrap(s.adminModerationCreateWarning))
	s.mux.HandleFunc(api+"/admin/moderation/users/{auth_sub}/warnings/{warning_id}/revoke", s.wrap(s.adminModerationRevokeWarning))
	s.mux.HandleFunc(api+"/admin/moderation/users/{auth_sub}/ban", s.wrap(s.adminModerationBan))
	s.mux.HandleFunc(api+"/admin/moderation/users/{auth_sub}/unban", s.wrap(s.adminModerationUnban))
	s.mux.HandleFunc(api+"/groups", s.wrap(s.groups))
	s.mux.HandleFunc(api+"/groups/{id}", s.wrap(s.groupItem))
	s.mux.HandleFunc(api+"/groups/{id}/members", s.wrap(s.groupMembers))
	s.mux.HandleFunc(api+"/groups/{id}/members/{auth_sub}", s.wrap(s.groupMemberItem))
	s.mux.HandleFunc(api+"/groups/{id}/messages", s.wrap(s.groupMessages))
	s.mux.HandleFunc(api+"/threads", s.wrap(s.createThreads))
	s.mux.HandleFunc(api+"/threads/{id}", s.wrap(s.threadItem))
	s.mux.HandleFunc(api+"/threads/{id}/messages", s.wrap(s.threadMessages))
	s.mux.HandleFunc(api+"/threads/{id}/participants", s.wrap(s.threadParticipants))
	s.mux.HandleFunc(api+"/audiences", s.wrap(s.audiences))
	s.mux.HandleFunc(api+"/audiences/{id}", s.wrap(s.audienceItem))
	s.mux.HandleFunc(api+"/audiences/{id}/entries", s.wrap(s.audienceEntries))
	s.mux.HandleFunc(api+"/audiences/{id}/seal", s.wrap(s.audienceSeal))
	s.mux.HandleFunc(api+"/audiences/{id}/messages", s.wrap(s.audienceMessages))
	s.mux.HandleFunc("/", s.wrap(func(w http.ResponseWriter, r *http.Request) error {
		return apierr.New(404, "not_found")
	}))
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	header := w.Header()
	header.Set("Content-Type", "application/json; charset=utf-8")
	header.Set("Cache-Control", "no-store")
	if payload == nil {
		w.WriteHeader(status)
		return
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		s.logger.Error("encode response failed", "err", err, "status", status)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal_error"}`))
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		if apiErr.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(apiErr.RetryAfter))
		}
		if apiErr.Status == http.StatusTooManyRequests {
			s.counters.RateLimited().Add(1)
		}
		s.writeJSON(w, apiErr.Status, errorResponse{Error: apiErr.Message})
		return
	}
	var cooldown *store.CooldownError
	if errors.As(err, &cooldown) {
		s.counters.RateLimited().Add(1)
		retry := cooldown.RetryAfter
		if retry < 1 {
			retry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		s.writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "rate_limited"})
		return
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		s.writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{Error: "payload_too_large"})
		return
	}
	switch {
	case errors.Is(err, store.ErrIdempotencyConflict):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "idempotency_conflict"})
		return
	case errors.Is(err, store.ErrIdempotencyExpired):
		s.writeJSON(w, http.StatusGone, errorResponse{Error: "idempotency_expired"})
		return
	case errors.Is(err, store.ErrNotFound):
		s.writeJSON(w, http.StatusNotFound, errorResponse{Error: "not_found"})
		return
	case errors.Is(err, store.ErrInvalidState):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "invalid_state"})
		return
	case errors.Is(err, store.ErrInvalidEmailState):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "invalid_email_state"})
		return
	case errors.Is(err, store.ErrInvalidVerification):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_verification"})
		return
	case errors.Is(err, store.ErrInvalidRequest):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_request"})
		return
	case errors.Is(err, store.ErrInvalidCursor):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_cursor"})
		return
	case errors.Is(err, store.ErrCapabilityScope):
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "capability_scope"})
		return
	case errors.Is(err, store.ErrInvalidContentEnvelope):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_content_envelope"})
		return
	case errors.Is(err, store.ErrInvalidNotificationPath):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_notification_path"})
		return
	case errors.Is(err, store.ErrContentProtectionUnsupported):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "content_protection_unsupported"})
		return
	case errors.Is(err, store.ErrContentProtectionMismatch):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "content_protection_mismatch"})
		return
	case errors.Is(err, store.ErrGroupMembersImmutable):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "group_members_immutable"})
		return
	case errors.Is(err, store.ErrGroupDirectoryForbidden):
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "group_directory_forbidden"})
		return
	case errors.Is(err, store.ErrGroupOwnerRequired):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "group_owner_required"})
		return
	case errors.Is(err, store.ErrGroupMemberLimit):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "group_member_limit"})
		return
	case errors.Is(err, store.ErrGroupPostForbidden):
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "group_post_forbidden"})
		return
	case errors.Is(err, store.ErrRecipientNotMember):
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "recipient_not_member"})
		return
	case errors.Is(err, store.ErrRecipientLimit):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "recipient_limit"})
		return
	case errors.Is(err, store.ErrNoRecipients):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "no_recipients"})
		return
	case errors.Is(err, store.ErrThreadExists):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "thread_exists"})
		return
	case errors.Is(err, store.ErrThreadParticipantLimit):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "thread_participant_limit"})
		return
	case errors.Is(err, store.ErrFanoutNotRetryable):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "fanout_not_retryable"})
		return
	case errors.Is(err, store.ErrFanoutBacklogFull):
		s.writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "fanout_backlog_full"})
		return
	case errors.Is(err, store.ErrFanoutCapacityExhausted):
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "fanout_capacity_exhausted"})
		return
	case errors.Is(err, store.ErrAudienceLimit):
		s.writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "audience_limit"})
		return
	case errors.Is(err, store.ErrContentBlocked):
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "content_blocked"})
		return
	case errors.Is(err, store.ErrMessagingBanned):
		s.writeJSON(w, http.StatusForbidden, errorResponse{Error: "messaging_banned"})
		return
	case errors.Is(err, store.ErrInvalidLexicon):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_lexicon"})
		return
	case errors.Is(err, store.ErrLexiconConflict):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "lexicon_conflict"})
		return
	case errors.Is(err, store.ErrInvalidReason):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_reason"})
		return
	case errors.Is(err, store.ErrInvalidDuration):
		s.writeJSON(w, http.StatusBadRequest, errorResponse{Error: "invalid_duration"})
		return
	case errors.Is(err, store.ErrWarningNotActive):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "warning_not_active"})
		return
	case errors.Is(err, store.ErrUserNotBanned):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "user_not_banned"})
		return
	}
	s.logger.Error("request failed", "err", err, "method", r.Method, "path", r.URL.Path)
	s.writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal_error"})
}
