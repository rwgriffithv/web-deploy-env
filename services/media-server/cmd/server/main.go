// Command server runs the shared media service.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/httpapi"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/variants"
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
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "backup-hold":
			return runBackupHold(cfg, os.Args[2:])
		case "reconcile":
			return runReconcile(cfg, os.Args[2:])
		}
	}
	syscall.Umask(0o007)

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))
	if cfg.APIToken == "" {
		fmt.Fprintln(os.Stderr, "media-server: MEDIA_API_TOKEN is not set; management API is disabled")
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
	api.BeginDrain()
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
	// will not exit, skip database close and exit non-zero.
	httpErr := <-httpDone
	if httpErr != nil {
		logger.Error("http drain timed out; forcing close", "err", httpErr)
		_ = httpServer.Close()
		api.CancelHandlers()
		graceCtx, cancelGrace := context.WithTimeout(context.Background(), 5*time.Second)
		drained := api.WaitHandlers(graceCtx)
		cancelGrace()
		if !drained {
			logger.Error("http handlers did not exit; skipping database close")
			return 1
		}
	} else {
		waitCtx, cancelWait := context.WithTimeout(context.Background(), time.Second)
		drained := api.WaitHandlers(waitCtx)
		cancelWait()
		if !drained {
			logger.Error("http handlers still active after drain; skipping database close")
			return 1
		}
	}

	if err := api.CloseDB(); err != nil {
		logger.Error("close database failed", "err", err)
		exitCode = 1
	}
	return exitCode
}

func mediaDBConfig(cfg config.Config) store.DBConfig {
	return store.DBConfig{
		URL:               cfg.DatabaseURL,
		MaxOpenConns:      cfg.DatabaseMaxOpenConns,
		MaxIdleConns:      cfg.DatabaseMaxIdleConns,
		LockMaxConns:      cfg.DatabaseLockMaxConns,
		ConnMaxLifetime:   cfg.DatabaseConnMaxLifetime,
		ConnMaxIdleTime:   cfg.DatabaseConnMaxIdleTime,
		HealthCheckPeriod: cfg.DatabaseHealthCheckPeriod,
	}
}

func runBackupHold(cfg config.Config, args []string) int {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: media-server backup-hold {acquire|renew|release} --hold-id ID --owner OWNER [--ttl SECONDS]")
		return 2
	}
	action := args[0]
	holdID, owner, ttl := "", "", 600*time.Second
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--hold-id":
			i++
			if i < len(args) {
				holdID = args[i]
			}
		case "--owner":
			i++
			if i < len(args) {
				owner = args[i]
			}
		case "--ttl":
			i++
			if i < len(args) {
				if secs, err := strconv.Atoi(args[i]); err == nil && secs > 0 {
					ttl = time.Duration(secs) * time.Second
				} else if d, err := time.ParseDuration(args[i]); err == nil && d > 0 {
					ttl = d
				} else {
					fmt.Fprintln(os.Stderr, "invalid --ttl")
					return 2
				}
			}
		default:
			fmt.Fprintf(os.Stderr, "unknown argument: %s\n", args[i])
			return 2
		}
	}
	if holdID == "" || owner == "" {
		fmt.Fprintln(os.Stderr, "--hold-id and --owner are required")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// backup-hold does not run schema initialization; the serving stack owns it.
	db, err := store.OpenReadOnly(ctx, mediaDBConfig(cfg))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = db.Close() }()
	var expires time.Time
	switch action {
	case "acquire":
		expires, err = db.AcquireBackupHold(ctx, holdID, owner, ttl)
	case "renew":
		expires, err = db.RenewBackupHold(ctx, holdID, owner, ttl)
	case "release":
		var released bool
		released, err = db.ReleaseBackupHold(ctx, holdID, owner)
		if err == nil && !released {
			err = store.ErrBackupHoldLost
		}
		expires = time.Now()
	default:
		fmt.Fprintf(os.Stderr, "unknown backup-hold action: %s\n", action)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	payload, _ := json.Marshal(map[string]any{
		"action": action, "holdId": holdID, "owner": owner,
		"expiresAt": expires.UTC().Format(time.RFC3339Nano),
	})
	fmt.Println(string(payload))
	return 0
}

func runReconcile(cfg config.Config, args []string) int {
	report := false
	for _, arg := range args {
		if arg == "--report" {
			report = true
		} else {
			fmt.Fprintf(os.Stderr, "unknown reconcile argument: %s\n", arg)
			return 2
		}
	}
	if !report {
		fmt.Fprintln(os.Stderr, "usage: media-server reconcile --report")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	db, err := store.OpenReadOnly(ctx, mediaDBConfig(cfg))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = db.Close() }()
	storageRoot := storage.New(cfg.DataDir, cfg.TmpDir)
	type expectedFile struct {
		rel    string
		sha    string
		size   int64
		haveSz bool
	}
	expected := map[string]expectedFile{}
	blobs, err := db.ListAllBlobs(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, blob := range blobs {
		path, err := storageRoot.OriginalPath(blob.ID, blob.Ext)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		rel, err := storageRoot.OriginalRelPath(blob.ID, blob.Ext)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		_ = path
		expected[rel] = expectedFile{rel: rel, sha: blob.ID, size: blob.Size, haveSz: true}
	}
	derivatives, err := db.ListAllDerivatives(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, d := range derivatives {
		if d.Status != "ready" {
			continue
		}
		var rel string
		if d.PublishedPath != nil && *d.PublishedPath != "" {
			rel = *d.PublishedPath
		} else {
			rel, err = storageRoot.DerivativeRelPath(d.BlobID, d.Variant, d.Format)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		rel = strings.TrimPrefix(filepathToSlash(rel), "derivatives/")
		rel = "derivatives/" + rel
		ef := expectedFile{rel: rel}
		if d.SHA256 != nil {
			ef.sha = *d.SHA256
		}
		if d.Size != nil {
			ef.size = *d.Size
			ef.haveSz = true
		}
		expected[rel] = ef
	}
	drift := false
	reportDrift := func(kind, path string, detail string) {
		drift = true
		payload, _ := json.Marshal(map[string]string{"drift": kind, "path": path, "detail": detail})
		fmt.Println(string(payload))
	}
	for rel, ef := range expected {
		full := filepathJoin(cfg.DataDir, rel)
		info, statErr := os.Stat(full)
		if errors.Is(statErr, os.ErrNotExist) {
			reportDrift("missing", rel, "expected durable file is missing")
			continue
		}
		if statErr != nil {
			reportDrift("error", rel, statErr.Error())
			continue
		}
		if info.Size() != ef.size && (ef.haveSz || ef.sha != "") {
			if ef.haveSz {
				reportDrift("size", rel, fmt.Sprintf("expected %d bytes, got %d", ef.size, info.Size()))
			}
		}
		if ef.sha != "" {
			actual, err := hashFile(full)
			if err != nil {
				reportDrift("error", rel, err.Error())
			} else if actual != ef.sha {
				reportDrift("hash", rel, "stored sha256 does not match content")
			}
		}
	}
	seen := map[string]bool{}
	if _, err := os.Stat(cfg.DataDir); err == nil {
		_ = walkFiles(cfg.DataDir, func(rel string, info os.FileInfo) error {
			if strings.HasPrefix(rel, "tmp/") || strings.HasPrefix(rel, "derivatives/") && strings.HasSuffix(rel, ".staged") {
				return nil
			}
			if _, ok := expected[rel]; !ok {
				// token-unique stale published derivative or orphan original
				reportDrift("orphan", rel, "file has no referenced database row")
			}
			seen[rel] = true
			return nil
		})
	}
	_ = seen
	summary, _ := json.Marshal(map[string]any{"drift": drift, "expected": len(expected)})
	fmt.Println(string(summary))
	if drift {
		return 1
	}
	return 0
}

func filepathToSlash(p string) string { return strings.ReplaceAll(p, "\\", "/") }
func filepathJoin(base, rel string) string {
	return strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(rel, "/")
}

func walkFiles(root string, visit func(string, os.FileInfo) error) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var walk func(prefix string, dir string) error
	walk = func(prefix, dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			full := dir + "/" + e.Name()
			rel := e.Name()
			if prefix != "" {
				rel = prefix + "/" + e.Name()
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			if info.IsDir() {
				if err := walk(rel, full); err != nil {
					return err
				}
			} else if err := visit(rel, info); err != nil {
				return err
			}
		}
		return nil
	}
	_ = entries
	return walk("", root)
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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
