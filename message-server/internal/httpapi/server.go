// Package httpapi registers the message service's routes and translates
// errors into the {"error": code} JSON contract. Every response carries
// Cache-Control: no-store and is encoded through writeJSON from a named struct.
package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/ratelimit"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/worker"
)

const servicePrincipal = "service:api"

type Server struct {
	cfg       config.Config
	verifier  authcap.ServiceVerifier
	db        *store.Store
	settings  *settings.Store
	limiter   *ratelimit.Limiter
	counters  *metrics.Counters
	logger    *slog.Logger
	mux       *http.ServeMux
	started   time.Time
	now       func() time.Time
	gcPoll    time.Duration
	lifecycle sync.Mutex
	gcCancel  context.CancelFunc
	gcDone    chan struct{}
	worker    *worker.Worker
	fanout    *worker.FanoutWorker
}

func New(cfg config.Config, verifier authcap.ServiceVerifier) (*Server, error) {
	if verifier == nil {
		return nil, errors.New("capability verifier is required")
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	policy, err := settings.New(context.Background(), db, cfg.SettingsSeeds)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Server{
		cfg:      cfg,
		verifier: verifier,
		db:       db,
		settings: policy,
		limiter:  ratelimit.New(),
		counters: &metrics.Counters{},
		logger:   slog.New(slog.NewJSONHandler(io.Discard, nil)),
		mux:      http.NewServeMux(),
		started:  time.Now(),
		now:      time.Now,
		gcPoll:   time.Minute,
	}
	s.routes()
	return s, nil
}

func (s *Server) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.counters.Requests().Add(1)
		w.Header().Set("Cache-Control", "no-store")
		s.mux.ServeHTTP(w, r)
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
	s.mux.HandleFunc(api+"/messages", s.wrap(s.sendCapabilityMessage))
	s.mux.HandleFunc(api+"/inbox", s.wrap(s.inboxList))
	s.mux.HandleFunc(api+"/inbox/{id}", s.wrap(s.inboxItem))
	s.mux.HandleFunc(api+"/outbox", s.wrap(s.outboxList))
	s.mux.HandleFunc(api+"/outbox/{id}", s.wrap(s.outboxItem))
	s.mux.HandleFunc(api+"/addresses", s.wrap(s.addresses))
	s.mux.HandleFunc(api+"/addresses/confirm", s.wrap(s.confirmAddress))
	s.mux.HandleFunc(api+"/preferences", s.wrap(s.preferences))
	s.mux.HandleFunc(api+"/service/messages", s.wrap(s.sendServiceMessage))
	s.mux.HandleFunc(api+"/admin/stats", s.wrap(s.adminStats))
	s.mux.HandleFunc(api+"/admin/settings", s.wrap(s.adminSettings))
	s.mux.HandleFunc(api+"/admin/email/{job_id}/retry", s.wrap(s.adminRetryEmail))
	s.mux.HandleFunc(api+"/admin/fanout", s.wrap(s.adminFanoutList))
	s.mux.HandleFunc(api+"/admin/fanout/{message_id}/retry", s.wrap(s.adminRetryFanout))
	s.mux.HandleFunc(api+"/admin/maintenance/gc", s.wrap(s.adminGC))
	s.mux.HandleFunc(api+"/groups", s.wrap(s.groups))
	s.mux.HandleFunc(api+"/groups/{id}", s.wrap(s.groupItem))
	s.mux.HandleFunc(api+"/groups/{id}/members", s.wrap(s.groupMembers))
	s.mux.HandleFunc(api+"/groups/{id}/members/{auth_sub}", s.wrap(s.groupMemberItem))
	s.mux.HandleFunc(api+"/groups/{id}/messages", s.wrap(s.groupMessages))
	s.mux.HandleFunc(api+"/threads", s.wrap(s.createThreads))
	s.mux.HandleFunc(api+"/threads/{id}", s.wrap(s.threadItem))
	s.mux.HandleFunc(api+"/threads/{id}/messages", s.wrap(s.threadMessages))
	s.mux.HandleFunc(api+"/threads/{id}/participants", s.wrap(s.threadParticipants))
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
		// A resend cooldown is independent of the per-route fixed window;
		// drop the bucket headers already set by acquire.
		w.Header().Del("RateLimit-Limit")
		w.Header().Del("RateLimit-Remaining")
		w.Header().Del("RateLimit-Reset")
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
	case errors.Is(err, store.ErrGroupLabelTaken):
		s.writeJSON(w, http.StatusConflict, errorResponse{Error: "group_label_taken"})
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
	}
	s.logger.Error("request failed", "err", err, "method", r.Method, "path", r.URL.Path)
	s.writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal_error"})
}

func (s *Server) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Server) nowUnix() int64 { return s.nowTime().Unix() }

func secondsUntil(at, now time.Time) int {
	seconds := at.Sub(now).Seconds()
	if seconds <= 0 {
		return 0
	}
	return int(math.Ceil(seconds))
}

func setRateHeaders(header http.Header, result ratelimit.Result, now time.Time) {
	header.Set("RateLimit-Limit", strconv.Itoa(result.Limit))
	header.Set("RateLimit-Remaining", strconv.Itoa(result.Remaining))
	header.Set("RateLimit-Reset", strconv.Itoa(secondsUntil(result.ResetAt, now)))
}

func (s *Server) hitBucketed(w http.ResponseWriter, key string, limit int, now time.Time) (ratelimit.Result, bool) {
	window := time.Duration(s.settings.Get("rate_limit_window_seconds")) * time.Second
	maxEntries := s.settings.Get("rate_limit_max_entries")
	result := s.limiter.Hit(key, limit, window, maxEntries, now)
	return result, result.Allowed
}

func (s *Server) rateLimited(w http.ResponseWriter, result ratelimit.Result, now time.Time) error {
	setRateHeaders(w.Header(), result, now)
	retry := secondsUntil(result.ResetAt, now)
	if retry < 1 {
		retry = 1
	}
	return apierr.NewRetryAfter(http.StatusTooManyRequests, "rate_limited", retry)
}

// acquire applies one class bucket keyed by verified principal.
func (s *Server) acquire(w http.ResponseWriter, class, principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_" + class)
	result, allowed := s.hitBucketed(w, class+":"+principal, limit, now)
	if !allowed {
		return s.rateLimited(w, result, now)
	}
	setRateHeaders(w.Header(), result, now)
	return nil
}

// acquireSend applies the per-principal send bucket and the shared global send
// bucket. Successful responses advertise the per-principal bucket; a refusal
// advertises whichever bucket refused.
func (s *Server) acquireSend(w http.ResponseWriter, principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_send")
	result, allowed := s.hitBucketed(w, "send:"+principal, limit, now)
	if !allowed {
		return s.rateLimited(w, result, now)
	}
	globalLimit := s.settings.Get("rate_limit_send_global")
	globalResult, globalAllowed := s.hitBucketed(w, "send_global", globalLimit, now)
	if !globalAllowed {
		return s.rateLimited(w, globalResult, now)
	}
	setRateHeaders(w.Header(), result, now)
	return nil
}

// acquireGroupSend isolates groups/threads from direct sends with their own
// per-principal and shared global buckets.
func (s *Server) acquireGroupSend(w http.ResponseWriter, principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_group_send")
	result, allowed := s.hitBucketed(w, "group_send:"+principal, limit, now)
	if !allowed {
		return s.rateLimited(w, result, now)
	}
	globalLimit := s.settings.Get("rate_limit_group_send_global")
	globalResult, globalAllowed := s.hitBucketed(w, "group_send_global", globalLimit, now)
	if !globalAllowed {
		return s.rateLimited(w, globalResult, now)
	}
	setRateHeaders(w.Header(), result, now)
	return nil
}

func (s *Server) requireService(r *http.Request) error {
	return token.RequireAPIToken(r, s.cfg.APIToken)
}

const cursorVersion = 1

// cursorPayload is the opaque base64url JSON cursor envelope. Every route
// validates the version, discriminator, and expected key shape.
type cursorPayload struct {
	Version   int     `json:"v"`
	Route     string  `json:"route"`
	CreatedAt *int64  `json:"createdAt,omitempty"`
	ID        *string `json:"id,omitempty"`
	AuthSub   *string `json:"authSub,omitempty"`
	Mode      *string `json:"mode,omitempty"`
	MessageID *string `json:"messageId,omitempty"`
}

func encodeCursorPayload(payload cursorPayload) string {
	payload.Version = cursorVersion
	raw, _ := json.Marshal(payload)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursorPayload(route, raw string) (cursorPayload, error) {
	if raw == "" || len(raw) > 2048 {
		return cursorPayload{}, apierr.New(400, "invalid_cursor")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return cursorPayload{}, apierr.New(400, "invalid_cursor")
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	var payload cursorPayload
	if err := decoder.Decode(&payload); err != nil {
		return cursorPayload{}, apierr.New(400, "invalid_cursor")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return cursorPayload{}, apierr.New(400, "invalid_cursor")
	}
	if payload.Version != cursorVersion || payload.Route != route {
		return cursorPayload{}, apierr.New(400, "invalid_cursor")
	}
	return payload, nil
}

func encodeCreatedCursor(route string, cursor store.Cursor) string {
	return encodeCursorPayload(cursorPayload{
		Route: route, CreatedAt: &cursor.CreatedAt, ID: &cursor.ID,
	})
}

func decodeCreatedCursor(route, raw string) (*store.Cursor, error) {
	payload, err := decodeCursorPayload(route, raw)
	if err != nil {
		return nil, err
	}
	if payload.CreatedAt == nil || payload.ID == nil || payload.AuthSub != nil ||
		payload.Mode != nil || payload.MessageID != nil ||
		*payload.CreatedAt <= 0 || !visibleString(*payload.ID, 128) {
		return nil, apierr.New(400, "invalid_cursor")
	}
	return &store.Cursor{CreatedAt: *payload.CreatedAt, ID: *payload.ID}, nil
}

func encodeAuthSubCursor(route, authSub string) string {
	return encodeCursorPayload(cursorPayload{Route: route, AuthSub: &authSub})
}

func decodeAuthSubCursor(route, raw string) (string, error) {
	payload, err := decodeCursorPayload(route, raw)
	if err != nil {
		return "", err
	}
	if payload.AuthSub == nil || payload.CreatedAt != nil || payload.ID != nil ||
		payload.Mode != nil || payload.MessageID != nil ||
		!visibleString(*payload.AuthSub, 128) {
		return "", apierr.New(400, "invalid_cursor")
	}
	return *payload.AuthSub, nil
}

func encodeOutboxCursor(route, messageID string, pos store.OutboxCursorPosition) string {
	payload := cursorPayload{
		Route: route, MessageID: &messageID, Mode: &pos.Mode,
	}
	if pos.Mode == "auth_sub" {
		payload.AuthSub = &pos.AuthSub
	} else {
		payload.CreatedAt = &pos.CreatedAt
		payload.ID = &pos.ID
	}
	return encodeCursorPayload(payload)
}

func decodeOutboxCursor(route, messageID, raw string) (*store.OutboxCursorPosition, error) {
	if raw == "" {
		return nil, nil
	}
	payload, err := decodeCursorPayload(route, raw)
	if err != nil {
		return nil, err
	}
	if payload.MessageID == nil || *payload.MessageID != messageID ||
		payload.Mode == nil {
		return nil, apierr.New(400, "invalid_cursor")
	}
	switch *payload.Mode {
	case "auth_sub":
		if payload.AuthSub == nil || !visibleString(*payload.AuthSub, 128) ||
			payload.CreatedAt != nil || payload.ID != nil {
			return nil, apierr.New(400, "invalid_cursor")
		}
		return &store.OutboxCursorPosition{
			Mode: "auth_sub", AuthSub: *payload.AuthSub,
		}, nil
	case "created":
		if payload.CreatedAt == nil || payload.ID == nil ||
			*payload.CreatedAt <= 0 || !visibleString(*payload.ID, 128) ||
			payload.AuthSub != nil {
			return nil, apierr.New(400, "invalid_cursor")
		}
		return &store.OutboxCursorPosition{
			Mode: "created", CreatedAt: *payload.CreatedAt, ID: *payload.ID,
		}, nil
	default:
		return nil, apierr.New(400, "invalid_cursor")
	}
}

func encodeFanoutCursor(pos store.FanoutJobCursor) string {
	return encodeCursorPayload(cursorPayload{
		Route: "admin_fanout", CreatedAt: &pos.CreatedAt, MessageID: &pos.MessageID,
	})
}

func decodeFanoutCursor(raw string) (*store.FanoutJobCursor, error) {
	payload, err := decodeCursorPayload("admin_fanout", raw)
	if err != nil {
		return nil, err
	}
	if payload.CreatedAt == nil || payload.MessageID == nil ||
		*payload.CreatedAt <= 0 || !visibleString(*payload.MessageID, 128) ||
		payload.ID != nil || payload.AuthSub != nil || payload.Mode != nil {
		return nil, apierr.New(400, "invalid_cursor")
	}
	return &store.FanoutJobCursor{CreatedAt: *payload.CreatedAt, MessageID: *payload.MessageID}, nil
}

// RunGC executes one retention pass using the live settings. It is called by
// the admin route and the periodic maintenance loop.
func (s *Server) RunGC(ctx context.Context) (store.GcResult, error) {
	policy := store.GcPolicy{
		SoftDeleteRetentionDays:      s.settings.Get("soft_delete_retention_days"),
		DeliveryMaxAgeDays:           s.settings.Get("delivery_max_age_days"),
		TombstoneDays:                s.settings.Get("idempotency_tombstone_days"),
		EmailJobRetentionDays:        s.settings.Get("email_job_retention_days"),
		GroupMembershipRetentionDays: s.settings.Get("group_membership_retention_days"),
		FanoutFailedRetentionDays:    s.settings.Get("fanout_failed_retention_days"),
	}
	return s.db.RunGC(ctx, policy, s.nowUnix())
}

// StartMaintenance launches the periodic GC loop. A gc_interval_hours value of
// 0 skips periodic runs while leaving the admin GC route enabled.
func (s *Server) StartMaintenance(ctx context.Context) {
	s.lifecycle.Lock()
	if s.gcCancel != nil {
		s.lifecycle.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.gcCancel = cancel
	s.gcDone = done
	s.lifecycle.Unlock()
	go func() {
		defer close(done)
		poll := s.gcPoll
		if poll <= 0 {
			poll = time.Minute
		}
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		var lastRun time.Time
		for {
			interval := time.Duration(s.settings.Get("gc_interval_hours")) * time.Hour
			now := s.nowTime()
			if interval > 0 && (lastRun.IsZero() || now.Sub(lastRun) >= interval) {
				if _, err := s.RunGC(loopCtx); err != nil && !errors.Is(err, context.Canceled) {
					s.logger.Warn("periodic gc failed", "error", "gc_error")
				}
				lastRun = now
			}
			if interval <= 0 {
				lastRun = time.Time{}
			}
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (s *Server) ShutdownMaintenance(ctx context.Context) error {
	s.lifecycle.Lock()
	cancel := s.gcCancel
	done := s.gcDone
	s.gcCancel = nil
	s.gcDone = nil
	s.lifecycle.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StartWorkers launches the durable email worker with the given sender (nil
// when SMTP is not configured, in which case pending jobs become skipped).
func (s *Server) StartWorkers(ctx context.Context, sender email.Sender) {
	s.lifecycle.Lock()
	if s.worker != nil || s.fanout != nil {
		s.lifecycle.Unlock()
		return
	}
	w := worker.New(worker.Deps{
		DB:       s.db,
		Settings: s.settings,
		Sender:   sender,
		Logger:   s.logger,
		Now:      s.nowTime,
	})
	f := worker.NewFanout(worker.FanoutDeps{
		DB:           s.db,
		Settings:     s.settings,
		Logger:       s.logger,
		Now:          s.nowTime,
		EmailEnabled: sender != nil,
	})
	s.worker = w
	s.fanout = f
	s.lifecycle.Unlock()
	w.Start(ctx)
	f.Start(ctx)
}

func (s *Server) ShutdownWorkers(ctx context.Context) error {
	s.lifecycle.Lock()
	w := s.worker
	f := s.fanout
	s.lifecycle.Unlock()
	if w == nil && f == nil {
		return nil
	}
	var firstErr error
	if w != nil {
		if err := w.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if f != nil {
		if err := f.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		s.lifecycle.Lock()
		if s.worker == w {
			s.worker = nil
		}
		if s.fanout == f {
			s.fanout = nil
		}
		s.lifecycle.Unlock()
	}
	return firstErr
}

func (s *Server) CloseDB() error {
	return s.db.Close()
}
