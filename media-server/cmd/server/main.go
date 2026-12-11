// Command server runs the shared media service.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/poster"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/variants"
)

// drainWindow covers the longest native image operation (30s variant encode,
// 20s ingest) plus in-flight HTTP writes; libvips calls cannot be cancelled.
const drainWindow = 45 * time.Second

// minUploadBytesPerSecond keeps the request deadline proportional to the
// upload cap, like the TypeScript server's requestTimeout.
const minUploadBytesPerSecond = 256 * 1024

func logLevel(name string) slog.Level {
	switch strings.ToLower(name) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func main() {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "media-server:", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(cfg.Port))
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))
	if cfg.APIToken == "" {
		fmt.Fprintln(os.Stderr, "media-server: MEDIA_API_TOKEN is not set; management API is disabled")
	}
	if authcontract.RequiresIntrospection() && cfg.AuthVerifierClientSecret == "" {
		fmt.Fprintln(os.Stderr, "media-server: AUTH_VERIFIER_CLIENT_SECRET is required when a capability purpose uses introspection")
		os.Exit(1)
	}
	if !poster.Available() {
		logger.Warn("ffmpeg/ffprobe not found; video uploads will be rejected with video_pipeline_unavailable")
	}

	variants.Startup()
	defer variants.Shutdown()

	verifier, err := authcap.New(authcap.Options{
		AuthServiceURL:      cfg.AuthServiceURL,
		JWKSURL:             cfg.AuthJWKSURL,
		ClockSkew:           time.Duration(cfg.AuthClockSkewSeconds) * time.Second,
		IntrospectionSecret: cfg.AuthVerifierClientSecret,
	})
	if err != nil {
		logger.Error("failed to build capability verifier", "err", err)
		os.Exit(1)
	}
	api, err := httpapi.New(cfg, verifier)
	if err != nil {
		logger.Error("failed to start", "err", err)
		os.Exit(1)
	}
	defer func() { _ = api.Close() }()
	api.SetLogger(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	api.StartMaintenance(ctx)

	readTimeout := time.Duration(maxInt64(
		int64(30*time.Second),
		int64(cfg.MaxUploadBytes/minUploadBytesPerSecond)*int64(time.Second),
	))
	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		IdleTimeout:       5 * time.Second,
	}

	go func() {
		logger.Info("listening", "addr", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server failed", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), drainWindow)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown failed", "err", err)
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// healthcheck probes the local /healthz endpoint and returns a process exit
// code for Docker's HEALTHCHECK.
func healthcheck(port int) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", port), nil)
	if err != nil {
		return 1
	}
	response, err := (&http.Client{}).Do(request)
	if err != nil {
		return 1
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
