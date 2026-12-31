package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	// ErrEvictionUnavailable reports that verified backend eviction could not
	// be performed (missing privilege, identity mismatch, or missing row).
	ErrEvictionUnavailable = errors.New("verified backend eviction unavailable")
	// ErrUploadLeaseHeld reports an unexpired lease held by another live owner.
	ErrUploadLeaseHeld = errors.New("upload lease held")
	// ErrFinishBudgetExceeded reports that a finishing session exceeded its
	// bounded finish budget.
	ErrFinishBudgetExceeded = errors.New("upload finish budget exceeded")
)

// UploadLease is one durable operation lease row.
type UploadLease struct {
	UploadID           string
	ClaimToken         string
	Operation          string
	HolderInstanceID   string
	HolderBackendPID   int32
	HolderBackendStart time.Time
	LeaseExpiresAt     string
	UpdatedAt          string
}

var uploadLeaseColumns = `upload_id, claim_token, operation, holder_instance_id,
	holder_backend_pid, holder_backend_start, ` + tsCol("lease_expires_at") + `,
	` + tsCol("updated_at")

func scanUploadLease(row rowScanner) (*UploadLease, error) {
	var lease UploadLease
	if err := row.Scan(
		&lease.UploadID, &lease.ClaimToken, &lease.Operation,
		&lease.HolderInstanceID, &lease.HolderBackendPID, &lease.HolderBackendStart,
		&lease.LeaseExpiresAt, &lease.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &lease, nil
}

func newLeaseToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// GetUploadLease returns the current lease row for diagnostics/tests or nil.
func (s *Store) GetUploadLease(ctx context.Context, uploadID string) (*UploadLease, error) {
	return scanUploadLease(s.db.QueryRowContext(ctx,
		"SELECT "+uploadLeaseColumns+" FROM upload_leases WHERE upload_id = $1", uploadID,
	))
}

// AcquireUploadLock acquires the per-upload session-exclusive advisory lock.
// On timeout, when the recorded lease is expired or belongs to a promoted
// finishing worker, it verifies and terminates the exact recorded backend and
// retries within a bounded budget. It never proceeds without the lock.
func (s *Store) AcquireUploadLock(ctx context.Context, uploadID string) (*HeldLock, error) {
	key := UploadLockKey(uploadID)
	deadline := time.Now().Add(12 * time.Second)
	if existing, ok := ctx.Deadline(); ok && existing.Before(deadline) {
		deadline = existing
	}
	for attempt := 0; attempt < 2; attempt++ {
		lock, err := s.locks.Acquire(ctx, LockClassRequest, key, RequestLockTimeout)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, ErrLockTimeout) && !errors.Is(err, ErrLockExhausted) {
			return nil, err
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, ErrLockTimeout
		}
		lease, leaseErr := s.GetUploadLease(ctx, uploadID)
		if leaseErr != nil {
			return nil, leaseErr
		}
		if lease == nil {
			return nil, ErrLockTimeout
		}
		evicted, evictErr := s.VerifyAndEvictBackend(ctx,
			lease.HolderInstanceID, lease.HolderBackendPID,
			lease.HolderBackendStart, key,
		)
		if evictErr != nil || !evicted {
			return nil, fmt.Errorf("%w: %v", ErrLockTimeout, evictErr)
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, ErrLockTimeout
}

// VerifyAndEvictBackend terminates exactly one PostgreSQL backend after proving
// its pid, database, role, exact application_name, backend_start, and advisory
// lock key all match. Missing privileges or mismatch fail closed.
func (s *Store) VerifyAndEvictBackend(
	ctx context.Context,
	instanceID string,
	pid int32,
	backendStart time.Time,
	key int64,
) (bool, error) {
	if instanceID == "" || pid <= 0 || backendStart.IsZero() {
		return false, ErrEvictionUnavailable
	}
	appName := "media-server-lock:" + instanceID
	var terminated sql.NullBool
	err := s.db.QueryRowContext(ctx,
		`SELECT pg_terminate_backend(a.pid)
		 FROM pg_stat_activity a
		 WHERE a.pid = $1
		   AND a.pid <> pg_backend_pid()
		   AND a.datname = current_database()
		   AND a.usename = current_user
		   AND a.application_name = $2
		   AND a.backend_start = $3
		   AND EXISTS (
		     SELECT 1 FROM pg_locks l
		     WHERE l.pid = a.pid AND l.locktype = 'advisory' AND l.granted
		       AND ((l.classid::bigint << 32) | (l.objid::bigint & 4294967295))::bit(64)
		           = $4::bigint::bit(64)
		   )`,
		pid, appName, backendStart.UTC(), key,
	).Scan(&terminated)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrEvictionUnavailable
	}
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrEvictionUnavailable, err)
	}
	if !terminated.Valid || !terminated.Bool {
		return false, ErrEvictionUnavailable
	}
	return true, nil
}

// FinishLeaseHolder identifies the replica and reserve backend that owns an
// operation lease.
type FinishLeaseHolder struct {
	InstanceID   string
	BackendPID   int32
	BackendStart time.Time
}

// HolderFromLock captures the verified lock reserve backend identity.
func HolderFromLock(ctx context.Context, lock *HeldLock) (FinishLeaseHolder, error) {
	if lock == nil {
		return FinishLeaseHolder{}, errors.New("held lock is required")
	}
	started, err := lock.BackendStart(ctx)
	if err != nil {
		return FinishLeaseHolder{}, err
	}
	return FinishLeaseHolder{
		InstanceID: lock.InstanceID(), BackendPID: lock.PID(), BackendStart: started,
	}, nil
}

// AcquireAppendLease installs (or rotates after acquiring the upload lock) an
// append lease. The caller must hold the per-upload advisory lock.
func (s *Store) AcquireAppendLease(
	ctx context.Context,
	uploadID string,
	holder FinishLeaseHolder,
	ttl time.Duration,
) (string, *UploadSession, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	var token string
	var session *UploadSession
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		current, err := scanUploadSession(tx.QueryRowContext(ctx,
			"SELECT "+uploadSessionColumns+` FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`,
			uploadID,
		))
		if err != nil {
			return err
		}
		if current == nil {
			return sql.ErrNoRows
		}
		session = current
		switch {
		case current.State == UploadActive && current.Lapsed:
			return ErrUploadExpired
		case current.State == UploadFinishing:
			return ErrUploadFinishing
		case current.State.Terminal():
			return &UploadTerminalError{State: current.State}
		case current.State != UploadActive:
			return ErrUploadSessionNotActive
		}
		if _, err := tx.ExecContext(ctx,
			`SELECT 1 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
		); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		token, err = newLeaseToken()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO upload_leases
			   (upload_id, claim_token, operation, holder_instance_id,
			    holder_backend_pid, holder_backend_start, lease_expires_at, updated_at)
			 VALUES ($1, $2, 'append', $3, $4, $5,
			         clock_timestamp() + make_interval(secs => $6), clock_timestamp())
			 ON CONFLICT (upload_id) DO UPDATE SET
			   claim_token = excluded.claim_token,
			   operation = 'append',
			   holder_instance_id = excluded.holder_instance_id,
			   holder_backend_pid = excluded.holder_backend_pid,
			   holder_backend_start = excluded.holder_backend_start,
			   lease_expires_at = excluded.lease_expires_at,
			   updated_at = clock_timestamp()`,
			uploadID, token, holder.InstanceID, holder.BackendPID, holder.BackendStart,
			ttl.Seconds(),
		)
		return err
	})
	return token, session, err
}

// RenewUploadLeaseOnConn CAS-extends a live lease on the heartbeating reserve
// connection using PostgreSQL time. Expired, rotated, or wrong-operation
// tokens return ErrUploadLeaseLost.
func RenewUploadLeaseOnConn(
	ctx context.Context,
	conn *pgx.Conn,
	uploadID, token, operation string,
	ttl time.Duration,
) error {
	if conn == nil {
		return errors.New("heartbeat connection is required")
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	tag, err := conn.Exec(ctx,
		`UPDATE upload_leases
		 SET lease_expires_at = clock_timestamp() + make_interval(secs => $4),
		     updated_at = clock_timestamp()
		 WHERE upload_id = $1 AND claim_token = $2 AND operation = $3
		   AND lease_expires_at > clock_timestamp()`,
		uploadID, token, operation, ttl.Seconds(),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrUploadLeaseLost
	}
	return nil
}

// RenewUploadLease CAS-extends a live lease using the query pool (tests and
// non-connection callers).
func (s *Store) RenewUploadLease(
	ctx context.Context,
	uploadID, token, operation string,
	ttl time.Duration,
) (bool, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE upload_leases
		 SET lease_expires_at = clock_timestamp() + make_interval(secs => $4),
		     updated_at = clock_timestamp()
		 WHERE upload_id = $1 AND claim_token = $2 AND operation = $3
		   AND lease_expires_at > clock_timestamp()`,
		uploadID, token, operation, ttl.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ReleaseUploadLease CAS-deletes a lease only when token and operation match.
func (s *Store) ReleaseUploadLease(ctx context.Context, uploadID, token, operation string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM upload_leases WHERE upload_id = $1 AND claim_token = $2 AND operation = $3`,
		uploadID, token, operation,
	)
	return err
}

// RecordUploadChunk records a verified, fsynced chunk file and advances the
// session offset in one token-fenced transaction. The caller must hold the
// upload advisory lock and an append lease.
func (s *Store) RecordUploadChunk(
	ctx context.Context,
	uploadID, claimToken string,
	offset, length int64,
	sha256Hex, fileName string,
) (int64, error) {
	if length <= 0 || len(sha256Hex) != 64 || fileName == "" {
		return 0, errors.New("invalid chunk record")
	}
	var newOffset int64
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var state string
		var bytesReceived, declared, chunkSize int64
		var finishing sql.NullTime
		var expiresLapsed bool
		err := tx.QueryRowContext(ctx,
			`SELECT state, bytes_received, declared_bytes, chunk_size, finishing_at,
			        expires_at <= clock_timestamp()
			 FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&state, &bytesReceived, &declared, &chunkSize, &finishing, &expiresLapsed)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUploadSessionNotActive
		}
		if err != nil {
			return err
		}
		if UploadState(state) == UploadFinishing {
			return ErrUploadFinishing
		}
		if UploadState(state).Terminal() {
			return &UploadTerminalError{State: UploadState(state)}
		}
		if state != string(UploadActive) || finishing.Valid || expiresLapsed {
			return ErrUploadExpired
		}
		var operation, token string
		var leaseExpired bool
		err = tx.QueryRowContext(ctx,
			`SELECT operation, claim_token, lease_expires_at <= clock_timestamp()
			 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&operation, &token, &leaseExpired)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUploadLeaseLost
		}
		if err != nil {
			return err
		}
		if operation != "append" || token != claimToken || leaseExpired {
			return ErrUploadLeaseLost
		}
		if bytesReceived != offset {
			return fmt.Errorf("offset mismatch: committed %d requested %d", bytesReceived, offset)
		}
		if length > chunkSize || offset+length > declared {
			return errors.New("chunk length exceeds declared upload bounds")
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO upload_chunks
			   (upload_id, chunk_offset, length, sha256, file_name, claim_token)
			 VALUES ($1, $2, $3, $4, $5, $6)`,
			uploadID, offset, length, sha256Hex, fileName, claimToken,
		)
		if err != nil {
			if stringsContainsUnique(err) {
				return ErrUploadChunkAlreadyCommitted
			}
			return err
		}
		newOffset = offset + length
		result, err := tx.ExecContext(ctx,
			`UPDATE upload_sessions
			 SET bytes_received = $2, updated_at = clock_timestamp()
			 WHERE upload_id = $1 AND state = 'active' AND bytes_received = $3`,
			uploadID, newOffset, offset,
		)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return ErrUploadLeaseLost
		}
		return nil
	})
	return newOffset, err
}

// RecordUploadDivergence increments resume attempts and durably fails an active
// session once attempts reach maxAttempts. Decisions use PostgreSQL time.
func (s *Store) RecordUploadDivergence(
	ctx context.Context,
	uploadID, reason string,
	maxAttempts int,
) (terminal bool, attempts int, err error) {
	if maxAttempts < 1 {
		maxAttempts = 5
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var state string
		var currentAttempts int
		if err := tx.QueryRowContext(ctx,
			`SELECT state, resume_attempts FROM upload_sessions
			 WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&state, &currentAttempts); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUploadSessionNotActive
			}
			return err
		}
		if UploadState(state) != UploadActive {
			attempts = currentAttempts
			return nil
		}
		currentAttempts++
		attempts = currentAttempts
		if currentAttempts >= maxAttempts {
			terminal = true
			_, err := tx.ExecContext(ctx,
				`UPDATE upload_sessions
				 SET state = 'failed', failure_reason = $2,
				     finishing_at = NULL, resume_attempts = $3,
				     updated_at = clock_timestamp()
				 WHERE upload_id = $1 AND state = 'active'`,
				uploadID, reason, currentAttempts,
			)
			if err == nil {
				_, _ = tx.ExecContext(ctx, `DELETE FROM upload_leases WHERE upload_id = $1`, uploadID)
			}
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE upload_sessions
			 SET resume_attempts = $2, failure_reason = $3, updated_at = clock_timestamp()
			 WHERE upload_id = $1 AND state = 'active'`,
			uploadID, currentAttempts, reason,
		)
		return err
	})
	return terminal, attempts, err
}

// StartUploadFinishing transitions a complete active session to finishing and
// installs the finish operation marker. The caller must hold the upload lock.
func (s *Store) StartUploadFinishing(
	ctx context.Context,
	uploadID string,
	holder FinishLeaseHolder,
) (*UploadSession, string, error) {
	var session *UploadSession
	token := ""
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		current, err := scanUploadSession(tx.QueryRowContext(ctx,
			"SELECT "+uploadSessionColumns+` FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`,
			uploadID,
		))
		if err != nil {
			return err
		}
		if current == nil {
			return sql.ErrNoRows
		}
		session = current
		switch {
		case current.State == UploadActive && current.Lapsed:
			return ErrUploadExpired
		case current.State == UploadFinishing:
			return ErrUploadFinishing
		case current.State.Terminal():
			return &UploadTerminalError{State: current.State}
		case current.State != UploadActive:
			return ErrUploadSessionNotActive
		}
		if current.BytesReceived != current.DeclaredBytes {
			return &UploadIncompleteError{Offset: current.BytesReceived}
		}
		if _, err := tx.ExecContext(ctx,
			`SELECT 1 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
		); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		token, err = newLeaseToken()
		if err != nil {
			return err
		}
		// The transition installs an immediately reclaimable finish marker;
		// the finish worker rotates it into a live TTL lease under its lock.
		_, err = tx.ExecContext(ctx,
			`INSERT INTO upload_leases
			   (upload_id, claim_token, operation, holder_instance_id,
			    holder_backend_pid, holder_backend_start, lease_expires_at, updated_at)
			 VALUES ($1, $2, 'finish', $3, $4, $5, clock_timestamp(), clock_timestamp())
			 ON CONFLICT (upload_id) DO UPDATE SET
			   claim_token = excluded.claim_token,
			   operation = 'finish',
			   holder_instance_id = excluded.holder_instance_id,
			   holder_backend_pid = excluded.holder_backend_pid,
			   holder_backend_start = excluded.holder_backend_start,
			   lease_expires_at = excluded.lease_expires_at,
			   updated_at = clock_timestamp()`,
			uploadID, token, holder.InstanceID, holder.BackendPID, holder.BackendStart,
		)
		if err != nil {
			return err
		}
		var finishingAt sql.NullString
		err = tx.QueryRowContext(ctx,
			`UPDATE upload_sessions
			 SET state = 'finishing', finishing_at = COALESCE(finishing_at, clock_timestamp()),
			     updated_at = clock_timestamp()
			 WHERE upload_id = $1 AND state = 'active'
			 RETURNING `+tsNullCol("finishing_at"), uploadID,
		).Scan(&finishingAt)
		if err != nil {
			return err
		}
		current.State = UploadFinishing
		current.Lapsed = false
		current.FinishingAt = stringPtrFromNull(finishingAt)
		session = current
		return nil
	})
	return session, token, err
}

// ClaimFinishLease claims or steals an expired finishing lease. The caller must
// hold the per-upload advisory lock. An unexpired finish lease blocks takeover.
func (s *Store) ClaimFinishLease(
	ctx context.Context,
	uploadID string,
	holder FinishLeaseHolder,
	ttl time.Duration,
	maxFinishDuration time.Duration,
) (*UploadSession, string, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	if maxFinishDuration <= 0 {
		maxFinishDuration = 30 * time.Minute
	}
	var session *UploadSession
	token := ""
	finishBudgetExceeded := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		current, err := scanUploadSession(tx.QueryRowContext(ctx,
			"SELECT "+uploadSessionColumns+` FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`,
			uploadID,
		))
		if err != nil {
			return err
		}
		if current == nil {
			return nil
		}
		session = current
		if current.State != UploadFinishing {
			return nil
		}
		var budgetExceeded bool
		if err := tx.QueryRowContext(ctx,
			`SELECT finishing_at IS NOT NULL AND finishing_at <= clock_timestamp()
			   - make_interval(secs => $2)
			 FROM upload_sessions WHERE upload_id = $1`,
			uploadID, maxFinishDuration.Seconds(),
		).Scan(&budgetExceeded); err != nil {
			return err
		}
		if budgetExceeded {
			if _, err := tx.ExecContext(ctx,
				`UPDATE upload_sessions
				 SET state = 'failed', failure_reason = 'finish_timeout',
				     finishing_at = NULL, updated_at = clock_timestamp()
				 WHERE upload_id = $1 AND state = 'finishing'`, uploadID,
			); err != nil {
				return err
			}
			_, _ = tx.ExecContext(ctx, `DELETE FROM upload_leases WHERE upload_id = $1`, uploadID)
			session.State = UploadFailed
			reason := "finish_timeout"
			session.FailureReason = &reason
			session.FinishingAt = nil
			finishBudgetExceeded = true
			return nil
		}
		var operation, existingToken string
		var leaseExpired, hasLease bool
		err = tx.QueryRowContext(ctx,
			`SELECT operation, claim_token, lease_expires_at <= clock_timestamp()
			 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
		).Scan(&operation, &existingToken, &leaseExpired)
		if err == nil {
			hasLease = true
			if operation == "finish" && !leaseExpired {
				return ErrUploadLeaseHeld
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if session, err = scanUploadSession(tx.QueryRowContext(ctx,
			"SELECT "+uploadSessionColumns+` FROM upload_sessions WHERE upload_id = $1`, uploadID,
		)); err != nil {
			return err
		}
		token, err = newLeaseToken()
		if err != nil {
			return err
		}
		if hasLease {
			_, err = tx.ExecContext(ctx,
				`UPDATE upload_leases
				 SET claim_token = $2, operation = 'finish',
				     holder_instance_id = $3, holder_backend_pid = $4,
				     holder_backend_start = $5,
				     lease_expires_at = clock_timestamp() + make_interval(secs => $6),
				     updated_at = clock_timestamp()
				 WHERE upload_id = $1`,
				uploadID, token, holder.InstanceID, holder.BackendPID,
				holder.BackendStart, ttl.Seconds(),
			)
		} else {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO upload_leases
				   (upload_id, claim_token, operation, holder_instance_id,
				    holder_backend_pid, holder_backend_start, lease_expires_at, updated_at)
				 VALUES ($1, $2, 'finish', $3, $4, $5,
				         clock_timestamp() + make_interval(secs => $6), clock_timestamp())`,
				uploadID, token, holder.InstanceID, holder.BackendPID,
				holder.BackendStart, ttl.Seconds(),
			)
		}
		return err
	})
	if err != nil {
		return session, token, err
	}
	if finishBudgetExceeded {
		return session, "", ErrFinishBudgetExceeded
	}
	return session, token, nil
}

// AbortUploadSession applies DELETE semantics under the upload lock. Active
// unexpired sessions transition to aborted; lapsed active sessions transition
// to expired; aborted/expired are idempotent; finishing/completed/failed return
// typed conflicts.
func (s *Store) AbortUploadSession(ctx context.Context, uploadID string) (*UploadSession, error) {
	var session *UploadSession
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		current, err := scanUploadSession(tx.QueryRowContext(ctx,
			"SELECT "+uploadSessionColumns+` FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`,
			uploadID,
		))
		if err != nil {
			return err
		}
		if current == nil {
			return nil
		}
		session = current
		switch current.State {
		case UploadActive:
			to := UploadAborted
			if current.Lapsed {
				to = UploadExpired
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE upload_sessions SET state = $2, finishing_at = NULL,
				   updated_at = clock_timestamp()
				 WHERE upload_id = $1 AND state = 'active'`,
				uploadID, string(to),
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM upload_leases WHERE upload_id = $1`, uploadID); err != nil {
				return err
			}
			current.State = to
			current.Lapsed = false
			session = current
		case UploadAborted, UploadExpired:
			// Idempotent terminal.
		case UploadFinishing:
			return ErrUploadFinishing
		case UploadCompleted, UploadFailed:
			return &UploadTerminalError{State: current.State}
		default:
			return ErrUploadSessionNotActive
		}
		return nil
	})
	return session, err
}

// verifyFinishLeaseTx locks session then lease and verifies the finish token is
// current, of the finish operation, and unexpired. It is used inside the
// metadata completion transaction.
func verifyFinishLeaseTx(
	ctx context.Context,
	tx *sql.Tx,
	uploadID, claimToken string,
) (*UploadSession, error) {
	current, err := scanUploadSession(tx.QueryRowContext(ctx,
		"SELECT "+uploadSessionColumns+` FROM upload_sessions WHERE upload_id = $1 FOR UPDATE`,
		uploadID,
	))
	if err != nil {
		return nil, err
	}
	if current == nil || current.State != UploadFinishing {
		return nil, ErrUploadLeaseLost
	}
	var operation, token string
	var expired bool
	err = tx.QueryRowContext(ctx,
		`SELECT operation, claim_token, lease_expires_at <= clock_timestamp()
		 FROM upload_leases WHERE upload_id = $1 FOR UPDATE`, uploadID,
	).Scan(&operation, &token, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUploadLeaseLost
	}
	if err != nil {
		return nil, err
	}
	if operation != "finish" || token != claimToken || expired {
		return nil, ErrUploadLeaseLost
	}
	return current, nil
}

// FailFinishingUpload marks a finishing session failed under its current
// finish lease token and removes the lease.
func (s *Store) FailFinishingUpload(ctx context.Context, uploadID, claimToken, reason string) (bool, error) {
	if len(reason) > 1024 {
		reason = reason[:1024]
	}
	var changed bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := verifyFinishLeaseTx(ctx, tx, uploadID, claimToken); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE upload_sessions
			 SET state = 'failed', failure_reason = NULLIF($2, ''),
			     finishing_at = NULL, updated_at = clock_timestamp()
			 WHERE upload_id = $1 AND state = 'finishing'`,
			uploadID, reason,
		)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed = affected == 1
		_, err = tx.ExecContext(ctx,
			`DELETE FROM upload_leases WHERE upload_id = $1 AND claim_token = $2 AND operation = 'finish'`,
			uploadID, claimToken,
		)
		return err
	})
	return changed, err
}
