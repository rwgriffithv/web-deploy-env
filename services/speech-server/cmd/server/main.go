// Command server runs the shared speech service. It owns process wiring only:
// configuration, the config database, model validation and loading, phrase
// profile loading, and the HTTP listener.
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

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/models"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/recognizer"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/session"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/tts"
)

const (
	healthcheckTimeout = 5 * time.Second
	shutdownTimeout    = 15 * time.Second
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
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "speech-server:", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(cfg.Port))
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))
	if cfg.APIToken == "" {
		logger.Warn("management API disabled: SPEECH_API_TOKEN is not set")
	}
	if err := run(cfg, logger); err != nil {
		logger.Error("speech server failed", "err", err)
		os.Exit(1)
	}
}

// run starts every dependency in the documented order and serves until
// SIGINT/SIGTERM. A stored enabled profile that no longer validates fails
// startup with its ID and a stable reason; a model load failure is fatal.
func run(cfg config.Config, logger *slog.Logger) error {
	syscall.Umask(0o007)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(ctx, store.Options{
		URL:               cfg.DatabaseURL,
		MaxOpenConns:      cfg.DatabaseMaxOpenConns,
		MaxIdleConns:      cfg.DatabaseMaxIdleConns,
		LockMaxConns:      cfg.DatabaseLockMaxConns,
		ConnMaxLifetime:   cfg.DatabaseConnMaxLifetime,
		ConnMaxIdleTime:   cfg.DatabaseConnMaxIdleTime,
		HealthCheckPeriod: cfg.DatabaseHealthCheckPeriod,
	})
	if err != nil {
		return fmt.Errorf("open config database: %w", err)
	}
	defer func() { _ = db.Close() }()

	policy, err := settings.NewWithOptions(ctx, db, cfg, settings.Options{Logger: logger})
	if err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	defer policy.Close()

	asrModels, err := models.ValidateASR(cfg.ASRModelDir)
	if err != nil {
		return err
	}

	profileService, err := profiles.New(db)
	if err != nil {
		return err
	}
	if err := policy.SetProfileApplier(profileService.ApplyStored); err != nil {
		var loadErr *profiles.LoadError
		if errors.As(err, &loadErr) {
			logger.Error("phrase profile is invalid",
				"profile", loadErr.ID, "reason", loadErr.Reason)
			return fmt.Errorf("load phrase profiles: invalid stored profile")
		}
		return fmt.Errorf("load phrase profiles: %w", err)
	}

	engine, err := recognizer.New(recognizer.Config{
		ASR:              asrModels,
		ModelThreads:     cfg.ModelThreads,
		ASREndpointRule1: cfg.ASREndpointRule1,
		ASREndpointRule2: cfg.ASREndpointRule2,
		ASREndpointRule3: cfg.ASREndpointRule3,
	})
	if err != nil {
		return fmt.Errorf("load speech models: %w", err)
	}
	defer engine.Close()

	manager, err := session.NewManager(policy)
	if err != nil {
		return err
	}
	registry := authcap.NewRegistry()

	ttsEngine, err := tts.New(tts.Config{
		ModelDir:         cfg.TTSModelDir,
		VoiceID:          cfg.TTSVoiceID,
		Threads:          cfg.TTSThreads,
		SentenceMaxChars: cfg.TTSSentenceMaxChars,
	})
	if err != nil {
		return fmt.Errorf("load TTS model: %w", err)
	}
	defer ttsEngine.Close()

	// One exposed contract value is computed after TTS loading and passed to
	// both the verifier and the HTTP server. A failed TTS load above remains
	// fatal; there is no degraded runtime mode.
	exposed := authcontract.ExposedContract(ttsEngine != nil)
	verifier, err := authcap.New(authcap.Options{
		Contract:       exposed,
		AuthServiceURL: cfg.AuthServiceURL,
		JWKSURL:        cfg.AuthJWKSURL,
		Audience:       cfg.AuthAudience,
	})
	if err != nil {
		return fmt.Errorf("build capability verifier: %w", err)
	}

	api, err := httpapi.New(httpapi.Deps{
		Config:   cfg,
		Store:    db,
		Settings: policy,
		Profiles: profileService,
		Logger:   logger,
		Contract: exposed,
		Verifier: verifier,
		Engine:   engine,
		Manager:  manager,
		Registry: registry,
		Claims:   db,
		TTS:      ttsEngine,
	})
	if err != nil {
		return err
	}
	defer api.Close()

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", httpServer.Addr)
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP: %w", err)
		}
		return nil
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	// Cancel long-lived recognition connections and in-flight synthesis
	// before draining the HTTP server, so neither can pin shutdown.
	api.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown HTTP server: %w", err)
	}
	return nil
}

// healthcheck probes the loopback readiness endpoint for Docker's HEALTHCHECK.
// It exits 0 only on HTTP 200.
func healthcheck(port int) int {
	return probe(fmt.Sprintf("http://127.0.0.1:%d/speech/healthz", port))
}

// probe performs one readiness request. It is separate from healthcheck so
// tests can point it at an httptest server.
func probe(url string) int {
	ctx, cancel := context.WithTimeout(context.Background(), healthcheckTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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
