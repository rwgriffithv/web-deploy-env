// Package httpapi registers the service's routes and translates errors into
// the {"error": message} JSON contract.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/ratelimit"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/token"
)

type counters struct {
	requests      atomic.Int64
	logins        atomic.Int64
	loginFailures atomic.Int64
	refreshes     atomic.Int64
	rateLimited   atomic.Int64
}

func (c *counters) snapshot() authCounterSnapshot {
	return authCounterSnapshot{
		Requests:      c.requests.Load(),
		Logins:        c.logins.Load(),
		LoginFailures: c.loginFailures.Load(),
		Refreshes:     c.refreshes.Load(),
		RateLimited:   c.rateLimited.Load(),
	}
}

type Server struct {
	cfg      config.Config
	db       *store.Store
	settings *settings.Store
	limiter  *ratelimit.Limiter
	mux      *http.ServeMux
	logger   *slog.Logger
	metrics  counters
	started  time.Time
}

func New(cfg config.Config) (*Server, error) {
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	// Server construction runs before request scope exists; the store calls are
	// local SQLite initialization, so a background context is the boundary.
	policy, err := settings.New(context.Background(), db, cfg.SettingsSeeds)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Server{
		cfg:      cfg,
		db:       db,
		settings: policy,
		limiter:  ratelimit.New(10_000),
		mux:      http.NewServeMux(),
		logger:   slog.New(slog.NewJSONHandler(io.Discard, nil)),
		started:  time.Now(),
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
	return s.db.Close()
}

func (s *Server) Handler() http.Handler {
	return s.mux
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

// mgmt requires the shared service token, like Fastify's management scope.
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
	header := r.Header.Get("Authorization")
	match := access.BearerToken(header)
	if match == "" || !token.SafeEqual(match, s.cfg.APIToken) {
		return apierr.New(401, "unauthorized")
	}
	return nil
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if payload == nil {
		w.WriteHeader(status)
		return
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		// Do not commit the intended status when the body cannot be encoded.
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
		s.writeJSON(w, apiErr.Status, errorResponse{Error: apiErr.Message})
		return
	}
	s.logger.Error("request failed", "err", err, "method", r.Method, "url", r.URL.Path)
	s.writeJSON(w, 500, errorResponse{Error: "internal_error"})
}

func (s *Server) rateLimited(w http.ResponseWriter, resetAt time.Time) error {
	retryAfter := int(time.Until(resetAt).Seconds())
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	return apierr.New(429, "rate_limited")
}

// clientIP resolves the caller's address: the app-tier assertion first, then
// the edge header, each only from a private peer and only as a valid IP
// literal. X-Forwarded-For is never trusted (its leftmost entry is
// client-controlled). See docs/client-ip.md.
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

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.wrap(s.health))

	// Session endpoints (no service token).
	s.mux.HandleFunc("POST /auth/api/v1/login", s.wrap(s.login))
	s.mux.HandleFunc("POST /auth/api/v1/refresh", s.wrap(s.refresh))
	s.mux.HandleFunc("POST /auth/api/v1/logout", s.wrap(s.logout))
	s.mux.HandleFunc("GET /auth/api/v1/me", s.wrap(s.getMe))
	s.mux.HandleFunc("PATCH /auth/api/v1/me", s.wrap(s.patchMe))
	s.mux.HandleFunc("POST /auth/api/v1/revoke", s.wrap(s.revoke))
	s.mux.HandleFunc("POST /auth/api/v1/change-password", s.wrap(s.changePassword))
	s.mux.HandleFunc("GET /auth/api/v1/config", s.wrap(s.getConfig))
	s.mux.HandleFunc("GET /auth/api/v1/sessions", s.wrap(s.listSessions))
	s.mux.HandleFunc("DELETE /auth/api/v1/sessions/{familyID}", s.wrap(s.revokeSession))
	s.mux.HandleFunc("POST /auth/api/v1/password-reset/confirm", s.wrap(s.passwordResetConfirm))

	// Management API (service token).
	s.mux.HandleFunc("POST /auth/api/v1/users", s.mgmt(s.createUser))
	s.mux.HandleFunc("GET /auth/api/v1/users", s.mgmt(s.listUsers))
	s.mux.HandleFunc("GET /auth/api/v1/users/{sub}", s.mgmt(s.getUser))
	s.mux.HandleFunc("PATCH /auth/api/v1/users/{sub}", s.mgmt(s.patchUser))
	s.mux.HandleFunc("DELETE /auth/api/v1/users/{sub}", s.mgmt(s.deleteUser))
	s.mux.HandleFunc("POST /auth/api/v1/users/{sub}/restore", s.mgmt(s.restoreUser))
	s.mux.HandleFunc("POST /auth/api/v1/users/{sub}/ban", s.mgmt(s.banUser))
	s.mux.HandleFunc("POST /auth/api/v1/users/{sub}/unban", s.mgmt(s.unbanUser))
	s.mux.HandleFunc("POST /auth/api/v1/users/{sub}/password", s.mgmt(s.adminResetPassword))
	s.mux.HandleFunc("POST /auth/api/v1/users/{sub}/revoke-tokens", s.mgmt(s.revokeTokens))
	s.mux.HandleFunc("POST /auth/api/v1/users/{sub}/revoke-token", s.mgmt(s.revokeToken))
	s.mux.HandleFunc("GET /auth/api/v1/users/{sub}/sessions", s.mgmt(s.adminListSessions))
	s.mux.HandleFunc("DELETE /auth/api/v1/users/{sub}/sessions/{familyID}", s.mgmt(s.adminRevokeSession))
	s.mux.HandleFunc("POST /auth/api/v1/users/{sub}/tokens", s.mgmt(s.mintAccountToken))
	s.mux.HandleFunc("GET /auth/api/v1/users/{sub}/tokens", s.mgmt(s.listAccountTokens))
	s.mux.HandleFunc("POST /auth/api/v1/tokens/confirm", s.mgmt(s.confirmAccountToken))
	s.mux.HandleFunc("POST /auth/api/v1/password-reset/request", s.mgmt(s.passwordResetRequest))
	s.mux.HandleFunc("GET /auth/api/v1/events", s.mgmt(s.listEvents))
	s.mux.HandleFunc("POST /auth/api/v1/introspect", s.mgmt(s.introspect))
	s.mux.HandleFunc("GET /auth/api/v1/settings", s.mgmt(s.getSettings))
	s.mux.HandleFunc("PATCH /auth/api/v1/settings", s.mgmt(s.patchSettings))
	s.mux.HandleFunc("GET /auth/api/v1/stats", s.mgmt(s.stats))
	s.mux.HandleFunc("POST /auth/api/v1/maintenance/gc", s.mgmt(s.maintenanceGC))
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) error {
	if !s.db.Ping(r.Context()) {
		s.writeJSON(w, 503, healthResponse{Status: "error"})
		return nil
	}
	s.writeJSON(w, 200, healthResponse{Status: "ok"})
	return nil
}
