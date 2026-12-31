package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/metrics"
)

func TestHTTPServerErrorsWrapperCountsOnceAndExcludes4xx(t *testing.T) {
	e := newEnv(t)
	e.server.mux.HandleFunc("/metrics-panic", func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})
	e.server.mux.HandleFunc("/metrics-error", e.server.wrap(func(http.ResponseWriter, *http.Request) error {
		return errors.New("boom")
	}))
	e.server.mux.HandleFunc("/metrics-429", e.server.wrap(func(http.ResponseWriter, *http.Request) error {
		return apierr.New(429, "rate_limited")
	}))

	// Panic recovery writes one 500 and counts it once.
	recorder := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics-panic", nil))
	if recorder.Code != http.StatusInternalServerError || recorder.Body.String() != `{"error":"internal_error"}` {
		t.Fatalf("panic response = %d %q", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("panic cache-control = %q", recorder.Header().Get("Cache-Control"))
	}
	snapshot := e.server.counters.Snapshot()
	if snapshot.Requests != 1 || snapshot.HTTPServerErrors != 1 {
		t.Fatalf("panic counters = %+v", snapshot)
	}

	// Error-writer 500 counts once; unknown 404 and 429 do not count.
	recorder = httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics-error", nil))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("error response = %d %q", recorder.Code, recorder.Body.String())
	}
	recorder = httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("404 response = %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics-429", nil))
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("429 response = %d", recorder.Code)
	}
	snapshot = e.server.counters.Snapshot()
	if snapshot.Requests != 4 || snapshot.HTTPServerErrors != 2 || snapshot.RateLimited != 1 {
		t.Fatalf("counters = %+v", snapshot)
	}
}

func TestResponseStatusWriterUnwrapAndSingleStatus(t *testing.T) {
	underlying := httptest.NewRecorder()
	counters := &metrics.Counters{}
	writer := &responseStatusWriter{ResponseWriter: underlying, counters: counters}
	if writer.Unwrap() != underlying {
		t.Fatal("Unwrap did not return underlying writer")
	}
	if err := http.NewResponseController(writer).Flush(); err != nil {
		t.Fatalf("ResponseController.Flush through Unwrap failed: %v", err)
	}
	if !underlying.Flushed {
		t.Fatal("underlying writer was not flushed through Unwrap")
	}
	writer.WriteHeader(http.StatusInternalServerError)
	writer.WriteHeader(http.StatusInternalServerError)
	writer.WriteHeader(http.StatusTeapot)
	if writer.status != http.StatusInternalServerError {
		t.Fatalf("status = %d", writer.status)
	}
	if got := counters.HTTPServerErrors().Load(); got != 1 {
		t.Fatalf("httpServerErrors = %d, want 1", got)
	}
	_, _ = writer.Write([]byte("body"))
	if got := counters.HTTPServerErrors().Load(); got != 1 {
		t.Fatalf("httpServerErrors after write = %d, want 1", got)
	}
}

func TestPanicRecoveryLogsSafeEvent(t *testing.T) {
	e := newEnv(t)
	var logs strings.Builder
	e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	e.server.mux.HandleFunc("/metrics-panic-secret", func(http.ResponseWriter, *http.Request) {
		panic("SECRET_PANIC_VALUE_123")
	})
	recorder := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics-panic-secret", nil))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d", recorder.Code)
	}
	logged := logs.String()
	if !strings.Contains(logged, "request failed") || !strings.Contains(logged, "code=panic") {
		t.Fatalf("panic log missing safe event: %s", logged)
	}
	if strings.Contains(logged, "SECRET_PANIC_VALUE_123") || strings.Contains(logged, "boom") {
		t.Fatalf("panic log leaked panic value: %s", logged)
	}
}
