// Command server runs the shared message service.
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

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/email"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/httpapi"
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
	os.Exit(run())
}

func run() int {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "message-server:", err)
		return 1
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		return healthcheck(cfg.Port)
	}
	syscall.Umask(0o007)

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))

	verifier, err := authcap.New(authcap.Options{
		AuthServiceURL: cfg.AuthServiceURL,
		JWKSURL:        cfg.AuthJWKSURL,
		ClockSkew:      time.Duration(cfg.AuthClockSkewSeconds) * time.Second,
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

	var sender email.Sender
	if cfg.SMTP.Enabled() {
		smtpSender, err := email.NewSMTP(email.SMTPOptions{
			Host:     cfg.SMTP.Host,
			Port:     cfg.SMTP.Port,
			Username: cfg.SMTP.Username,
			Password: cfg.SMTP.Password,
			From:     cfg.SMTP.From,
			TLSMode:  cfg.SMTP.TLSMode,
		})
		if err != nil {
			logger.Error("invalid SMTP configuration", "err", err)
			_ = api.CloseDB()
			return 1
		}
		sender = smtpSender
	} else {
		logger.Warn("SMTP is not configured; address writes return email_disabled")
	}

	backgroundCtx, cancelBackground := context.WithCancel(context.Background())
	defer cancelBackground()
	api.StartWorkers(backgroundCtx, sender)
	api.StartMaintenance(backgroundCtx)

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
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
	api.BeginDrain()
	// Compose allows 60 s stop grace: 10 s HTTP drain, 40 s worker wait
	// (35 s in-flight operation), and 10 s maintenance shutdown covering the
	// bounded GC pass/cleanup in order.
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 10*time.Second)
	httpErr := httpServer.Shutdown(httpCtx)
	cancelHTTP()
	if httpErr != nil {
		logger.Error("http drain timed out; forcing close", "err", httpErr)
		_ = httpServer.Close()
		exitCode = 1
	}

	workerCtx, cancelWorker := context.WithTimeout(context.Background(), 40*time.Second)
	if err := api.ShutdownWorkers(workerCtx); err != nil {
		logger.Error("email worker shutdown failed", "err", err)
		exitCode = 1
	}
	cancelWorker()

	maintCtx, cancelMaint := context.WithTimeout(context.Background(), 10*time.Second)
	maintErr := api.ShutdownMaintenance(maintCtx)
	cancelMaint()
	cancelBackground()
	if code := finishDatabaseShutdown(api, maintErr, logger); code != 0 {
		return code
	}
	return exitCode
}

type databaseCloser interface {
	CloseDB() error
}

// finishDatabaseShutdown returns nonzero without closing the database when
// maintenance shutdown failed. A GC executor may still be writing through the
// DB handle, so CloseDB is skipped to let Compose stop grace/process exit end
// remaining work rather than racing in-flight GC writes.
func finishDatabaseShutdown(database databaseCloser, maintErr error, logger *slog.Logger) int {
	if maintErr != nil {
		logger.Error("maintenance shutdown failed", "err", maintErr)
		return 1
	}
	if err := database.CloseDB(); err != nil {
		logger.Error("close database failed", "err", err)
		return 1
	}
	return 0
}

// healthcheck probes the local /healthz endpoint and returns a process exit
// code for Docker's HEALTHCHECK.
func healthcheck(port int) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(
		ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", port), nil)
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
