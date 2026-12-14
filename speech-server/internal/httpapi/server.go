// Package httpapi serves the speech management API, readiness endpoint, the
// recognition WebSocket, and the synthesis stream. It owns no speech engines:
// management handlers read the settings store and recompile keyword profiles,
// readiness reports their health, the recognition endpoint bridges one
// connection to an internal/session session, and the synthesis handler frames
// one tts.Engine request.
package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/recognizer"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/session"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

// maxManagementBodyBytes bounds every management request body. The largest
// legal profile is far smaller than this.
const maxManagementBodyBytes = 64 << 10

// Deps are the process dependencies the API serves. The struct keeps startup
// wiring stable when later increments add the recognition and synthesis
// handlers.
type Deps struct {
	Config   config.Config
	Store    *store.Store
	Settings *settings.Store
	Profiles *profiles.Service
	Logger   *slog.Logger

	// Recognition dependencies. They are unused by the management handlers
	// but wired here so startup wiring stays in one place. They may be nil
	// in management-only tests.
	Verifier *authcap.Verifier
	Engine   *recognizer.Engine
	Manager  *session.Manager
	Registry *authcap.Registry

	// TTS is the loaded synthesis engine. It is nil in management-only tests
	// and in builds that omit the engine; when present the capability
	// contract exposes speech_tts and POST /speech/synthesis is available.
	TTS Synthesizer
}

// Server is the speech HTTP surface.
type Server struct {
	cfg      config.Config
	store    *store.Store
	settings *settings.Store
	profiles *profiles.Service
	logger   *slog.Logger
	mux      *http.ServeMux

	verifier *authcap.Verifier
	engine   *recognizer.Engine
	manager  *session.Manager
	registry *authcap.Registry
	tts      Synthesizer

	synthesisGate *synthesisGate

	baseCtx    context.Context
	baseCancel context.CancelFunc
	closeOnce  sync.Once
	connMu     sync.Mutex
	conns      map[*websocket.Conn]struct{}
}

// New validates the dependencies and registers the routes.
func New(deps Deps) (*Server, error) {
	if deps.Store == nil {
		return nil, errors.New("http API requires a store")
	}
	if deps.Settings == nil {
		return nil, errors.New("http API requires a settings store")
	}
	if deps.Profiles == nil {
		return nil, errors.New("http API requires a keyword profile service")
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:        deps.Config,
		store:      deps.Store,
		settings:   deps.Settings,
		profiles:   deps.Profiles,
		logger:     logger,
		mux:        http.NewServeMux(),
		verifier:   deps.Verifier,
		engine:     deps.Engine,
		manager:    deps.Manager,
		registry:   deps.Registry,
		tts:        deps.TTS,
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		conns:      make(map[*websocket.Conn]struct{}),
	}
	s.synthesisGate = newSynthesisGate(deps.Config.TTSQueueDepth)
	s.routes()
	return s, nil
}

// Close cancels every active recognition session and force-closes its socket.
// It is idempotent and is called before the HTTP server drains on shutdown so
// long-lived WebSocket handlers cannot pin the process.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.baseCancel()
		s.connMu.Lock()
		for conn := range s.conns {
			_ = conn.CloseNow()
		}
		s.connMu.Unlock()
	})
}

// trackConn registers an upgraded connection unless the server is already
// closing. Close holds the same lock, so a tracked connection is always closed.
func (s *Server) trackConn(conn *websocket.Conn) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.baseCtx.Err() != nil {
		return false
	}
	s.conns[conn] = struct{}{}
	return true
}

func (s *Server) untrackConn(conn *websocket.Conn) {
	s.connMu.Lock()
	delete(s.conns, conn)
	s.connMu.Unlock()
}

// Handler returns the fully wrapped HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.withLogging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mux.ServeHTTP(w, r)
	}))
}

// route registers one path and dispatches by method. A known path with an
// unsupported method returns a JSON 405; an unknown path is a JSON 404.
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
		methods := make([]string, 0, len(handlers))
		for method := range handlers {
			methods = append(methods, method)
		}
		sort.Strings(methods)
		for _, method := range methods {
			w.Header().Add("Allow", method)
		}
		s.writeJSON(w, http.StatusMethodNotAllowed, errorResponse{Error: "method_not_allowed"})
	})
}

func (s *Server) routes() {
	s.route("/speech/healthz", map[string]http.HandlerFunc{
		http.MethodGet: s.health,
	})
	s.route("/speech/recognition", map[string]http.HandlerFunc{
		http.MethodGet: s.recognition,
	})
	s.route("/speech/synthesis", map[string]http.HandlerFunc{
		http.MethodPost: s.synthesize,
	})
	s.route(clientAssetPrefix, map[string]http.HandlerFunc{
		http.MethodGet: s.clientAsset,
	})
	s.route("/speech/api/v1/capability-contract", map[string]http.HandlerFunc{
		http.MethodGet: s.mgmt(s.capabilityContract),
	})
	s.route("/speech/api/v1/settings", map[string]http.HandlerFunc{
		http.MethodGet:   s.mgmt(s.getSettings),
		http.MethodPatch: s.mgmt(s.patchSettings),
	})
	s.route("/speech/api/v1/keyword-profiles", map[string]http.HandlerFunc{
		http.MethodGet: s.mgmt(s.listProfiles),
	})
	s.route("/speech/api/v1/keyword-profiles/{id}", map[string]http.HandlerFunc{
		http.MethodGet:    s.mgmt(s.getProfile),
		http.MethodPut:    s.mgmt(s.putProfile),
		http.MethodDelete: s.mgmt(s.deleteProfile),
	})
	s.mux.HandleFunc("/", s.notFound)
}

// mgmt requires the management token before running the handler.
func (s *Server) mgmt(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := requireAPIToken(r, s.cfg.APIToken); err != nil {
			s.writeError(w, err)
			return
		}
		handler(w, r)
	}
}

func (s *Server) notFound(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusNotFound, errorResponse{Error: "not_found"})
}

// writeError maps a handler error to the JSON error contract. Errors never
// echo request bodies, profiles, or tokens.
func (s *Server) writeError(w http.ResponseWriter, err error) {
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		s.writeJSON(w, apiErr.Status, errorResponse{Error: apiErr.Code})
		return
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		s.writeJSON(w, http.StatusRequestEntityTooLarge, errorResponse{Error: "payload_too_large"})
		return
	}
	s.logger.Error("request failed", "error", "internal_error")
	s.writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal_error"})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if payload == nil {
		w.WriteHeader(status)
		return
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		s.logger.Error("encode response failed", "error", "encode_failed", "status", status)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal_error"}`))
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(encoded)
}

// statusWriter records the response status for request logging.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(body)
}

// Unwrap, Flush, and Hijack keep streaming and protocol upgrades working
// through the logging wrapper (the recognition WebSocket in the next
// increment needs Hijack).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	return hijacker.Hijack()
}

// withLogging records method, path, status, and duration only. Bodies,
// profiles, tokens, audio, and transcripts are never logged.
func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(recorder, r)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		s.logger.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	})
}
