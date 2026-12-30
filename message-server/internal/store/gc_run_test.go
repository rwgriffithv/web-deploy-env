package store

import (
	"context"
	"errors"
	"testing"
)

func TestGcRunDurableLifecycleCASAndReconcile(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	initial, err := s.GetGcRun(ctx)
	if err != nil || initial != nil {
		t.Fatalf("initial gc run = %+v, %v", initial, err)
	}

	run, err := s.BeginGcRun(ctx, "run-1", GcTriggerManual, 100)
	if err != nil {
		t.Fatal(err)
	}
	if run.RunID != "run-1" || run.Trigger != GcTriggerManual || run.State != GcStateRunning ||
		run.StartedAt != 100 || run.UpdatedAt != 100 || run.FinishedAt != nil ||
		run.LastCompletedAt != nil || run.ErrorCode != nil || run.Result != (GcResult{}) {
		t.Fatalf("begin run = %+v", run)
	}
	// Begin is atomic and refuses to replace an active running row.
	if _, err := s.BeginGcRun(ctx, "run-2", GcTriggerPeriodic, 101); !errors.Is(err, ErrGcRunActive) {
		t.Fatalf("concurrent begin error = %v, want ErrGcRunActive", err)
	}
	stored, err := s.GetGcRun(ctx)
	if err != nil || stored == nil || stored.RunID != "run-1" || stored.State != GcStateRunning {
		t.Fatalf("row after refused begin = %+v, %v", stored, err)
	}

	progress := GcResult{DeliveriesPurged: 2, MessagesPurged: 1, TombstonesCreated: 1}
	if err := s.UpdateGcRunProgress(ctx, "wrong-run", progress, 110); !errors.Is(err, ErrGcRunLost) {
		t.Fatalf("stale progress error = %v, want ErrGcRunLost", err)
	}
	if err := s.UpdateGcRunProgress(ctx, "run-1", progress, 110); err != nil {
		t.Fatal(err)
	}
	stored, _ = s.GetGcRun(ctx)
	if stored.UpdatedAt != 110 || stored.Result != progress {
		t.Fatalf("progress stored = %+v", stored)
	}

	// Completion is CAS on run_id/state and records last_completed_at.
	if _, err := s.CompleteGcRun(ctx, "wrong-run", progress, 120); !errors.Is(err, ErrGcRunLost) {
		t.Fatalf("wrong-run complete error = %v", err)
	}
	finalResult := GcResult{DeliveriesPurged: 3, MessagesPurged: 2, EmailJobsPurged: 1,
		AudiencesPurged: 1, TombstonesCreated: 2, TombstonesPurged: 1,
		VerificationHashesCleared: 1, ModerationWarningsPurged: 1, ModerationEventsPurged: 1}
	completed, err := s.CompleteGcRun(ctx, "run-1", finalResult, 120)
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != GcStateCompleted || completed.FinishedAt == nil || *completed.FinishedAt != 120 ||
		completed.ErrorCode != nil || completed.LastCompletedAt == nil || *completed.LastCompletedAt != 120 ||
		completed.Result != finalResult || completed.UpdatedAt != 120 {
		t.Fatalf("completed run = %+v", completed)
	}
	if _, err := s.FailGcRun(ctx, "run-1", finalResult, 130); !errors.Is(err, ErrGcRunLost) {
		t.Fatalf("second terminal write error = %v, want ErrGcRunLost", err)
	}

	// A failed run preserves last_completed_at and records gc_error.
	failedRun, err := s.BeginGcRun(ctx, "run-2", GcTriggerPeriodic, 130)
	if err != nil {
		t.Fatal(err)
	}
	if failedRun.Result != (GcResult{}) || failedRun.LastCompletedAt == nil || *failedRun.LastCompletedAt != 120 {
		t.Fatalf("begin after completion = %+v", failedRun)
	}
	failed, err := s.FailGcRun(ctx, "run-2", GcResult{MessagesPurged: 4}, 140)
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != GcStateFailed || failed.FinishedAt == nil || *failed.FinishedAt != 140 ||
		failed.ErrorCode == nil || *failed.ErrorCode != GcErrorCodeFailure ||
		failed.LastCompletedAt == nil || *failed.LastCompletedAt != 120 ||
		failed.Result.MessagesPurged != 4 {
		t.Fatalf("failed run = %+v", failed)
	}

	// An interrupted run preserves last_completed_at and records interrupted.
	if _, err := s.BeginGcRun(ctx, "run-3", GcTriggerManual, 150); err != nil {
		t.Fatal(err)
	}
	interrupted, err := s.InterruptGcRun(ctx, "run-3", GcResult{AudiencesPurged: 5}, 160)
	if err != nil {
		t.Fatal(err)
	}
	if interrupted.State != GcStateInterrupted || interrupted.ErrorCode == nil ||
		*interrupted.ErrorCode != GcErrorCodeInterrupted || interrupted.FinishedAt == nil ||
		*interrupted.FinishedAt != 160 || interrupted.LastCompletedAt == nil ||
		*interrupted.LastCompletedAt != 120 || interrupted.Result.AudiencesPurged != 5 {
		t.Fatalf("interrupted run = %+v", interrupted)
	}

	// Clock changes clamp timestamps to at least started_at.
	if _, err := s.BeginGcRun(ctx, "run-4", GcTriggerManual, 500); err != nil {
		t.Fatal(err)
	}
	clamped, err := s.FailGcRun(ctx, "run-4", GcResult{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if clamped.UpdatedAt != 500 || clamped.FinishedAt == nil || *clamped.FinishedAt != 500 {
		t.Fatalf("clamped run = %+v", clamped)
	}

	// Reconcile marks a stale running row interrupted, preserves counters and
	// last_completed_at, and is idempotent when no running row exists.
	if _, err := s.BeginGcRun(ctx, "run-5", GcTriggerPeriodic, 600); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateGcRunProgress(ctx, "run-5", GcResult{MessagesPurged: 7}, 650); err != nil {
		t.Fatal(err)
	}
	reconciled, err := s.ReconcileGcRun(ctx, 700)
	if err != nil || reconciled == nil {
		t.Fatalf("reconcile = %+v, %v", reconciled, err)
	}
	if reconciled.State != GcStateInterrupted || reconciled.ErrorCode == nil ||
		*reconciled.ErrorCode != GcErrorCodeInterrupted || reconciled.FinishedAt == nil ||
		*reconciled.FinishedAt != 700 || reconciled.UpdatedAt != 700 ||
		reconciled.Result.MessagesPurged != 7 || reconciled.LastCompletedAt == nil ||
		*reconciled.LastCompletedAt != 120 {
		t.Fatalf("reconciled run = %+v", reconciled)
	}
	again, err := s.ReconcileGcRun(ctx, 800)
	if err != nil || again != nil {
		t.Fatalf("second reconcile = %+v, %v", again, err)
	}

	// Reconcile clamps to started_at when the clock moved backwards.
	if _, err := s.BeginGcRun(ctx, "run-6", GcTriggerManual, 900); err != nil {
		t.Fatal(err)
	}
	clampedReconcile, err := s.ReconcileGcRun(ctx, 850)
	if err != nil || clampedReconcile == nil || *clampedReconcile.FinishedAt != 900 ||
		clampedReconcile.UpdatedAt != 900 {
		t.Fatalf("clamped reconcile = %+v, %v", clampedReconcile, err)
	}
}

func TestGcRunInputValidationAndSchemaChecks(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	invalid := []struct {
		runID, trigger string
		now            int64
	}{
		{"", GcTriggerManual, 1},
		{"id", "other", 1},
		{"id", GcTriggerManual, -1},
		{"id", GcTriggerPeriodic, 0},
	}
	for _, tc := range invalid {
		if tc.runID == "id" && tc.trigger == GcTriggerPeriodic && tc.now == 0 {
			// now=0 is valid; checked separately below.
			continue
		}
		if _, err := s.BeginGcRun(ctx, tc.runID, tc.trigger, tc.now); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("BeginGcRun(%q,%q,%d) error = %v", tc.runID, tc.trigger, tc.now, err)
		}
	}
	if _, err := s.BeginGcRun(ctx, "valid-zero", GcTriggerPeriodic, 0); err != nil {
		t.Fatalf("zero started_at rejected: %v", err)
	}
	if _, err := s.BeginGcRun(ctx, string(make([]byte, 129)), GcTriggerManual, 1); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("long run id error = %v", err)
	}

	// Direct malformed rows are rejected by schema checks.
	bad := []string{
		`INSERT INTO gc_run_state (id, run_id, trigger, state, started_at, updated_at, finished_at, error_code)
		 VALUES (1, 'bad', 'manual', 'completed', 1, 1, NULL, NULL)`,
		`INSERT INTO gc_run_state (id, run_id, trigger, state, started_at, updated_at, finished_at, error_code)
		 VALUES (1, 'bad', 'manual', 'failed', 1, 1, 1, 'interrupted')`,
		`INSERT INTO gc_run_state (id, run_id, trigger, state, started_at, updated_at, finished_at, error_code)
		 VALUES (1, 'bad', 'manual', 'interrupted', 1, 1, 1, 'gc_error')`,
		`INSERT INTO gc_run_state (id, run_id, trigger, state, started_at, updated_at, finished_at, error_code)
		 VALUES (1, 'bad', 'manual', 'running', 2, 1, NULL, NULL)`,
		`INSERT INTO gc_run_state (id, run_id, trigger, state, started_at, updated_at, finished_at, error_code)
		 VALUES (1, 'bad', 'manual', 'completed', 2, 2, 1, NULL)`,
		`INSERT INTO gc_run_state (id, run_id, trigger, state, started_at, updated_at, deliveries_purged)
		 VALUES (1, 'bad', 'manual', 'running', 1, 1, -1)`,
		`INSERT INTO gc_run_state (id, run_id, trigger, state, started_at, updated_at)
		 VALUES (2, 'bad', 'manual', 'running', 1, 1)`,
	}
	for i, statement := range bad {
		if _, err := s.db.Exec(statement); err == nil {
			t.Fatalf("malformed gc_run_state insert %d accepted: %s", i, statement)
		}
	}
}
