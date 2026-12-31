// Command server runs the shared auth service.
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

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/httpapi"
)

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
		fmt.Fprintln(os.Stderr, "auth-server:", err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))
	// Container healthcheck without a shell or Node in the runtime image.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(cfg.Port))
	}
	if len(os.Args) > 1 && os.Args[1] == "keys" {
		os.Exit(runKeysCLI(cfg, os.Args[2:]))
	}
	syscall.Umask(0o007)
	if cfg.APIToken == "" {
		fmt.Fprintln(os.Stderr, "auth-server: AUTH_API_TOKEN is not set; management API is disabled")
	}

	server, err := httpapi.New(cfg)
	if err != nil {
		logger.Error("failed to start", "err", err)
		os.Exit(1)
	}
	defer func() { _ = server.Close() }()
	server.SetLogger(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server.StartMaintenance(ctx)

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// The auth API only accepts bounded JSON bodies, so a short overall
		// read deadline is enough to stop slow-body callers. Responses are
		// small JSON payloads; the write deadline matches the read deadline.
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  5 * time.Second,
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
	server.BeginDrain()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown failed", "err", err)
	}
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
