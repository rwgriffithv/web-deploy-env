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
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/jobs"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/maintenance"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/metrics"
	mediarate "github.com/rwgriffithv/web-deploy-env/services/media-server/internal/ratelimit"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/singleflight"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/transcode"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/uploads"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/variants"
)

type Server struct {
	cfg      config.Config
	verifier authcap.ServiceVerifier
	db       *store.Store
	storage  *storage.FileStorage
	settings *settings.Store
	variants *variants.Generator
	ingest   *ingest.Service
	uploads  *uploads.Service
	counters *metrics.Counters
	flight   *singleflight.Flight
	runner   *maintenance.Runner
	jobs     *jobs.Runner
	engine   *transcode.Engine
	mux      *http.ServeMux
	logger   *slog.Logger
	started  time.Time

	handlerCtx    context.Context
	handlerCancel context.CancelFunc
	handlerMu     sync.Mutex
	handlerActive int
	draining      atomic.Bool
}

func New(cfg config.Config, verifier authcap.ServiceVerifier) (*Server, error) {
	if verifier == nil {
		return nil, errors.New("capability verifier is required")
	}
	fileStorage := storage.New(cfg.DataDir, cfg.TmpDir)
	probe, err := fileStorage.VerifyPublishFilesystem()
	if err != nil {
		return nil, err
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	db, err := store.Open(context.Background(), store.DBConfig{
		URL:               cfg.DatabaseURL,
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
	if err := verifyClockSkew(context.Background(), db, probe); err != nil {
		_ = db.Close()
		return nil, err
	}
	policy, err := settings.NewWithOptions(context.Background(), db, map[string]int{
		"max_upload_mb": int(cfg.MaxUploadBytes / (1024 * 1024)),
	}, cfg.SettingsSeeds, settings.Options{Logger: logger})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	counters := &metrics.Counters{}
	sem := semaphore.New()
	engine := transcode.NewEngine()
	ingestService := ingest.New(fileStorage, db, cfg, policy, sem, engine)
	ingestService.SetLogger(logger)
	uploadService := uploads.New(cfg, db, fileStorage, policy, ingestService, counters, verifier, logger)
	jobRunner := jobs.New(jobs.Deps{
		DB:       db,
		Storage:  fileStorage,
		Engine:   engine,
		Settings: policy,
		Logger:   logger,
	})
	ingestService.SetNotifier(func(kind store.MediaKind) {
		switch kind {
		case store.KindVideo:
			jobRunner.WakeRole("video")
		case store.KindAudio:
			jobRunner.WakeRole("audio")
		}
	})
	handlerCtx, handlerCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:           cfg,
		verifier:      verifier,
		db:            db,
		storage:       fileStorage,
		settings:      policy,
		variants:      variants.NewGenerator(fileStorage, db, cfg.MaxPixels, policy, sem, counters),
		ingest:        ingestService,
		uploads:       uploadService,
		counters:      counters,
		flight:        &singleflight.Flight{},
		jobs:          jobRunner,
		engine:        engine,
		mux:           http.NewServeMux(),
		logger:        logger,
		started:       time.Now(),
		handlerCtx:    handlerCtx,
		handlerCancel: handlerCancel,
	}
	s.routes()
	return s, nil
}

const maxStartupFilesystemSkew = 5 * time.Second

func verifyClockSkew(ctx context.Context, db *store.Store, probe storage.ProbeResult) error {
	now, err := db.Now(ctx)
	if err != nil {
		return err
	}
	skew := now.Sub(probe.ModTime)
	if skew < 0 {
		skew = -skew
	}
	if skew > maxStartupFilesystemSkew {
		return fmt.Errorf("database/filesystem clock skew %s exceeds %s", skew, maxStartupFilesystemSkew)
	}
	return nil
}

func (s *Server) SetLogger(logger *slog.Logger) {
	if logger != nil {
		s.logger = logger
		s.ingest.SetLogger(logger)
		if s.jobs != nil {
			s.jobs.SetLogger(logger)
		}
		if s.uploads != nil {
			s.uploads.SetLogger(logger)
		}
	}
}

func (s *Server) Capabilities() transcode.Capabilities {
	if s.engine == nil {
		return transcode.Capabilities{}
	}
	return s.engine.Capabilities()
}

// StartMaintenance starts the durable deletion worker and the periodic GC
// loop. The worker runs even when gc_interval_hours=0.
func (s *Server) StartMaintenance(ctx context.Context) {
	s.runner = maintenance.Start(ctx, maintenance.Deps{
		DB:                      s.db,
		Storage:                 s.storage,
		Settings:                s.settings,
		Flight:                  s.flight,
		SweepUploads:            s.uploads.SweepUploads,
		UploadTerminalRetention: s.cfg.UploadTerminalRetention,
		Logger:                  s.logger,
	}, s.logger)
}

// StartWorkers runs startup job recovery and launches the durable video/audio
// workers.
func (s *Server) StartWorkers(ctx context.Context) error {
	if s.jobs == nil {
		return nil
	}
	return s.jobs.Start(ctx)
}

// ShutdownJobs cancels and waits for workers, then resets interrupted rows
// using resetCtx (a fresh bounded context).
func (s *Server) ShutdownJobs(resetCtx context.Context) error {
	if s.jobs == nil {
		return nil
	}
	return s.jobs.Shutdown(resetCtx)
}

// StopMaintenance stops the maintenance runner and waits for its loops.
func (s *Server) StopMaintenance() {
	if s.runner != nil {
		s.runner.Stop()
		s.runner = nil
	}
}

// CancelHandlers cancels the base context shared by all active HTTP handlers.
func (s *Server) CancelHandlers() {
	if s.handlerCancel != nil {
		s.handlerCancel()
	}
}

// WaitHandlers waits until active handlers finish or ctx expires.
func (s *Server) WaitHandlers(ctx context.Context) bool {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.handlerMu.Lock()
		active := s.handlerActive
		s.handlerMu.Unlock()
		if active == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// CloseDB closes the PostgreSQL pool. Callers must ensure workers and handlers are done.
func (s *Server) StopUploads() {
	if s.uploads != nil {
		s.uploads.Stop()
	}
}

func (s *Server) CloseDB() error {
	if s.settings != nil {
		s.settings.Close()
	}
	return s.db.Close()
}

func (s *Server) wakeDeletions() {
	if s.runner != nil {
		s.runner.Wake()
	}
}

// Close is the test-convenience lifecycle: stop background loops,
// cancel workers, and close the PostgreSQL pool.
func (s *Server) Close() error {
	s.StopMaintenance()
	s.StopUploads()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.ShutdownJobs(ctx)
	s.CancelHandlers()
	return s.CloseDB()
}

// BeginDrain flips readiness and new work to 503 while handlers drain.
func (s *Server) BeginDrain() { s.draining.Store(true) }

func (s *Server) Handler() http.Handler {
	adapter := http.HandlerFunc(s.withRateLimit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() && (r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/media/")) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"shutting_down"}`))
			return
		}
		s.handlerMu.Lock()
		s.handlerActive++
		s.handlerMu.Unlock()
		defer func() {
			s.handlerMu.Lock()
			s.handlerActive--
			s.handlerMu.Unlock()
		}()
		if s.handlerCtx != nil {
			ctx, cancel := context.WithCancel(r.Context())
			stop := context.AfterFunc(s.handlerCtx, cancel)
			defer func() {
				stop()
				cancel()
			}()
			r = r.WithContext(ctx)
		}
		adapter.ServeHTTP(w, r)
	})
}

func (s *Server) withRateLimit(w http.ResponseWriter, r *http.Request) {
	s.counters.Requests().Add(1)
	class := mediarate.Class(r.URL.Path, r.Method)
	if class == "" {
		s.mux.ServeHTTP(w, r)
		return
	}
	limit := s.settings.Get("rate_limit_" + class)
	result, err := s.db.HitRateLimit(r.Context(), class, mediarate.ClientIP(r),
		"rate_limit_"+class, limit, s.settings.Get("rate_limit_window_seconds"))
	if err != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: "database_unavailable"})
		return
	}
	if !result.Allowed {
		s.counters.RateLimited().Add(1)
		retry := result.RetryAfterSeconds
		if retry < 1 {
			retry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		s.writeJSON(w, http.StatusTooManyRequests, errorResponse{Error: "rate_limited"})
		return
	}
	s.mux.ServeHTTP(w, r)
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
		// Do not commit the intended status when the body cannot be encoded.
		s.logger.Error("encode response failed", "err", err, "status", status)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal_error"}`))
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

// notFound mirrors Fastify's default 404 body, including for method
// mismatches on known paths.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusNotFound, notFoundResponse{
		Message:    fmt.Sprintf("Route %s:%s not found", r.Method, r.URL.RequestURI()),
		Error:      "Not Found",
		StatusCode: http.StatusNotFound,
	})
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		if apiErr.Status == http.StatusServiceUnavailable {
			s.counters.Overloaded().Add(1)
		}
		if apiErr.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(apiErr.RetryAfter))
		}
		s.writeJSON(w, apiErr.Status, errorResponse{Error: apiErr.Message})
		return
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		s.writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{Error: "payload_too_large"})
		return
	}
	s.logger.Error("request failed", "err", err, "method", r.Method, "path", r.URL.Path)
	s.writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal_error"})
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

	uploadHandler := s.uploads.Handler()
	s.mux.Handle("/media/uploads", uploadHandler)
	s.mux.Handle("/media/uploads/", uploadHandler)

	s.route("/media/api/v1/media", map[string]http.HandlerFunc{
		http.MethodGet: s.mgmt(s.listMedia),
	})
	s.route("/media/api/v1/media/{mediaId}", map[string]http.HandlerFunc{
		http.MethodGet:    s.mgmt(s.getMedia),
		http.MethodDelete: s.mgmt(s.deleteMedia),
	})
	s.route("/media/api/v1/manifests", map[string]http.HandlerFunc{
		http.MethodPost: s.mgmt(s.batchManifests),
	})
	s.route("/media/api/v1/manifests/{assetId}", map[string]http.HandlerFunc{
		http.MethodGet: s.mgmt(s.getManifest),
	})
	s.route("/media/api/v1/capability-contract", map[string]http.HandlerFunc{
		http.MethodGet: s.mgmt(s.capabilityContract),
	})
	s.route("/media/api/v1/refs", map[string]http.HandlerFunc{
		http.MethodGet: s.mgmt(s.listReferences),
	})
	s.route("/media/api/v1/refs/{namespace}/{key}", map[string]http.HandlerFunc{
		http.MethodGet:    s.mgmt(s.getReference),
		http.MethodPut:    s.mgmt(s.putReference),
		http.MethodDelete: s.mgmt(s.deleteReference),
	})
	s.route("/media/api/v1/refs/{namespace}/{key}/tags", map[string]http.HandlerFunc{
		http.MethodPut: s.mgmt(s.replaceReferenceTags),
	})
	s.route("/media/api/v1/tags", map[string]http.HandlerFunc{
		http.MethodGet:  s.mgmt(s.listTags),
		http.MethodPost: s.mgmt(s.createTag),
	})
	s.route("/media/api/v1/tags/{tagId}", map[string]http.HandlerFunc{
		http.MethodGet:    s.mgmt(s.getTag),
		http.MethodPatch:  s.mgmt(s.patchTag),
		http.MethodDelete: s.mgmt(s.deleteTag),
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
		s.writeJSON(w, http.StatusServiceUnavailable, healthResponse{Status: "error"})
		return nil
	}
	s.writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
	return nil
}
