package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var (
	// ErrMaintenanceAlreadyRunning reports an unexpired maintenance run row or
	// another replica holding the leader lock.
	ErrMaintenanceAlreadyRunning = errors.New("maintenance already running")
	// ErrMaintenanceClaimLost reports a revoked/fenced maintenance run token.
	ErrMaintenanceClaimLost = errors.New("maintenance claim lost")
)

// MaintenanceStatus is the shared persistent maintenance status row.
type MaintenanceStatus struct {
	Owner              string     `json:"-"`
	RunID              string     `json:"-"`
	ClaimToken         string     `json:"-"`
	HolderInstanceID   string     `json:"-"`
	HolderBackendPID   *int32     `json:"-"`
	HolderBackendStart *time.Time `json:"-"`
	LeaseExpiresAt     *time.Time `json:"-"`
	HeartbeatAt        *time.Time `json:"-"`
	LastRunAt          *time.Time `json:"-"`
	LastSuccessAt      *time.Time `json:"-"`
	LastError          string     `json:"-"`
	Runs               int64      `json:"-"`
	Failures           int64      `json:"-"`
	MissingFiles       int64      `json:"-"`
}

func (s *Store) ensureMaintenanceStatusTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO maintenance_status (id) VALUES (1) ON CONFLICT (id) DO NOTHING`)
	return err
}

func scanMaintenanceStatus(row rowScanner) (*MaintenanceStatus, error) {
	var (
		status       MaintenanceStatus
		backendPID   sql.NullInt64
		backendStart sql.NullTime
		lease        sql.NullTime
		heartbeat    sql.NullTime
		lastRun      sql.NullTime
		lastSuccess  sql.NullTime
	)
	if err := row.Scan(
		&status.Owner, &status.RunID, &status.ClaimToken,
		&status.HolderInstanceID, &backendPID, &backendStart,
		&lease, &heartbeat, &lastRun, &lastSuccess, &status.LastError,
		&status.Runs, &status.Failures, &status.MissingFiles,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if backendPID.Valid {
		v := int32(backendPID.Int64)
		status.HolderBackendPID = &v
	}
	if backendStart.Valid {
		v := backendStart.Time.UTC()
		status.HolderBackendStart = &v
	}
	if lease.Valid {
		v := lease.Time.UTC()
		status.LeaseExpiresAt = &v
	}
	if heartbeat.Valid {
		v := heartbeat.Time.UTC()
		status.HeartbeatAt = &v
	}
	if lastRun.Valid {
		v := lastRun.Time.UTC()
		status.LastRunAt = &v
	}
	if lastSuccess.Valid {
		v := lastSuccess.Time.UTC()
		status.LastSuccessAt = &v
	}
	return &status, nil
}

const maintenanceStatusColumns = `owner, run_id, claim_token,
	holder_instance_id, holder_backend_pid, holder_backend_start,
	lease_expires_at, heartbeat_at, last_run_at, last_success_at, last_error,
	runs, failures, missing_files`

// GetMaintenanceStatus returns the shared status row, ensuring the singleton
// exists on first use.
func (s *Store) GetMaintenanceStatus(ctx context.Context) (*MaintenanceStatus, error) {
	status, err := scanMaintenanceStatus(s.db.QueryRowContext(ctx,
		`SELECT `+maintenanceStatusColumns+` FROM maintenance_status WHERE id = 1`))
	if err != nil || status != nil {
		return status, err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO maintenance_status (id) VALUES (1) ON CONFLICT (id) DO NOTHING`)
	if err != nil {
		return nil, err
	}
	return scanMaintenanceStatus(s.db.QueryRowContext(ctx,
		`SELECT `+maintenanceStatusColumns+` FROM maintenance_status WHERE id = 1`))
}

// BeginMaintenanceRun starts a new durable run under a fresh fencing token.
// A stale owner's unexpired row blocks until its 60 s lease expires; an
// expired row is reconciled to interrupted/failed before the new run starts.
func (s *Store) BeginMaintenanceRun(
	ctx context.Context,
	runID, claimToken string,
	holder FinishLeaseHolder,
	leaseTTL time.Duration,
	incrementRuns bool,
) error {
	if leaseTTL <= 0 {
		leaseTTL = 60 * time.Second
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := s.ensureMaintenanceStatusTx(ctx, tx); err != nil {
			return err
		}
		var currentToken string
		var leaseExpired bool
		var active bool
		err := tx.QueryRowContext(ctx,
			`SELECT claim_token,
			        COALESCE(lease_expires_at <= clock_timestamp(), true),
			        claim_token <> '' AND COALESCE(lease_expires_at > clock_timestamp(), false)
			 FROM maintenance_status WHERE id = 1 FOR UPDATE`,
		).Scan(&currentToken, &leaseExpired, &active)
		if err != nil {
			return err
		}
		if active && currentToken != "" {
			return ErrMaintenanceAlreadyRunning
		}
		failuresIncrement := 0
		if currentToken != "" && leaseExpired {
			failuresIncrement = 1
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE maintenance_status
			 SET owner = $1, run_id = $2, claim_token = $3,
			     holder_instance_id = $4, holder_backend_pid = $5,
			     holder_backend_start = $6,
			     lease_expires_at = clock_timestamp() + make_interval(secs => $7),
			     heartbeat_at = clock_timestamp(), last_run_at = clock_timestamp(),
			     last_error = CASE WHEN $8::int > 0 THEN 'interrupted: stale owner' ELSE last_error END,
			     runs = runs + CASE WHEN $9::boolean THEN 1 ELSE 0 END,
			     failures = failures + $8::int,
			     updated_at = clock_timestamp()
			 WHERE id = 1`,
			holder.InstanceID, runID, claimToken, holder.InstanceID,
			holder.BackendPID, holder.BackendStart, leaseTTL.Seconds(),
			failuresIncrement, incrementRuns,
		); err != nil {
			return err
		}
		return nil
	})
}

// HeartbeatMaintenanceRun CAS-extends the active run lease. It returns false
// when the token was revoked or the lease expired.
func (s *Store) HeartbeatMaintenanceRun(
	ctx context.Context,
	claimToken string,
	leaseTTL time.Duration,
) (bool, error) {
	if leaseTTL <= 0 {
		leaseTTL = 60 * time.Second
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE maintenance_status
		 SET heartbeat_at = clock_timestamp(),
		     lease_expires_at = clock_timestamp() + make_interval(secs => $2),
		     updated_at = clock_timestamp()
		 WHERE id = 1 AND claim_token = $1
		   AND lease_expires_at > clock_timestamp()`,
		claimToken, leaseTTL.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// FenceMaintenanceTx re-checks and extends the fencing token inside a
// destructive batch transaction. A revoked/expired token aborts the batch.
func FenceMaintenanceTx(
	ctx context.Context,
	tx *sql.Tx,
	claimToken string,
	leaseTTL time.Duration,
) error {
	if claimToken == "" {
		return ErrMaintenanceClaimLost
	}
	if leaseTTL <= 0 {
		leaseTTL = 60 * time.Second
	}
	var one int
	err := tx.QueryRowContext(ctx,
		`UPDATE maintenance_status
		 SET heartbeat_at = clock_timestamp(),
		     lease_expires_at = clock_timestamp() + make_interval(secs => $2),
		     updated_at = clock_timestamp()
		 WHERE id = 1 AND claim_token = $1 AND lease_expires_at > clock_timestamp()
		 RETURNING 1`,
		claimToken, leaseTTL.Seconds(),
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMaintenanceClaimLost
	}
	return err
}

// FinishMaintenanceRun records completion/failure and clears the active token.
func (s *Store) FinishMaintenanceRun(
	ctx context.Context,
	claimToken string,
	success bool,
	errMessage string,
	missingFiles *int,
) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE maintenance_status
		 SET claim_token = '', lease_expires_at = NULL, heartbeat_at = NULL,
		     holder_instance_id = '', holder_backend_pid = NULL, holder_backend_start = NULL,
		     last_success_at = CASE WHEN $2 THEN clock_timestamp() ELSE last_success_at END,
		     last_error = CASE WHEN $2 THEN '' ELSE $3 END,
		     failures = failures + CASE WHEN $2 THEN 0 ELSE 1 END,
		     missing_files = COALESCE($4, missing_files),
		     updated_at = clock_timestamp()
		 WHERE id = 1 AND claim_token = $1`,
		claimToken, success, errMessage, missingFiles,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ReconcileStaleMaintenanceRun marks a dead owner's row interrupted/failed
// only after its 60 s lease has expired.
func (s *Store) ReconcileStaleMaintenanceRun(ctx context.Context) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE maintenance_status
		 SET failures = failures + 1,
		     last_error = 'interrupted: stale owner',
		     claim_token = '', lease_expires_at = NULL, heartbeat_at = NULL,
		     holder_instance_id = '', holder_backend_pid = NULL, holder_backend_start = NULL,
		     updated_at = clock_timestamp()
		 WHERE id = 1 AND claim_token <> ''
		   AND lease_expires_at IS NOT NULL AND lease_expires_at <= clock_timestamp()`,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// PurgeUnreferencedAssetsBatch deletes up to limit purgeable assets and their
// orphan blobs in one fenced transaction (one bounded batch per commit).
func (s *Store) PurgeUnreferencedAssetsBatch(
	ctx context.Context,
	orphanGrace, retention time.Duration,
	claimToken string,
	limit int,
) (assets int, blobs int, err error) {
	if limit <= 0 {
		limit = 1000
	}
	err = s.withTxTimeouts(ctx, 5*time.Second, 30*time.Second, func(tx *sql.Tx) error {
		if err := FenceMaintenanceTx(ctx, tx, claimToken, 60*time.Second); err != nil {
			return err
		}
		rows, queryErr := tx.QueryContext(ctx,
			`SELECT a.id, a.blob_id
			 FROM assets a
			 WHERE NOT EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)
			   AND a.unreferenced_at IS NOT NULL
			   AND (
			     (a.referenced_at IS NULL AND a.unreferenced_at <= clock_timestamp() - make_interval(secs => $1))
			     OR
			     (a.referenced_at IS NOT NULL AND a.unreferenced_at <= clock_timestamp() - make_interval(secs => $2))
			   )
			 ORDER BY a.unreferenced_at ASC, a.id ASC
			 LIMIT $3
			 FOR UPDATE OF a SKIP LOCKED`,
			orphanGrace.Seconds(), retention.Seconds(), limit,
		)
		if queryErr != nil {
			return queryErr
		}
		type candidate struct{ assetID, blobID string }
		candidates := []candidate{}
		for rows.Next() {
			var item candidate
			if scanErr := rows.Scan(&item.assetID, &item.blobID); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			candidates = append(candidates, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, item := range candidates {
			if _, err := tx.ExecContext(ctx, `DELETE FROM assets WHERE id = $1`, item.assetID); err != nil {
				return err
			}
			blob, derivatives, purged, err := s.deleteBlobIfOrphanedTx(ctx, tx, item.blobID)
			if err != nil {
				return err
			}
			if purged && blob != nil {
				_ = derivatives
				blobs++
			}
			assets++
		}
		return nil
	})
	return assets, blobs, err
}

// ReclaimOrphanBlobsBatch deletes up to limit asset-less blobs past grace in
// one fenced transaction.
func (s *Store) ReclaimOrphanBlobsBatch(
	ctx context.Context,
	grace time.Duration,
	claimToken string,
	limit int,
) (int, error) {
	if limit <= 0 {
		limit = 1000
	}
	purged := 0
	err := s.withTxTimeouts(ctx, 5*time.Second, 30*time.Second, func(tx *sql.Tx) error {
		if err := FenceMaintenanceTx(ctx, tx, claimToken, 60*time.Second); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT b.id FROM blobs b
			 WHERE NOT EXISTS (SELECT 1 FROM assets a WHERE a.blob_id = b.id)
			   AND b.created_at <= clock_timestamp() - make_interval(secs => $1)
			 ORDER BY b.created_at ASC, b.id ASC
			 LIMIT $2
			 FOR UPDATE OF b SKIP LOCKED`,
			grace.Seconds(), limit,
		)
		if err != nil {
			return err
		}
		ids := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, id := range ids {
			_, _, removed, err := s.deleteBlobIfOrphanedTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if removed {
				purged++
			}
		}
		return nil
	})
	return purged, err
}

// DeleteExpiredRateLimits removes expired rate-limit rows in bounded batches
// (leader cleanup after window_end + 60s grace).
func (s *Store) DeleteExpiredRateLimits(ctx context.Context, grace time.Duration, limit int) (int64, error) {
	if limit <= 0 {
		limit = 1000
	}
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM rate_limits
		 WHERE (scope, key) IN (
		   SELECT scope, key FROM rate_limits
		   WHERE window_end + make_interval(secs => $1) <= clock_timestamp()
		   ORDER BY window_end ASC
		   LIMIT $2
		 )`,
		grace.Seconds(), limit,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
