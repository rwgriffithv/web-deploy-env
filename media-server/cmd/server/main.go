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
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/variants"
)

// drainWindow covers the longest native transform/ingest operation plus
// in-flight HTTP writes; libvips calls cannot be cancelled. Workers are
// cancelled concurrently so long drains do not delay ffmpeg cancellation.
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
	os.Exit(run())
}

func run() int {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "media-server:", err)
		return 1
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		return healthcheck(cfg.Port)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))
	if cfg.APIToken == "" {
		fmt.Fprintln(os.Stderr, "media-server: MEDIA_API_TOKEN is not set; management API is disabled")
	}
	if authcontract.RequiresIntrospection() && cfg.AuthVerifierClientSecret == "" {
		fmt.Fprintln(os.Stderr, "media-server: AUTH_VERIFIER_CLIENT_SECRET is required when a capability purpose uses introspection")
		return 1
	}

	variants.Startup()
	defer variants.Shutdown()
	if !variants.Available() {
		logger.Warn("libvips image pipeline unavailable; image transforms will be rejected with image_pipeline_unavailable")
	}

	verifier, err := authcap.New(authcap.Options{
		AuthServiceURL:      cfg.AuthServiceURL,
		JWKSURL:             cfg.AuthJWKSURL,
		ClockSkew:           time.Duration(cfg.AuthClockSkewSeconds) * time.Second,
		IntrospectionSecret: cfg.AuthVerifierClientSecret,
	})
	if err != nil {
		logger.Error("failed to build capability verifier", "err", err)
		return 1
	}
	api, err := httpapi.New(cfg, verifier)
	if err != nil {
		logger.Error("failed to start", "err", err)
		return 1
	}
	api.SetLogger(logger)

	caps := api.Capabilities()
	if len(caps.Errors) > 0 || !caps.Video || !caps.Audio {
		logger.Warn("media pipeline capability check",
			"video", caps.Video, "audio", caps.Audio, "hdr", caps.HDR,
			"errors", strings.Join(caps.Errors, "; "))
	} else if !caps.HDR {
		logger.Warn("optional HDR tone-map filters unavailable; HDR inputs will be rejected with video_hdr_unsupported")
	}

	backgroundCtx, cancelBackground := context.WithCancel(context.Background())
	defer cancelBackground()
	api.StartMaintenance(backgroundCtx)
	if err := api.StartWorkers(backgroundCtx); err != nil {
		logger.Error("failed to start derivative workers", "err", err)
		api.StopMaintenance()
		_ = api.CloseDB()
		return 1
	}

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
	serveDone := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", httpServer.Addr)
		serveDone <- httpServer.ListenAndServe()
	}()

	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	exitCode := 0
	select {
	case <-signalCtx.Done():
	case serveErr := <-serveDone:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Error("server failed", "err", serveErr)
			exitCode = 1
		}
	}

	logger.Info("shutting down")
	// 1. Stop accepting new work and start the bounded HTTP drain concurrently
	// with worker cancellation.
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainWindow)
	defer cancelDrain()
	httpDone := make(chan error, 1)
	go func() { httpDone <- httpServer.Shutdown(drainCtx) }()

	// 2. Stop maintenance, cancel worker contexts (killing active ffmpeg
	// children), wait for workers, and reset interrupted rows on a fresh
	// short context.
	api.StopMaintenance()
	cancelBackground()
	resetCtx, cancelReset := context.WithTimeout(context.Background(), 5*time.Second)
	workerErr := api.ShutdownJobs(resetCtx)
	cancelReset()
	if workerErr != nil {
		logger.Error("derivative worker shutdown failed", "err", workerErr)
		exitCode = 1
	}

	// 3. Wait for the HTTP drain. On timeout force-close connections, cancel
	// handler base contexts, and wait for a bounded grace. If handlers still
	// will not exit, skip SQLite close and exit non-zero.
	httpErr := <-httpDone
	if httpErr != nil {
		logger.Error("http drain timed out; forcing close", "err", httpErr)
		_ = httpServer.Close()
		api.CancelHandlers()
		graceCtx, cancelGrace := context.WithTimeout(context.Background(), 5*time.Second)
		drained := api.WaitHandlers(graceCtx)
		cancelGrace()
		if !drained {
			logger.Error("http handlers did not exit; skipping SQLite close")
			return 1
		}
	} else {
		waitCtx, cancelWait := context.WithTimeout(context.Background(), time.Second)
		drained := api.WaitHandlers(waitCtx)
		cancelWait()
		if !drained {
			logger.Error("http handlers still active after drain; skipping SQLite close")
			return 1
		}
	}

	if err := api.CloseDB(); err != nil {
		logger.Error("close database failed", "err", err)
		exitCode = 1
	}
	return exitCode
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
