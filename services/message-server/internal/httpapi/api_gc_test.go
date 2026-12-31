package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func waitForGcTerminalRow(t *testing.T, e *env) *store.GcRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := e.server.db.GetGcRun(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if row != nil && row.State != store.GcStateRunning {
			return row
		}
		if time.Now().After(deadline) {
			t.Fatalf("gc row did not reach terminal state: %+v", row)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAdminGCStatusTriggerShapesAndRateLimit(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_GC": "1"})
	response, payload := e.anonymous(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodPut, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc?x=1", nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")

	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("empty status = %d %s", response.StatusCode, payload)
	}
	initial := decodeJSON(t, payload)
	wantKeys(t, "initialStatus", initial, "run")
	if initial["run"] != nil {
		t.Fatalf("initial run = %v, want null", initial["run"])
	}

	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("trigger = %d %s", response.StatusCode, payload)
	}
	triggered := decodeJSON(t, payload)
	wantKeys(t, "triggered", triggered, "run")
	run := triggered["run"].(map[string]any)
	wantKeys(t, "triggered run", run,
		"runId", "trigger", "state", "startedAt", "updatedAt", "finishedAt", "errorCode", "result")
	if run["trigger"] != "manual" || run["state"] != "running" || run["finishedAt"] != nil ||
		run["errorCode"] != nil || run["runId"] == "" {
		t.Fatalf("triggered run = %v", run)
	}
	wantKeys(t, "triggered result", run["result"].(map[string]any),
		"deliveriesPurged", "messagesPurged", "emailJobsPurged", "audiencesPurged",
		"tombstonesCreated", "tombstonesPurged", "verificationHashesCleared",
		"moderationWarningsPurged", "moderationEventsPurged")
	if _, present := run["hasMore"]; present {
		t.Fatalf("triggered run exposed hasMore: %v", run)
	}

	terminal := e.triggerGCWait(t)
	wantKeys(t, "terminal run", terminal,
		"runId", "trigger", "state", "startedAt", "updatedAt", "finishedAt", "errorCode", "result")
	if terminal["state"] != "completed" || terminal["errorCode"] != nil ||
		terminal["finishedAt"] == nil || terminal["runId"] != run["runId"] {
		t.Fatalf("terminal run = %v", terminal)
	}
	if terminal["updatedAt"].(float64) < terminal["startedAt"].(float64) ||
		terminal["finishedAt"].(float64) < terminal["startedAt"].(float64) {
		t.Fatalf("terminal timestamps = %v", terminal)
	}
	counters := e.server.counters.Snapshot()
	if counters.GcStarted != 1 || counters.GcCompleted != 1 || counters.GcFailed != 0 || counters.GcInterrupted != 0 {
		t.Fatalf("gc counters = %+v", counters)
	}
	row, err := e.server.db.GetGcRun(context.Background())
	if err != nil || row == nil || row.LastCompletedAt == nil ||
		*row.LastCompletedAt != *row.FinishedAt {
		t.Fatalf("durable row last_completed_at = %+v, %v", row, err)
	}

	// Status GET is not rate limited and returns the same durable run.
	for i := 0; i < 3; i++ {
		response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d %s", response.StatusCode, payload)
		}
		status := decodeJSON(t, payload)["run"].(map[string]any)
		if status["runId"] != terminal["runId"] || status["state"] != "completed" {
			t.Fatalf("status run = %v", status)
		}
	}
	// The new run consumed the single GC rate-limit token.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 429, "rate_limited")
	if counters = e.server.counters.Snapshot(); counters.HTTPServerErrors != 0 || counters.RateLimited != 1 {
		t.Fatalf("rate limit counters = %+v", counters)
	}
}

func TestAdminGCActiveTriggerReturnsCurrentRunWithoutConsumingBucket(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_GC": "1"})
	now := e.clock.Unix()
	activeRun, err := e.server.db.BeginGcRun(context.Background(), "active-run", store.GcTriggerManual, now)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := e.server.gc
	coordinator.mu.Lock()
	coordinator.ctx, coordinator.cancel = context.WithCancel(context.Background())
	done := make(chan struct{})
	coordinator.active = &gcActiveRun{runID: activeRun.RunID, done: done}
	coordinator.mu.Unlock()
	t.Cleanup(func() {
		_ = e.server.ShutdownMaintenance(context.Background())
	})

	response, payload := e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("active trigger = %d %s", response.StatusCode, payload)
	}
	run := decodeJSON(t, payload)["run"].(map[string]any)
	if run["runId"] != "active-run" || run["state"] != "running" {
		t.Fatalf("active trigger run = %v", run)
	}
	if counters := e.server.counters.Snapshot(); counters.GcStarted != 0 || counters.RateLimited != 0 {
		t.Fatalf("active trigger counters = %+v", counters)
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["run"].(map[string]any)["runId"] != "active-run" {
		t.Fatalf("active status = %d %s", response.StatusCode, payload)
	}

	if _, err := e.server.db.CompleteGcRun(context.Background(), "active-run", store.GcResult{}, now+1); err != nil {
		t.Fatal(err)
	}
	coordinator.mu.Lock()
	coordinator.active = nil
	coordinator.mu.Unlock()
	close(done)

	// The active-trigger response did not burn the single token, so a new run starts.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("new trigger after active = %d %s", response.StatusCode, payload)
	}
	if runID := decodeJSON(t, payload)["run"].(map[string]any)["runId"]; runID == "active-run" || runID == "" {
		t.Fatalf("new trigger reused run id %v", runID)
	}
	waitForGcTerminalRow(t, e)
	if counters := e.server.counters.Snapshot(); counters.GcStarted != 1 || counters.GcCompleted != 1 {
		t.Fatalf("new run counters = %+v", counters)
	}
}

func TestStartupAndLazyGcReconciliation(t *testing.T) {
	t.Run("lazy status reconciles stale running row once", func(t *testing.T) {
		e := newEnv(t)
		now := e.clock.Unix()
		if _, err := e.server.db.BeginGcRun(context.Background(), "stale-run", store.GcTriggerPeriodic, now); err != nil {
			t.Fatal(err)
		}
		if err := e.server.db.UpdateGcRunProgress(context.Background(), "stale-run",
			store.GcResult{MessagesPurged: 4}, now+10); err != nil {
			t.Fatal(err)
		}
		e.clock = e.clock.Add(20 * time.Second)
		response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d %s", response.StatusCode, payload)
		}
		run := decodeJSON(t, payload)["run"].(map[string]any)
		if run["state"] != "interrupted" || run["errorCode"] != "interrupted" ||
			run["finishedAt"] == nil || run["result"].(map[string]any)["messagesPurged"] != float64(4) {
			t.Fatalf("reconciled run = %v", run)
		}
		if counters := e.server.counters.Snapshot(); counters.GcInterrupted != 1 {
			t.Fatalf("reconcile counters = %+v", counters)
		}
		response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("second status = %d %s", response.StatusCode, payload)
		}
		if counters := e.server.counters.Snapshot(); counters.GcInterrupted != 1 {
			t.Fatalf("repeated status reconcile counters = %+v", counters)
		}
	})

	t.Run("startup reconciles durable running row", func(t *testing.T) {
		dir := t.TempDir()
		values := map[string]string{
			"MESSAGE_DATA_DIR":   filepath.Join(dir, "message"),
			"MESSAGE_DB_PATH":    filepath.Join(dir, "message", "db", "message.db"),
			"MESSAGE_API_TOKEN":  testAPIToken,
			"MESSAGE_CURSOR_KEY": testCursorKey,
			"PUBLIC_ORIGIN":      "https://app.example",
			"LOG_LEVEL":          "error",
		}
		cfg, err := config.Load(func(name string) string { return values[name] })
		if err != nil {
			t.Fatal(err)
		}
		seed, err := store.Open(cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := seed.BeginGcRun(context.Background(), "startup-stale", store.GcTriggerManual, 1); err != nil {
			t.Fatal(err)
		}
		if err := seed.UpdateGcRunProgress(context.Background(), "startup-stale",
			store.GcResult{EmailJobsPurged: 3}, 5); err != nil {
			t.Fatal(err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		auth := authcaptest.New(t)
		server, err := New(cfg, authcap.ServiceVerifier(auth.Verifier))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = server.CloseDB() }()
		row, err := server.db.GetGcRun(context.Background())
		if err != nil || row == nil || row.State != store.GcStateInterrupted ||
			row.ErrorCode == nil || *row.ErrorCode != store.GcErrorCodeInterrupted ||
			row.Result.EmailJobsPurged != 3 || row.FinishedAt == nil {
			t.Fatalf("startup reconciled row = %+v, %v", row, err)
		}
		if counters := server.counters.Snapshot(); counters.GcInterrupted != 1 {
			t.Fatalf("startup reconcile counters = %+v", counters)
		}
	})

	t.Run("startup fails and closes db when durable reconciliation cannot commit", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "message", "db", "message.db")
		values := map[string]string{
			"MESSAGE_DATA_DIR":   filepath.Join(dir, "message"),
			"MESSAGE_DB_PATH":    dbPath,
			"MESSAGE_API_TOKEN":  testAPIToken,
			"MESSAGE_CURSOR_KEY": testCursorKey,
			"PUBLIC_ORIGIN":      "https://app.example",
			"LOG_LEVEL":          "error",
		}
		cfg, err := config.Load(func(name string) string { return values[name] })
		if err != nil {
			t.Fatal(err)
		}
		seed, err := store.Open(cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := seed.BeginGcRun(context.Background(), "startup-blocked", store.GcTriggerManual, 1); err != nil {
			_ = seed.Close()
			t.Fatal(err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", "file:"+cfg.DBPath+"?_txlock=immediate")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`CREATE TRIGGER block_gc_reconcile BEFORE UPDATE ON gc_run_state
			BEGIN SELECT RAISE(ABORT, 'reconcile blocked'); END`); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}

		auth := authcaptest.New(t)
		server, err := New(cfg, authcap.ServiceVerifier(auth.Verifier))
		if err == nil || server != nil {
			if server != nil {
				_ = server.CloseDB()
			}
			t.Fatal("New succeeded despite reconciliation failure")
		}
		if !strings.Contains(err.Error(), "gc run reconciliation") {
			t.Fatalf("reconciliation error = %v", err)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, statErr := os.Stat(dbPath + suffix); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("database sidecar %s still present after failed startup: %v", suffix, statErr)
			}
		}
	})
}

func TestPeriodicGcSchedulingAndDurableLastCompleted(t *testing.T) {
	e := newEnv(t)
	coordinator := e.server.gc
	setInterval := func(hours int) {
		t.Helper()
		ctx := context.Background()
		if _, err := e.server.settings.Update(ctx, settings.Patch{"gc_interval_hours": float64(hours)}); err != nil {
			t.Fatal(err)
		}
	}
	setInterval(1)

	// First tick is due because last_completed_at is NULL.
	coordinator.periodicTick(context.Background())
	first := waitForGcTerminalRow(t, e)
	if first.Trigger != store.GcTriggerPeriodic || first.State != store.GcStateCompleted ||
		first.LastCompletedAt == nil {
		t.Fatalf("first periodic run = %+v", first)
	}
	if counters := e.server.counters.Snapshot(); counters.GcStarted != 1 || counters.GcCompleted != 1 {
		t.Fatalf("first periodic counters = %+v", counters)
	}

	// Not due before the interval; exactly at the boundary is due.
	coordinator.periodicTick(context.Background())
	unchanged, err := e.server.db.GetGcRun(context.Background())
	if err != nil || unchanged == nil || unchanged.RunID != first.RunID {
		t.Fatalf("not-due periodic tick changed run: %+v, %v", unchanged, err)
	}
	e.clock = e.clock.Add(3599 * time.Second)
	coordinator.periodicTick(context.Background())
	unchanged, _ = e.server.db.GetGcRun(context.Background())
	if unchanged.RunID != first.RunID {
		t.Fatalf("early periodic tick started a run: %+v", unchanged)
	}
	e.clock = e.clock.Add(time.Second)
	coordinator.periodicTick(context.Background())
	second := waitForGcTerminalRow(t, e)
	if second.RunID == first.RunID || second.State != store.GcStateCompleted {
		t.Fatalf("boundary periodic run = %+v", second)
	}

	// Interval 0 disables automatic triggers but manual triggers still work.
	setInterval(0)
	e.clock = e.clock.Add(48 * time.Hour)
	coordinator.periodicTick(context.Background())
	unchanged, _ = e.server.db.GetGcRun(context.Background())
	if unchanged.RunID != second.RunID {
		t.Fatalf("disabled periodic tick started a run: %+v", unchanged)
	}
	if _, err := e.server.StartOrGet(store.GcTriggerManual); err != nil {
		t.Fatal(err)
	}
	manual := waitForGcTerminalRow(t, e)
	if manual.RunID == second.RunID || manual.Trigger != store.GcTriggerManual ||
		manual.State != store.GcStateCompleted || manual.LastCompletedAt == nil {
		t.Fatalf("manual run while periodic disabled = %+v", manual)
	}

	// A failed run does not update last_completed_at and is retried on the next
	// tick after the interval is re-enabled.
	setInterval(1)
	failedStart := e.clock.Unix()
	failed, err := e.server.db.BeginGcRun(context.Background(), "failed-run", store.GcTriggerPeriodic, failedStart)
	if err != nil {
		t.Fatal(err)
	}
	if failed.LastCompletedAt == nil || *failed.LastCompletedAt != *manual.LastCompletedAt {
		t.Fatalf("failed run begin last_completed_at = %+v, want %d", failed, *manual.LastCompletedAt)
	}
	if _, err := e.server.db.FailGcRun(context.Background(), "failed-run", store.GcResult{}, failedStart+1); err != nil {
		t.Fatal(err)
	}
	e.clock = e.clock.Add(time.Hour)
	coordinator.periodicTick(context.Background())
	retried := waitForGcTerminalRow(t, e)
	if retried.RunID == "failed-run" || retried.State != store.GcStateCompleted ||
		retried.Trigger != store.GcTriggerPeriodic {
		t.Fatalf("periodic retry after failed run = %+v", retried)
	}

	// A stale running row is reconciled by the tick and retried on the next
	// tick rather than restarted immediately.
	staleStart := e.clock.Unix()
	if _, err := e.server.db.BeginGcRun(context.Background(), "stale-periodic", store.GcTriggerPeriodic, staleStart); err != nil {
		t.Fatal(err)
	}
	coordinator.periodicTick(context.Background())
	reconciled, _ := e.server.db.GetGcRun(context.Background())
	if reconciled.State != store.GcStateInterrupted || reconciled.RunID != "stale-periodic" {
		t.Fatalf("stale periodic reconcile = %+v", reconciled)
	}
	e.clock = e.clock.Add(time.Hour)
	coordinator.periodicTick(context.Background())
	afterStale := waitForGcTerminalRow(t, e)
	if afterStale.RunID == "stale-periodic" || afterStale.State != store.GcStateCompleted {
		t.Fatalf("run after stale reconcile = %+v", afterStale)
	}
}

func TestGcExecutorMetricsFailureInterruptAndPanicRecovery(t *testing.T) {
	t.Run("non-context error marks failed with safe log", func(t *testing.T) {
		e := newEnv(t)
		var logs strings.Builder
		e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		if _, err := e.server.db.BeginGcRun(context.Background(), "active", store.GcTriggerManual, e.clock.Unix()); err != nil {
			t.Fatal(err)
		}
		// Dropping a table used by a later stage forces a non-context DB error.
		rawDB, err := sql.Open("sqlite", "file:"+e.cfg.DBPath+"?_txlock=immediate")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(`DROP TABLE idempotency_tombstones`); err != nil {
			_ = rawDB.Close()
			t.Fatal(err)
		}
		if err := rawDB.Close(); err != nil {
			t.Fatal(err)
		}
		response, payload := e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
		if response.StatusCode != http.StatusAccepted {
			t.Fatalf("trigger = %d %s", response.StatusCode, payload)
		}
		waitForGcTerminalRow(t, e)
		row, err := e.server.db.GetGcRun(context.Background())
		if err != nil || row == nil || row.State != store.GcStateFailed ||
			row.ErrorCode == nil || *row.ErrorCode != store.GcErrorCodeFailure || row.FinishedAt == nil {
			t.Fatalf("failed run = %+v, %v", row, err)
		}
		counters := e.server.counters.Snapshot()
		if counters.GcStarted != 1 || counters.GcFailed != 1 || counters.GcCompleted != 0 {
			t.Fatalf("failed run counters = %+v", counters)
		}
		logged := logs.String()
		if !strings.Contains(logged, "gc run failed") || !strings.Contains(logged, "gc_error") {
			t.Fatalf("failure log missing event: %s", logged)
		}
		if strings.Contains(logged, "no such table") || strings.Contains(logged, "idempotency_tombstones") {
			t.Fatalf("failure log leaked raw DB error: %s", logged)
		}
	})

	t.Run("interrupt terminal write updates row and metric", func(t *testing.T) {
		e := newEnv(t)
		activeRun, err := e.server.db.BeginGcRun(context.Background(), "interrupt-run", store.GcTriggerManual, e.clock.Unix())
		if err != nil {
			t.Fatal(err)
		}
		coordinator := e.server.gc
		done := make(chan struct{})
		active := &gcActiveRun{runID: activeRun.RunID, done: done}
		coordinator.interruptRun(active, store.GcTriggerManual, store.GcResult{MessagesPurged: 2})
		row, err := e.server.db.GetGcRun(context.Background())
		if err != nil || row == nil || row.State != store.GcStateInterrupted ||
			row.ErrorCode == nil || *row.ErrorCode != store.GcErrorCodeInterrupted ||
			row.Result.MessagesPurged != 2 {
			t.Fatalf("interrupted row = %+v, %v", row, err)
		}
		if counters := e.server.counters.Snapshot(); counters.GcInterrupted != 1 {
			t.Fatalf("interrupt counters = %+v", counters)
		}
		close(done)
	})

	t.Run("panic recovered marks failed and logs safely", func(t *testing.T) {
		e := newEnv(t)
		var logs strings.Builder
		e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		activeRun, err := e.server.db.BeginGcRun(context.Background(), "panic-run", store.GcTriggerManual, e.clock.Unix())
		if err != nil {
			t.Fatal(err)
		}
		coordinator := e.server.gc
		active := &gcActiveRun{runID: activeRun.RunID, done: make(chan struct{})}
		coordinator.mu.Lock()
		coordinator.active = active
		coordinator.mu.Unlock()
		var nilCtx context.Context
		coordinator.execute(nilCtx, active, store.GcTriggerManual, store.GcPolicy{}, e.clock.Unix())
		row, err := e.server.db.GetGcRun(context.Background())
		if err != nil || row == nil || row.State != store.GcStateFailed ||
			row.ErrorCode == nil || *row.ErrorCode != store.GcErrorCodeFailure {
			t.Fatalf("panic run row = %+v, %v", row, err)
		}
		if counters := e.server.counters.Snapshot(); counters.GcFailed != 1 {
			t.Fatalf("panic counters = %+v", counters)
		}
		if !strings.Contains(logs.String(), "gc run panicked") {
			t.Fatalf("panic log missing event: %s", logs.String())
		}
		select {
		case <-active.done:
		default:
			t.Fatal("panic recovery did not close active done channel")
		}
		coordinator.mu.Lock()
		activeStillSet := coordinator.active != nil
		coordinator.mu.Unlock()
		if activeStillSet {
			t.Fatal("panic recovery did not clear active run")
		}
	})

	t.Run("terminal CAS failure logs safe event without metric increment", func(t *testing.T) {
		e := newEnv(t)
		var logs strings.Builder
		e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
		now := e.clock.Unix()
		if _, err := e.server.db.BeginGcRun(context.Background(), "cas-run", store.GcTriggerManual, now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.server.db.CompleteGcRun(context.Background(), "cas-run", store.GcResult{}, now+1); err != nil {
			t.Fatal(err)
		}
		active := &gcActiveRun{runID: "cas-run", done: make(chan struct{})}
		e.server.gc.failRun(active, store.GcTriggerManual, store.GcResult{})
		if counters := e.server.counters.Snapshot(); counters.GcFailed != 0 {
			t.Fatalf("terminal CAS failure counters = %+v", counters)
		}
		if !strings.Contains(logs.String(), "gc terminal update failed") ||
			!strings.Contains(logs.String(), "cas_failed") {
			t.Fatalf("terminal CAS failure logs = %s", logs.String())
		}
	})
}

func TestMaintenanceStartShutdownRetryAndRestart(t *testing.T) {
	e := newEnv(t)
	if _, err := e.server.settings.Update(context.Background(), settings.Patch{"gc_interval_hours": "0"}); err != nil {
		t.Fatal(err)
	}
	e.server.gcPoll = time.Millisecond
	e.server.StartMaintenance(context.Background())
	e.server.StartMaintenance(context.Background()) // idempotent while active
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	if err := e.server.ShutdownMaintenance(shutdownCtx); err != nil {
		t.Fatalf("first shutdown = %v", err)
	}
	cancel()
	if err := e.server.ShutdownMaintenance(context.Background()); err != nil {
		t.Fatalf("repeat shutdown = %v", err)
	}

	// Restart after clean shutdown.
	e.server.StartMaintenance(context.Background())
	shutdownCtx, cancel = context.WithTimeout(context.Background(), time.Second)
	if err := e.server.ShutdownMaintenance(shutdownCtx); err != nil {
		t.Fatalf("restart shutdown = %v", err)
	}
	cancel()

	// Failed shutdown retains handles for retry and prevents double-start.
	coordinator := e.server.gc
	coordinator.mu.Lock()
	ctx, cancelCoord := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	activeDone := make(chan struct{})
	coordinator.ctx = ctx
	coordinator.cancel = cancelCoord
	coordinator.loopRunning = true
	coordinator.loopDone = loopDone
	coordinator.active = &gcActiveRun{runID: "blocked", done: activeDone}
	coordinator.mu.Unlock()
	timeoutCtx, cancelTimeout := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelTimeout()
	if err := e.server.ShutdownMaintenance(timeoutCtx); err == nil {
		t.Fatal("blocked shutdown unexpectedly succeeded")
	}
	coordinator.mu.Lock()
	retained := coordinator.loopRunning && coordinator.cancel != nil && coordinator.active != nil
	coordinator.mu.Unlock()
	if !retained {
		t.Fatal("failed shutdown did not retain handles")
	}
	// StartMaintenance during the canceled/retained state must not start a loop.
	e.server.StartMaintenance(context.Background())
	close(loopDone)
	close(activeDone)
	if err := e.server.ShutdownMaintenance(context.Background()); err != nil {
		t.Fatalf("shutdown retry = %v", err)
	}
	coordinator.mu.Lock()
	cleared := coordinator.ctx == nil && coordinator.cancel == nil && !coordinator.loopRunning &&
		coordinator.loopDone == nil && coordinator.active == nil
	coordinator.mu.Unlock()
	if !cleared {
		t.Fatal("shutdown retry did not clear handles")
	}
}

func TestGcBeginFailureReleasesCoordinatorClaim(t *testing.T) {
	e := newEnv(t)
	rawDB, err := sql.Open("sqlite", "file:"+e.cfg.DBPath+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	conn, err := rawDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	lockedCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, beginErr := e.server.gc.beginOrGet(lockedCtx, store.GcTriggerManual, nil)
	cancel()
	if beginErr == nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		_ = conn.Close()
		t.Fatal("beginOrGet succeeded while database was locked")
	}
	coordinator := e.server.gc
	coordinator.mu.Lock()
	activeState := coordinator.active
	coordinator.mu.Unlock()
	if activeState != nil {
		t.Fatalf("failed begin left active run: %+v", activeState)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	row, err := e.server.db.GetGcRun(context.Background())
	if err != nil || row != nil {
		t.Fatalf("failed begin persisted row = %+v, %v", row, err)
	}
	if counters := e.server.counters.Snapshot(); counters.GcStarted != 0 {
		t.Fatalf("failed begin counters = %+v", counters)
	}
	// The coordinator is usable once the lock clears.
	run := e.triggerGCWait(t)
	if run["state"] != store.GcStateCompleted {
		t.Fatalf("run after lock release = %v", run)
	}
	if counters := e.server.counters.Snapshot(); counters.GcStarted != 1 || counters.GcCompleted != 1 {
		t.Fatalf("counters after retry = %+v", counters)
	}
}

func TestPeriodicGcReconcileFailureLogsSafeEvent(t *testing.T) {
	e := newEnv(t)
	var logs strings.Builder
	e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	if err := e.server.CloseDB(); err != nil {
		t.Fatal(err)
	}
	e.server.gc.periodicTick(context.Background())
	logged := logs.String()
	if !strings.Contains(logged, "gc reconcile failed") || !strings.Contains(logged, "code=db_error") {
		t.Fatalf("reconcile failure log missing safe event: %s", logged)
	}
	if strings.Contains(logged, "sql: database is closed") {
		t.Fatalf("reconcile failure log leaked raw DB error: %s", logged)
	}
}
