// Package httpapi registers the service's routes and translates errors into
// the {"error": message} JSON contract.
package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/password"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
)

type counters struct {
	requests       atomic.Int64
	logins         atomic.Int64
	loginFailures  atomic.Int64
	sessionLookups atomic.Int64
	accessTokens   atomic.Int64
	capabilities   atomic.Int64
	rateLimited    atomic.Int64
}

func (c *counters) snapshot() authCounterSnapshot {
	return authCounterSnapshot{
		Requests:       c.requests.Load(),
		Logins:         c.logins.Load(),
		LoginFailures:  c.loginFailures.Load(),
		SessionLookups: c.sessionLookups.Load(),
		AccessTokens:   c.accessTokens.Load(),
		Capabilities:   c.capabilities.Load(),
		RateLimited:    c.rateLimited.Load(),
	}
}

type Server struct {
	cfg          config.Config
	db           *store.Store
	settings     *settings.Store
	keys         *keys.Manager
	passwordGate *password.Gate
	mux          *http.ServeMux
	logger       *slog.Logger
	metrics      counters
	gcMu         sync.Mutex
	started      time.Time
	draining     atomic.Bool
}

func New(cfg config.Config) (*Server, error) {
	return NewWithContext(context.Background(), cfg)
}

// NewWithContext opens the database, loads/seeds settings, loads readonly
// signing keys, and registers routes. The database startup lock/schema step
// runs inside settings.NewWithOptions before auth serves.
func NewWithContext(ctx context.Context, cfg config.Config) (*Server, error) {
	db, err := store.Open(ctx, store.Options{
		DSN:          cfg.DatabaseURL,
		MaxOpenConns: cfg.DatabaseMaxOpenConns,
		MaxIdleConns: cfg.DatabaseMaxIdleConns,
		LockMaxConns: cfg.DatabaseLockMaxConns,
	})
	if err != nil {
		return nil, err
	}
	policy, err := settings.NewWithOptions(ctx, db, cfg.SettingsSeeds, settings.Options{})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	manager, err := keys.OpenReadOnly(cfg.KeyDir)
	if err != nil {
		policy.Close()
		_ = db.Close()
		return nil, err
	}
	s := &Server{
		cfg:          cfg,
		db:           db,
		settings:     policy,
		keys:         manager,
		passwordGate: newPasswordGate(policy),
		mux:          http.NewServeMux(),
		logger:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		started:      time.Now(),
	}
	s.routes()
	return s, nil
}

func (s *Server) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
	}
}

func (s *Server) Close() error {
	if s.settings != nil {
		s.settings.Close()
	}
	return s.db.Close()
}

// BeginDrain flips readiness and API responses to 503 while in-flight requests
// drain so Kubernetes removes the endpoint before termination.
func (s *Server) BeginDrain() { s.draining.Store(true) }

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"shutting_down"}`))
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

const gcStartupDelay = time.Minute

// StartMaintenance runs the periodic GC loop until ctx is cancelled. The
// manual endpoint stays available; gc_interval_hours=0 disables only the loop.
func (s *Server) StartMaintenance(ctx context.Context) {
	go s.gcLoop(ctx)
}

func (s *Server) gcLoop(ctx context.Context) {
	timer := time.NewTimer(gcStartupDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		interval := time.Duration(s.settings.Get("gc_interval_hours")) * time.Hour
		if interval <= 0 {
			timer.Reset(time.Hour)
			continue
		}
		if _, err := s.runGC(ctx); err != nil {
			s.logger.Warn("maintenance gc failed", "err", err)
			retry := interval / 4
			if retry < 5*time.Minute {
				retry = 5 * time.Minute
			}
			if retry > time.Hour {
				retry = time.Hour
			}
			timer.Reset(retry)
			continue
		}
		s.logger.Info("maintenance gc complete")
		timer.Reset(gcJitter(interval))
	}
}

func gcJitter(interval time.Duration) time.Duration {
	if interval <= 0 {
		return interval
	}
	delta := float64(interval) * 0.1
	offset := (rand.Float64()*2 - 1) * delta
	return time.Duration(float64(interval) + offset)
}

type handlerFunc func(http.ResponseWriter, *http.Request) error

func (s *Server) wrap(fn handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.metrics.requests.Add(1)
		if err := fn(w, r); err != nil {
			s.writeError(w, r, err)
		}
	}
}

func (s *Server) mgmt(fn handlerFunc) http.HandlerFunc {
	return s.wrap(func(w http.ResponseWriter, r *http.Request) error {
		if err := s.requireAPIToken(r); err != nil {
			return err
		}
		return fn(w, r)
	})
}

func (s *Server) requireAPIToken(r *http.Request) error {
	if s.cfg.APIToken == "" {
		return apierr.New(503, "api_token_not_configured")
	}
	raw, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result != httpauth.OK || !httpauth.EqualSecret(raw, s.cfg.APIToken) {
		return apierr.New(401, "unauthorized")
	}
	return nil
}

// requireServiceClient authenticates a service client secret. The introspect
// flag additionally requires the read-only verifier role.
func (s *Server) requireServiceClient(r *http.Request, introspect bool) (*store.Client, error) {
	raw, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result != httpauth.OK {
		return nil, apierr.New(401, "unauthorized")
	}
	client, err := s.db.ResolveClientSecret(r.Context(), token.HashOpaque(raw))
	if err != nil {
		return nil, err
	}
	if client == nil || client.Kind != "service" {
		return nil, apierr.New(401, "unauthorized")
	}
	if introspect && !client.CanIntrospect {
		return nil, apierr.New(403, "introspection_not_allowed")
	}
	return client, nil
}

func (s *Server) requireSession(r *http.Request) (*access.Session, error) {
	raw, result := httpauth.ParseAuthorization(r.Header, "Bearer")
	if result != httpauth.OK {
		raw = ""
	}
	session, err := access.ResolveSession(
		r.Context(), s.db, s.settings,
		raw, time.Now(),
	)
	if errors.Is(err, access.ErrInvalidSession) {
		return nil, apierr.New(401, "invalid_session")
	}
	if err != nil {
		return nil, err
	}
	s.metrics.sessionLookups.Add(1)
	return session, nil
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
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
		if apiErr.Status == 429 {
			s.metrics.rateLimited.Add(1)
		}
		if apiErr.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(apiErr.RetryAfter))
		}
		s.writeJSON(w, apiErr.Status, errorResponse{Error: apiErr.Message})
		return
	}
	s.logger.Error("request failed", "err", err, "method", r.Method, "path", r.URL.Path)
	s.writeJSON(w, 500, errorResponse{Error: "internal_error"})
}

func (s *Server) hit(ctx context.Context, key, limitSetting string, limit int, window time.Duration, now time.Time) (store.RateLimitResult, error) {
	seconds := int(window.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	return s.db.HitRateLimit(ctx, key, limitSetting, limit, seconds)
}

func (s *Server) rateLimited(result store.RateLimitResult) error {
	retryAfter := result.RetryAfter
	if retryAfter < 1 {
		retryAfter = 1
	}
	return apierr.NewRetryAfter(429, "rate_limited", retryAfter)
}

// clientIP resolves the caller's address: the app-tier assertion first, then
// the edge header, each only from a private peer and only as a valid IP
// literal. X-Forwarded-For is never trusted (docs/client-ip.md).
func clientIP(r *http.Request) string {
	socket := hostOnly(r.RemoteAddr)
	if !isPrivateAddress(socket) {
		return socket
	}
	for _, name := range []string{"X-Client-IP", "CF-Connecting-IP"} {
		header := r.Header.Get(name)
		if header == "" {
			continue
		}
		candidate := strings.TrimSpace(strings.Split(header, ",")[0])
		if candidate != "" && net.ParseIP(candidate) != nil {
			return candidate
		}
	}
	return socket
}

func hostOnly(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	return host
}

func isPrivateAddress(address string) bool {
	ip := net.ParseIP(address)
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

func (s *Server) window() time.Duration {
	return time.Duration(s.settings.Get("rate_limit_window_seconds")) * time.Second
}

func (s *Server) issuer() string {
	return s.cfg.Issuer
}

func (s *Server) jwksURL() string {
	return strings.TrimRight(s.cfg.Issuer, "/") + "/.well-known/jwks.json"
}

func formatUnix(seconds int64) string {
	return time.Unix(seconds, 0).UTC().Format("2006-01-02T15:04:05.000Z")
}

func sessionWire(record *store.SessionRecord) sessionResponse {
	return sessionResponse{
		ID:                record.ID,
		CreatedAt:         formatUnix(record.CreatedAt),
		LastSeenAt:        formatUnix(record.LastSeenAt),
		IdleExpiresAt:     record.IdleExpiresAt,
		AbsoluteExpiresAt: record.AbsoluteExpiresAt,
		ClientID:          record.ClientID,
		UserAgent:         record.UserAgent,
		ClientIP:          record.ClientIP,
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.wrap(s.health))
	s.mux.HandleFunc("GET /config", s.wrap(s.getConfig))
	s.mux.HandleFunc("GET /auth/api/v1/jwks.json", s.wrap(s.getJWKS))
	s.mux.HandleFunc("GET /.well-known/jwks.json", s.wrap(s.getJWKS))

	// Sessions and self-service.
	s.mux.HandleFunc("POST /auth/api/v1/sessions", s.wrap(s.login))
	s.mux.HandleFunc("GET /auth/api/v1/sessions/current", s.wrap(s.currentSession))
	s.mux.HandleFunc("DELETE /auth/api/v1/sessions/current", s.wrap(s.logout))
	s.mux.HandleFunc("GET /auth/api/v1/sessions", s.wrap(s.listSessions))
	s.mux.HandleFunc("DELETE /auth/api/v1/sessions/{id}", s.wrap(s.revokeSession))
	s.mux.HandleFunc("POST /auth/api/v1/sessions/revoke-others", s.wrap(s.revokeOtherSessions))
	s.mux.HandleFunc("POST /auth/api/v1/sessions/current/access-tokens", s.wrap(s.mintAccessToken))
	s.mux.HandleFunc("GET /auth/api/v1/me", s.wrap(s.getMe))
	s.mux.HandleFunc("PATCH /auth/api/v1/me", s.wrap(s.patchMe))
	s.mux.HandleFunc("POST /auth/api/v1/change-password", s.wrap(s.changePassword))
	s.mux.HandleFunc("POST /auth/api/v1/password-reset/confirm", s.wrap(s.passwordResetConfirm))

	// Capabilities and introspection.
	s.mux.HandleFunc("POST /auth/api/v1/capabilities", s.wrap(s.mintCapability))
	s.mux.HandleFunc("POST /auth/api/v1/capabilities/introspect", s.wrap(s.introspectCapability))
	s.mux.HandleFunc("POST /auth/api/v1/admin/capabilities/revoke", s.mgmt(s.revokeCapability))
	s.mux.HandleFunc("POST /auth/api/v1/introspect", s.wrap(s.introspectAccessToken))

	// Management.
	s.mux.HandleFunc("POST /auth/api/v1/admin/users", s.mgmt(s.createUser))
	s.mux.HandleFunc("GET /auth/api/v1/admin/users", s.mgmt(s.listUsers))
	s.mux.HandleFunc("GET /auth/api/v1/admin/users/{sub}", s.mgmt(s.getUser))
	s.mux.HandleFunc("PATCH /auth/api/v1/admin/users/{sub}", s.mgmt(s.patchUser))
	s.mux.HandleFunc("DELETE /auth/api/v1/admin/users/{sub}", s.mgmt(s.deleteUser))
	s.mux.HandleFunc("POST /auth/api/v1/admin/users/{sub}/restore", s.mgmt(s.restoreUser))
	s.mux.HandleFunc("POST /auth/api/v1/admin/users/{sub}/ban", s.mgmt(s.banUser))
	s.mux.HandleFunc("POST /auth/api/v1/admin/users/{sub}/unban", s.mgmt(s.unbanUser))
	s.mux.HandleFunc("POST /auth/api/v1/admin/users/{sub}/password", s.mgmt(s.adminResetPassword))
	s.mux.HandleFunc("GET /auth/api/v1/admin/users/{sub}/sessions", s.mgmt(s.adminListSessions))
	s.mux.HandleFunc("DELETE /auth/api/v1/admin/users/{sub}/sessions/{id}", s.mgmt(s.adminRevokeSession))
	s.mux.HandleFunc("POST /auth/api/v1/admin/users/{sub}/sessions/revoke-all", s.mgmt(s.adminRevokeAllSessions))
	s.mux.HandleFunc("POST /auth/api/v1/admin/users/{sub}/account-tokens", s.mgmt(s.mintAccountToken))
	s.mux.HandleFunc("GET /auth/api/v1/admin/users/{sub}/account-tokens", s.mgmt(s.listAccountTokens))
	s.mux.HandleFunc("POST /auth/api/v1/admin/account-tokens/confirm", s.mgmt(s.confirmAccountToken))
	s.mux.HandleFunc("POST /auth/api/v1/admin/password-reset/request", s.mgmt(s.passwordResetRequest))
	s.mux.HandleFunc("GET /auth/api/v1/admin/clients", s.mgmt(s.listClients))
	s.mux.HandleFunc("PUT /auth/api/v1/admin/clients/{clientID}", s.mgmt(s.upsertClient))
	s.mux.HandleFunc("GET /auth/api/v1/admin/clients/{clientID}", s.mgmt(s.getClient))
	s.mux.HandleFunc("POST /auth/api/v1/admin/clients/{clientID}/secrets", s.mgmt(s.createClientSecret))
	s.mux.HandleFunc("GET /auth/api/v1/admin/clients/{clientID}/secrets", s.mgmt(s.listClientSecrets))
	s.mux.HandleFunc("DELETE /auth/api/v1/admin/clients/{clientID}/secrets/{secretID}", s.mgmt(s.revokeClientSecret))
	s.mux.HandleFunc("GET /auth/api/v1/admin/capability-purposes", s.mgmt(s.listPurposes))
	s.mux.HandleFunc("PUT /auth/api/v1/admin/capability-purposes/{name}", s.mgmt(s.upsertPurpose))
	s.mux.HandleFunc("GET /auth/api/v1/admin/capability-purposes/{name}", s.mgmt(s.getPurpose))
	s.mux.HandleFunc("DELETE /auth/api/v1/admin/capability-purposes/{name}", s.mgmt(s.deletePurpose))
	s.mux.HandleFunc("PUT /auth/api/v1/admin/capability-purposes/{name}/minters", s.mgmt(s.upsertPurposeMinters))
	s.mux.HandleFunc("GET /auth/api/v1/admin/settings", s.mgmt(s.getSettings))
	s.mux.HandleFunc("PATCH /auth/api/v1/admin/settings", s.mgmt(s.patchSettings))
	s.mux.HandleFunc("GET /auth/api/v1/admin/events", s.mgmt(s.listEvents))
	s.mux.HandleFunc("GET /auth/api/v1/admin/stats", s.mgmt(s.stats))
	s.mux.HandleFunc("POST /auth/api/v1/admin/maintenance/gc", s.mgmt(s.maintenanceGC))
	s.mux.HandleFunc("GET /auth/api/v1/admin/keys", s.mgmt(s.listKeys))
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) error {
	if !s.db.Ping(r.Context()) {
		s.writeJSON(w, 503, healthResponse{Status: "error"})
		return nil
	}
	s.writeJSON(w, 200, healthResponse{Status: "ok"})
	return nil
}

func (s *Server) getJWKS(w http.ResponseWriter, r *http.Request) error {
	payload := jwksResponse{Keys: s.keys.JWKS()}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(encoded)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	s.writeJSON(w, 200, payload)
	return nil
}
