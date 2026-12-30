package store

import (
	"context"
	"database/sql"
	"errors"
)

const (
	GcTriggerManual   = "manual"
	GcTriggerPeriodic = "periodic"

	GcStateRunning     = "running"
	GcStateCompleted   = "completed"
	GcStateFailed      = "failed"
	GcStateInterrupted = "interrupted"

	GcErrorCodeFailure     = "gc_error"
	GcErrorCodeInterrupted = "interrupted"
)

// GcRun is the durable single-row GC run record. It holds the current running
// run or the most recent terminal run when idle.
type GcRun struct {
	RunID           string
	Trigger         string
	State           string
	StartedAt       int64
	UpdatedAt       int64
	FinishedAt      *int64
	LastCompletedAt *int64
	ErrorCode       *string
	Result          GcResult
}

const gcRunColumns = `run_id, trigger, state, started_at, updated_at, finished_at,
	last_completed_at, error_code,
	deliveries_purged, messages_purged, email_jobs_purged, audiences_purged,
	tombstones_created, tombstones_purged, verification_hashes_cleared,
	moderation_warnings_purged, moderation_events_purged`

func scanGcRun(row interface{ Scan(dest ...any) error }) (*GcRun, error) {
	var (
		run        GcRun
		finishedAt sql.NullInt64
		lastDone   sql.NullInt64
		errorCode  sql.NullString
	)
	if err := row.Scan(
		&run.RunID, &run.Trigger, &run.State, &run.StartedAt, &run.UpdatedAt,
		&finishedAt, &lastDone, &errorCode,
		&run.Result.DeliveriesPurged, &run.Result.MessagesPurged,
		&run.Result.EmailJobsPurged, &run.Result.AudiencesPurged,
		&run.Result.TombstonesCreated, &run.Result.TombstonesPurged,
		&run.Result.VerificationHashesCleared, &run.Result.ModerationWarningsPurged,
		&run.Result.ModerationEventsPurged,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	run.FinishedAt = nullInt64Ptr(finishedAt)
	run.LastCompletedAt = nullInt64Ptr(lastDone)
	if errorCode.Valid {
		value := errorCode.String
		run.ErrorCode = &value
	}
	return &run, nil
}

func getGcRunQ(ctx context.Context, q queryer) (*GcRun, error) {
	return scanGcRun(q.QueryRowContext(ctx,
		`SELECT `+gcRunColumns+` FROM gc_run_state WHERE id = 1`))
}

// GetGcRun returns the single durable GC run row, or nil when no run has ever
// been recorded.
func (s *Store) GetGcRun(ctx context.Context) (*GcRun, error) {
	return getGcRunQ(ctx, s.db)
}

func validGcRunInput(runID, trigger string, now int64) bool {
	return len(runID) >= 1 && len(runID) <= 128 && now >= 0 &&
		(trigger == GcTriggerManual || trigger == GcTriggerPeriodic)
}

func gcResultArgs(result GcResult) []any {
	return []any{
		result.DeliveriesPurged,
		result.MessagesPurged,
		result.EmailJobsPurged,
		result.AudiencesPurged,
		result.TombstonesCreated,
		result.TombstonesPurged,
		result.VerificationHashesCleared,
		result.ModerationWarningsPurged,
		result.ModerationEventsPurged,
	}
}

// BeginGcRun atomically refuses to replace an existing running row. The
// previous terminal run's last_completed_at is carried forward.
func (s *Store) BeginGcRun(ctx context.Context, runID, trigger string, now int64) (GcRun, error) {
	if !validGcRunInput(runID, trigger, now) {
		return GcRun{}, ErrInvalidRequest
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return GcRun{}, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT INTO gc_run_state (
		   id, run_id, trigger, state, started_at, updated_at, finished_at,
		   last_completed_at, error_code,
		   deliveries_purged, messages_purged, email_jobs_purged, audiences_purged,
		   tombstones_created, tombstones_purged, verification_hashes_cleared,
		   moderation_warnings_purged, moderation_events_purged)
		 VALUES (1, ?, ?, 'running', ?, ?, NULL, NULL, NULL, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		 ON CONFLICT(id) DO UPDATE SET
		   run_id = excluded.run_id,
		   trigger = excluded.trigger,
		   state = 'running',
		   started_at = excluded.started_at,
		   updated_at = excluded.updated_at,
		   finished_at = NULL,
		   error_code = NULL,
		   deliveries_purged = 0,
		   messages_purged = 0,
		   email_jobs_purged = 0,
		   audiences_purged = 0,
		   tombstones_created = 0,
		   tombstones_purged = 0,
		   verification_hashes_cleared = 0,
		   moderation_warnings_purged = 0,
		   moderation_events_purged = 0
		 WHERE gc_run_state.state != 'running'`,
		runID, trigger, now, now,
	)
	if err != nil {
		return GcRun{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return GcRun{}, err
	}
	if changed != 1 {
		return GcRun{}, ErrGcRunActive
	}
	run, err := getGcRunQ(ctx, tx)
	if err != nil {
		return GcRun{}, err
	}
	if run == nil {
		return GcRun{}, errors.New("gc run row missing after begin")
	}
	if err := tx.Commit(); err != nil {
		return GcRun{}, err
	}
	return *run, nil
}

// UpdateGcRunProgress persists accumulated counters for a running run with a
// run_id/state CAS.
func (s *Store) UpdateGcRunProgress(ctx context.Context, runID string, result GcResult, now int64) error {
	args := []any{now}
	args = append(args, gcResultArgs(result)...)
	args = append(args, runID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE gc_run_state
		 SET updated_at = max(?, started_at),
		     deliveries_purged = ?, messages_purged = ?, email_jobs_purged = ?,
		     audiences_purged = ?, tombstones_created = ?, tombstones_purged = ?,
		     verification_hashes_cleared = ?, moderation_warnings_purged = ?,
		     moderation_events_purged = ?
		 WHERE id = 1 AND run_id = ? AND state = 'running'`,
		args...,
	)
	if err != nil {
		return err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrGcRunLost
	}
	return tx.Commit()
}

func terminalGcRun(ctx context.Context, s *Store, runID, state string, errorCode any, result GcResult, now int64) (GcRun, error) {
	query := `UPDATE gc_run_state
		SET state = ?,
		    updated_at = max(?, started_at),
		    finished_at = max(?, started_at)`
	if state == GcStateCompleted {
		query += `,
		    last_completed_at = max(?, started_at)`
	}
	query += `,
		    error_code = ?,
		    deliveries_purged = ?, messages_purged = ?, email_jobs_purged = ?,
		    audiences_purged = ?, tombstones_created = ?, tombstones_purged = ?,
		    verification_hashes_cleared = ?, moderation_warnings_purged = ?,
		    moderation_events_purged = ?
		WHERE id = 1 AND run_id = ? AND state = 'running'`
	args := []any{state, now, now}
	if state == GcStateCompleted {
		args = append(args, now)
	}
	args = append(args, errorCode)
	args = append(args, gcResultArgs(result)...)
	args = append(args, runID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return GcRun{}, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return GcRun{}, err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return GcRun{}, err
	}
	if changed != 1 {
		return GcRun{}, ErrGcRunLost
	}
	run, err := getGcRunQ(ctx, tx)
	if err != nil {
		return GcRun{}, err
	}
	if run == nil {
		return GcRun{}, ErrGcRunLost
	}
	if err := tx.Commit(); err != nil {
		return GcRun{}, err
	}
	return *run, nil
}

func (s *Store) CompleteGcRun(ctx context.Context, runID string, result GcResult, now int64) (GcRun, error) {
	return terminalGcRun(ctx, s, runID, GcStateCompleted, nil, result, now)
}

func (s *Store) FailGcRun(ctx context.Context, runID string, result GcResult, now int64) (GcRun, error) {
	return terminalGcRun(ctx, s, runID, GcStateFailed, GcErrorCodeFailure, result, now)
}

func (s *Store) InterruptGcRun(ctx context.Context, runID string, result GcResult, now int64) (GcRun, error) {
	return terminalGcRun(ctx, s, runID, GcStateInterrupted, GcErrorCodeInterrupted, result, now)
}

// ReconcileGcRun marks a stale durable running row interrupted, preserving
// accumulated counters and last_completed_at. It returns the reconciled row or
// nil when no running row existed.
func (s *Store) ReconcileGcRun(ctx context.Context, now int64) (*GcRun, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE gc_run_state
		 SET state = 'interrupted',
		     error_code = 'interrupted',
		     updated_at = max(?, started_at),
		     finished_at = max(?, started_at)
		 WHERE id = 1 AND state = 'running'`,
		now, now,
	)
	if err != nil {
		return nil, err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	run, err := getGcRunQ(ctx, tx)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, errors.New("gc run row missing after reconcile")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return run, nil
}
