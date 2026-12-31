package store

import (
	"context"
	"database/sql"
	"errors"
)

const maintenanceStaleSeconds = 60

type MaintenanceTarget string

const (
	MaintenanceTargetSessions            MaintenanceTarget = "sessions"
	MaintenanceTargetAccountTokens       MaintenanceTarget = "account_tokens"
	MaintenanceTargetEvents              MaintenanceTarget = "events"
	MaintenanceTargetRevokedCapabilities MaintenanceTarget = "revoked_capabilities"
	MaintenanceTargetRateLimitBuckets    MaintenanceTarget = "rate_limit_buckets"
)

// ReconcileStaleMaintenanceRuns marks running runs interrupted only after the
// 60 s stale threshold and rotates their fencing token so a paused/resumed
// owner can no longer commit destructive batches.
func (s *Store) ReconcileStaleMaintenanceRuns(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE maintenance_runs
		 SET status = 'interrupted',
		     finished_at = now(),
		     claim_token = md5(random()::text || clock_timestamp()::text || run_id),
		     error = COALESCE(error, 'stale_owner')
		 WHERE status = 'running'
		   AND heartbeat_at <= now() - make_interval(secs => $1)`,
		maintenanceStaleSeconds,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// ActiveMaintenanceRun reports whether a running durable run row exists.
func (s *Store) ActiveMaintenanceRun(ctx context.Context) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM maintenance_runs WHERE status = 'running' LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) BeginMaintenanceRun(ctx context.Context, owner, runID, claimToken string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO maintenance_runs (
		   run_id, service, owner, claim_token, status, lease_expires_at, heartbeat_at
		 ) VALUES ($1, 'auth', $2, $3, 'running', now() + make_interval(secs => 60), now())`,
		runID, owner, claimToken,
	)
	return err
}

func (s *Store) HeartbeatMaintenanceRun(ctx context.Context, runID, owner, claimToken string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE maintenance_runs
		 SET heartbeat_at = now(),
		     lease_expires_at = now() + make_interval(secs => 60)
		 WHERE run_id = $1 AND owner = $2 AND claim_token = $3 AND status = 'running'`,
		runID, owner, claimToken,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) FinishMaintenanceRun(ctx context.Context, runID, owner, claimToken string, runErr string) (bool, error) {
	status := "completed"
	var errValue any
	if runErr != "" {
		status = "failed"
		errValue = runErr
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE maintenance_runs
		 SET status = $4, finished_at = now(), error = $5
		 WHERE run_id = $1 AND owner = $2 AND claim_token = $3 AND status = 'running'`,
		runID, owner, claimToken, status, errValue,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// MaintenanceBatch runs one destructive batch in its own transaction,
// re-checking the durable run fencing token via CAS in that transaction before
// deleting and committing.
func (s *Store) MaintenanceBatch(
	ctx context.Context,
	runID, owner, claimToken string,
	target MaintenanceTarget,
	retentionDays, limit int,
) (int64, bool, error) {
	if limit < 1 {
		limit = 1000
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, true); err != nil {
		return 0, false, err
	}
	var fencedID string
	err = tx.QueryRowContext(ctx,
		`SELECT run_id FROM maintenance_runs
		 WHERE run_id = $1 AND owner = $2 AND claim_token = $3 AND status = 'running'
		 FOR UPDATE`,
		runID, owner, claimToken,
	).Scan(&fencedID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var (
		deleted    int64
		counterSQL string
	)
	switch target {
	case MaintenanceTargetSessions:
		result, err := tx.ExecContext(ctx,
			`DELETE FROM sessions WHERE id IN (
			   SELECT id FROM sessions
			   WHERE absolute_expires_at <= now()
			      OR (revoked_at IS NULL AND idle_expires_at <= now())
			   ORDER BY id LIMIT $1
			 )`, limit)
		if err != nil {
			return 0, false, err
		}
		deleted, err = result.RowsAffected()
		if err != nil {
			return 0, false, err
		}
		counterSQL = `UPDATE maintenance_runs SET sessions_pruned = sessions_pruned + $4 WHERE run_id = $1 AND owner = $2 AND claim_token = $3`
	case MaintenanceTargetAccountTokens:
		result, err := tx.ExecContext(ctx,
			`DELETE FROM account_tokens WHERE jti IN (
			   SELECT jti FROM account_tokens WHERE expires_at <= now() ORDER BY jti LIMIT $1
			 )`, limit)
		if err != nil {
			return 0, false, err
		}
		deleted, err = result.RowsAffected()
		if err != nil {
			return 0, false, err
		}
		counterSQL = `UPDATE maintenance_runs SET account_tokens_pruned = account_tokens_pruned + $4 WHERE run_id = $1 AND owner = $2 AND claim_token = $3`
	case MaintenanceTargetEvents:
		if retentionDays <= 0 {
			return 0, true, tx.Commit()
		}
		result, err := tx.ExecContext(ctx,
			`DELETE FROM audit_events WHERE id IN (
			   SELECT id FROM audit_events
			   WHERE created_at <= now() - make_interval(days => $2)
			   ORDER BY id LIMIT $1
			 )`, limit, retentionDays)
		if err != nil {
			return 0, false, err
		}
		deleted, err = result.RowsAffected()
		if err != nil {
			return 0, false, err
		}
		counterSQL = `UPDATE maintenance_runs SET events_pruned = events_pruned + $4 WHERE run_id = $1 AND owner = $2 AND claim_token = $3`
	case MaintenanceTargetRevokedCapabilities:
		result, err := tx.ExecContext(ctx,
			`DELETE FROM revoked_capabilities WHERE jti IN (
			   SELECT jti FROM revoked_capabilities WHERE expires_at <= now() ORDER BY jti LIMIT $1
			 )`, limit)
		if err != nil {
			return 0, false, err
		}
		deleted, err = result.RowsAffected()
		if err != nil {
			return 0, false, err
		}
		counterSQL = `UPDATE maintenance_runs SET revoked_capabilities_pruned = revoked_capabilities_pruned + $4 WHERE run_id = $1 AND owner = $2 AND claim_token = $3`
	case MaintenanceTargetRateLimitBuckets:
		result, err := tx.ExecContext(ctx,
			`DELETE FROM rate_limit_buckets WHERE key IN (
			   SELECT key FROM rate_limit_buckets
			   WHERE window_end < now() - interval '60 seconds'
			   ORDER BY key LIMIT $1
			 )`, limit)
		if err != nil {
			return 0, false, err
		}
		deleted, err = result.RowsAffected()
		if err != nil {
			return 0, false, err
		}
		counterSQL = `UPDATE maintenance_runs SET rate_limit_buckets_pruned = rate_limit_buckets_pruned + $4 WHERE run_id = $1 AND owner = $2 AND claim_token = $3`
	default:
		return 0, false, errors.New("unknown maintenance target")
	}
	if _, err := tx.ExecContext(ctx, counterSQL, runID, owner, claimToken, deleted); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return deleted, true, nil
}
