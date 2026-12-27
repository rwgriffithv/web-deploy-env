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
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rwgriffithv/web-deploy-env/go-authkit/ratelimit"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/metrics"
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
	cursors   *cursor.Codec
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
		cursors:  codec,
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

func (s *Server) hitBucketed(key string, limit int, now time.Time) (ratelimit.Result, bool) {
	window := time.Duration(s.settings.Get("rate_limit_window_seconds")) * time.Second
	maxEntries := s.settings.Get("rate_limit_max_entries")
	result := s.limiter.Hit(key, limit, window, maxEntries, now)
	return result, result.Allowed
}

func (s *Server) rateLimited(result ratelimit.Result, now time.Time) error {
	retry := secondsUntil(result.ResetAt, now)
	if retry < 1 {
		retry = 1
	}
	return apierr.NewRetryAfter(http.StatusTooManyRequests, "rate_limited", retry)
}

// acquire applies one class bucket keyed by verified principal.
func (s *Server) acquire(class, principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_" + class)
	result, allowed := s.hitBucketed(class+":"+principal, limit, now)
	if !allowed {
		return s.rateLimited(result, now)
	}
	return nil
}

// acquireSend applies the per-principal send bucket and the shared global send
// bucket.
func (s *Server) acquireSend(principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_send")
	result, allowed := s.hitBucketed("send:"+principal, limit, now)
	if !allowed {
		return s.rateLimited(result, now)
	}
	globalLimit := s.settings.Get("rate_limit_send_global")
	globalResult, globalAllowed := s.hitBucketed("send_global", globalLimit, now)
	if !globalAllowed {
		return s.rateLimited(globalResult, now)
	}
	return nil
}

// acquireGroupSend isolates groups/threads from direct sends with their own
// per-principal and shared global buckets.
func (s *Server) acquireGroupSend(principal string) error {
	now := s.nowTime()
	limit := s.settings.Get("rate_limit_group_send")
	result, allowed := s.hitBucketed("group_send:"+principal, limit, now)
	if !allowed {
		return s.rateLimited(result, now)
	}
	globalLimit := s.settings.Get("rate_limit_group_send_global")
	globalResult, globalAllowed := s.hitBucketed("group_send_global", globalLimit, now)
	if !globalAllowed {
		return s.rateLimited(globalResult, now)
	}
	return nil
}

func (s *Server) requireService(r *http.Request) error {
	return token.RequireAPIToken(r, s.cfg.APIToken)
}

func mapCursorDecodeError(err error) error {
	if errors.Is(err, cursor.ErrInvalid) {
		return apierr.New(400, "invalid_cursor")
	}
	return err
}

func (s *Server) encodeCreatedCursor(route string, position store.Cursor) (string, error) {
	return s.cursors.SealCreated(route, cursor.CreatedPosition{
		CreatedAt: position.CreatedAt,
		ID:        position.ID,
	})
}

func (s *Server) decodeCreatedCursor(route, raw string) (*store.Cursor, error) {
	position, err := s.cursors.OpenCreated(route, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.Cursor{CreatedAt: position.CreatedAt, ID: position.ID}, nil
}

func (s *Server) encodeInboxCursor(seq int64) (string, error) {
	return s.cursors.SealInbox(seq)
}

func (s *Server) decodeInboxCursor(raw string) (*store.SeqCursor, error) {
	seq, err := s.cursors.OpenInbox(raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.SeqCursor{Seq: seq}, nil
}

func (s *Server) encodeSeqCursor(route string, seq int64) (string, error) {
	return s.cursors.SealSeq(route, seq)
}

func (s *Server) decodeSeqCursor(route, raw string) (*store.SeqCursor, error) {
	seq, err := s.cursors.OpenSeq(route, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.SeqCursor{Seq: seq}, nil
}

func (s *Server) encodeAuthSubCursor(route, authSub string) (string, error) {
	return s.cursors.SealAuthSub(route, authSub)
}

func (s *Server) decodeAuthSubCursor(route, raw string) (string, error) {
	authSub, err := s.cursors.OpenAuthSub(route, raw)
	if err != nil {
		return "", mapCursorDecodeError(err)
	}
	return authSub, nil
}

func (s *Server) encodeOutboxCursor(route, messageID string, pos store.OutboxCursorPosition) (string, error) {
	return s.cursors.SealOutbox(route, messageID, pos.Seq)
}

func (s *Server) decodeOutboxCursor(route, messageID, raw string) (*store.OutboxCursorPosition, error) {
	if raw == "" {
		return nil, nil
	}
	seq, err := s.cursors.OpenOutbox(route, messageID, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.OutboxCursorPosition{Seq: seq}, nil
}

func (s *Server) encodeFanoutCursor(pos store.FanoutJobCursor) (string, error) {
	return s.cursors.SealCreated(cursor.RouteAdminFanout, cursor.CreatedPosition{
		CreatedAt: pos.CreatedAt,
		ID:        pos.MessageID,
	})
}

func (s *Server) decodeFanoutCursor(raw string) (*store.FanoutJobCursor, error) {
	position, err := s.cursors.OpenCreated(cursor.RouteAdminFanout, raw)
	if err != nil {
		return nil, mapCursorDecodeError(err)
	}
	return &store.FanoutJobCursor{CreatedAt: position.CreatedAt, MessageID: position.ID}, nil
}

// RunGC executes one retention pass using the live settings. It is called by
// the admin route and the periodic maintenance loop.
func (s *Server) RunGC(ctx context.Context) (store.GcResult, error) {
	policy := store.GcPolicy{
		SoftDeleteRetentionDays:        s.settings.Get("soft_delete_retention_days"),
		DeliveryMaxAgeDays:             s.settings.Get("delivery_max_age_days"),
		TombstoneDays:                  s.settings.Get("idempotency_tombstone_days"),
		EmailJobRetentionDays:          s.settings.Get("email_job_retention_days"),
		GroupMembershipRetentionDays:   s.settings.Get("group_membership_retention_days"),
		AudienceRetentionDays:          s.settings.Get("audience_retention_days"),
		FanoutFailedRetentionDays:      s.settings.Get("fanout_failed_retention_days"),
		ModerationHistoryRetentionDays: s.settings.Get("moderation_history_retention_days"),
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
					s.logger.Warn("periodic gc failed", "code", "gc_error")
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
		DB:           s.db,
		Settings:     s.settings,
		Sender:       sender,
		Logger:       s.logger,
		Now:          s.nowTime,
		PublicOrigin: s.cfg.PublicOrigin,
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
