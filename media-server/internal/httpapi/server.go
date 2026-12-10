// Package httpapi registers the media service's routes and translates errors
// into the {"error": message} JSON contract.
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
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/maintenance"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/ratelimit"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/tus"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/variants"
)

type Server struct {
	cfg      config.Config
	db       *store.Store
	storage  *storage.FileStorage
	settings *settings.Store
	variants *variants.Generator
	ingest   *ingest.Service
	tus      *tus.Service
	limiter  *ratelimit.Limiter
	counters *metrics.Counters
	locks    *storage.HashLocks
	flight   *singleflight.Flight
	runner   *maintenance.Runner
	mux      *http.ServeMux
	logger   *slog.Logger
	started  time.Time
}

func New(cfg config.Config) (*Server, error) {
	fileStorage := storage.New(cfg.DataDir)
	if err := fileStorage.Init(); err != nil {
		return nil, err
	}
	db, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	db.SetDeletionPlanner(fileStorage)
	// Server construction runs before request scope exists; the store calls are
	// local SQLite initialization, so a background context is the boundary.
	policy, err := settings.New(context.Background(), db, map[string]int{
		"max_upload_mb": int(cfg.MaxUploadBytes / (1024 * 1024)),
	}, cfg.SettingsSeeds)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	counters := &metrics.Counters{}
	sem := semaphore.New()
	locks := storage.NewHashLocks()
	ingestService := ingest.New(fileStorage, db, cfg, policy, sem, locks)
	ingestService.SetLogger(logger)
	tusService, err := tus.New(cfg, db, fileStorage, policy, ingestService, counters, logger)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Server{
		cfg:      cfg,
		db:       db,
		storage:  fileStorage,
		settings: policy,
		variants: variants.NewGenerator(fileStorage, db, cfg.MaxPixels, policy, sem, counters, locks),
		ingest:   ingestService,
		tus:      tusService,
		limiter:  ratelimit.New(),
		counters: counters,
		locks:    locks,
		flight:   &singleflight.Flight{},
		mux:      http.NewServeMux(),
		logger:   logger,
		started:  time.Now(),
	}
	s.routes()
	return s, nil
}

func (s *Server) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
		s.ingest.SetLogger(logger)
	}
}

// StartMaintenance starts the durable deletion worker and the periodic GC
// loop. The worker runs even when gc_interval_hours=0.
func (s *Server) StartMaintenance(ctx context.Context) {
	s.runner = maintenance.Start(ctx, maintenance.Deps{
		DB:                    s.db,
		Storage:               s.storage,
		Settings:              s.settings,
		Flight:                s.flight,
		Locks:                 s.locks,
		CleanUpExpiredUploads: s.tus.CleanUpExpiredUploads,
		Logger:                s.logger,
	}, s.logger)
}

func (s *Server) wakeDeletions() {
	if s.runner != nil {
		s.runner.Wake()
	}
}

func (s *Server) Close() error {
	if s.runner != nil {
		s.runner.Stop()
	}
	return s.db.Close()
}

func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.withRateLimit) }

func (s *Server) withRateLimit(w http.ResponseWriter, r *http.Request) {
	s.counters.Requests().Add(1)
	class := ratelimit.Class(r.URL.Path, r.Method)
	if class == "" {
		s.mux.ServeHTTP(w, r)
		return
	}
	limit := s.settings.Get("rate_limit_" + class)
	window := time.Duration(s.settings.Get("rate_limit_window_seconds")) * time.Second
	result := s.limiter.Hit(class+":"+ratelimit.ClientIP(r), limit, window, s.settings.Get("rate_limit_max_entries"), time.Now())
	header := w.Header()
	header.Set("RateLimit-Limit", strconv.Itoa(result.Limit))
	header.Set("RateLimit-Remaining", strconv.Itoa(result.Remaining))
	header.Set("RateLimit-Reset", strconv.Itoa(secondsUntil(result.ResetAt)))
	if !result.Allowed {
		s.counters.RateLimited().Add(1)
		retry := secondsUntil(result.ResetAt)
		if retry < 1 {
			retry = 1
		}
		header.Set("Retry-After", strconv.Itoa(retry))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
		return
	}
	s.mux.ServeHTTP(w, r)
}

func secondsUntil(at time.Time) int {
	seconds := time.Until(at).Seconds()
	if seconds < 0 {
		return 0
	}
	return int(math.Ceil(seconds))
}

type handlerFunc func(http.ResponseWriter, *http.Request) error

func (s *Server) wrap(fn handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			s.writeError(w, r, err)
		}
	}
}

func (s *Server) mgmt(fn handlerFunc) http.HandlerFunc {
	return s.wrap(func(w http.ResponseWriter, r *http.Request) error {
		if err := token.RequireAPIToken(r, s.cfg.APIToken); err != nil {
			return err
		}
		return fn(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = w.Write(encoded)
}

// notFound mirrors Fastify's default 404 body, including for method
// mismatches on known paths.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"message":    fmt.Sprintf("Route %s:%s not found", r.Method, r.URL.RequestURI()),
		"error":      "Not Found",
		"statusCode": http.StatusNotFound,
	})
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		if apiErr.Status == http.StatusServiceUnavailable {
			s.counters.Overloaded().Add(1)
		}
		writeJSON(w, apiErr.Status, map[string]string{"error": apiErr.Message})
		return
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "payload_too_large"})
		return
	}
	s.logger.Error("request failed", "err", err, "method", r.Method, "url", r.URL.Path)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
}

// readJSON decodes a JSON body within the 1 MiB service limit. A missing body
// is nil; other content types are ignored like Fastify's content-type dispatch.
func readJSON(w http.ResponseWriter, r *http.Request) (any, error) {
	if r.Body == nil {
		return nil, nil
	}
	contentType := r.Header.Get("Content-Type")
	if contentType != "" && !strings.HasPrefix(contentType, "application/json") {
		return nil, nil
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, config.JSONBodyLimit))
	var body any
	if err := decoder.Decode(&body); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, apierr.New(413, "payload_too_large")
		}
		return nil, apierr.New(400, "invalid_json_body")
	}
	return body, nil
}

// route registers one path and dispatches by method; HEAD falls back to GET
// like Fastify's exposeHeadRoutes, and anything else is Fastify's 404.
func (s *Server) route(pattern string, handlers map[string]http.HandlerFunc) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if handler, ok := handlers[r.Method]; ok {
			handler(w, r)
			return
		}
		if r.Method == http.MethodHead {
			if handler, ok := handlers[http.MethodGet]; ok {
				handler(w, r)
				return
			}
		}
		s.notFound(w, r)
	})
}

func (s *Server) routes() {
	s.route("/healthz", map[string]http.HandlerFunc{
		http.MethodGet: s.wrap(s.health),
	})

	s.route("/media/public/{mediaId}/{file}", map[string]http.HandlerFunc{
		http.MethodGet: s.wrap(func(w http.ResponseWriter, r *http.Request) error {
			return s.readMedia(w, r, false)
		}),
	})
	s.route("/media/private/{mediaId}/{file}", map[string]http.HandlerFunc{
		http.MethodGet: s.wrap(func(w http.ResponseWriter, r *http.Request) error {
			return s.readMedia(w, r, true)
		}),
	})

	uploads := s.tus.Handler()
	s.mux.Handle("/media/uploads", uploads)
	s.mux.Handle("/media/uploads/", uploads)

	s.route("/media/api/v1/media", map[string]http.HandlerFunc{
		http.MethodGet:  s.mgmt(s.listMedia),
		http.MethodPost: s.mgmt(s.uploadMedia),
	})
	s.route("/media/api/v1/media/{mediaId}", map[string]http.HandlerFunc{
		http.MethodGet:    s.mgmt(s.getMedia),
		http.MethodDelete: s.mgmt(s.deleteMedia),
	})
	s.route("/media/api/v1/media/{mediaId}/sign", map[string]http.HandlerFunc{
		http.MethodPost: s.mgmt(s.signMedia),
	})
	s.route("/media/api/v1/upload-grants", map[string]http.HandlerFunc{
		http.MethodPost: s.mgmt(s.createUploadGrant),
	})
	s.route("/media/api/v1/refs/{namespace}/{key}", map[string]http.HandlerFunc{
		http.MethodGet:    s.mgmt(s.getReference),
		http.MethodPut:    s.mgmt(s.putReference),
		http.MethodDelete: s.mgmt(s.deleteReference),
	})
	s.route("/media/api/v1/settings", map[string]http.HandlerFunc{
		http.MethodGet:   s.mgmt(s.getSettings),
		http.MethodPatch: s.mgmt(s.patchSettings),
	})
	s.route("/media/api/v1/stats", map[string]http.HandlerFunc{
		http.MethodGet: s.mgmt(s.stats),
	})
	s.route("/media/api/v1/maintenance/gc", map[string]http.HandlerFunc{
		http.MethodPost: s.mgmt(s.maintenanceGC),
	})

	s.mux.HandleFunc("/", s.notFound)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) error {
	if !s.db.Ping(r.Context()) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "error"})
		return nil
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}
