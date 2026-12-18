package store

import (
	"context"
	"database/sql"
	"errors"
)

// EmailLeaseSeconds is how long a claimed email job stays owned before a
// restart or tick may reclaim it. It is longer than the SMTP send deadline.
const EmailLeaseSeconds = 120

const emailJobColumns = `id, purpose, auth_sub, delivery_id, to_address,
	verification_url, state, skip_reason, attempts, next_attempt_at,
	leased_until, sent_at, claim_token, last_error, created_at, updated_at`

func scanEmailJob(row interface{ Scan(dest ...any) error }) (*EmailJob, error) {
	var (
		job             EmailJob
		deliveryID      sql.NullString
		verificationURL sql.NullString
		skipReason      sql.NullString
		nextAttemptAt   sql.NullInt64
		leasedUntil     sql.NullInt64
		sentAt          sql.NullInt64
		claimToken      sql.NullString
		lastError       sql.NullString
	)
	if err := row.Scan(
		&job.ID, &job.Purpose, &job.AuthSub, &deliveryID, &job.ToAddress,
		&verificationURL, &job.State, &skipReason, &job.Attempts,
		&nextAttemptAt, &leasedUntil, &sentAt, &claimToken, &lastError,
		&job.CreatedAt, &job.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if deliveryID.Valid {
		value := deliveryID.String
		job.DeliveryID = &value
	}
	if verificationURL.Valid {
		value := verificationURL.String
		job.VerificationURL = &value
	}
	if skipReason.Valid {
		value := skipReason.String
		job.SkipReason = &value
	}
	job.NextAttemptAt = nullInt64Ptr(nextAttemptAt)
	job.LeasedUntil = nullInt64Ptr(leasedUntil)
	job.SentAt = nullInt64Ptr(sentAt)
	if claimToken.Valid {
		value := claimToken.String
		job.ClaimToken = &value
	}
	if lastError.Valid {
		value := lastError.String
		job.LastError = &value
	}
	return &job, nil
}

func nullInt64Ptr(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	out := value.Int64
	return &out
}

func insertEmailJob(ctx context.Context, tx *sql.Tx, job EmailJob) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO email_jobs
		 (id, purpose, auth_sub, delivery_id, to_address, verification_url,
		  state, skip_reason, attempts, next_attempt_at, leased_until, sent_at,
		  claim_token, last_error, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		job.ID, job.Purpose, job.AuthSub, nullString(job.DeliveryID), job.ToAddress,
		nullString(job.VerificationURL), job.State, nullString(job.SkipReason),
		job.Attempts, nullInt(job.NextAttemptAt), nullInt(job.LeasedUntil),
		nullInt(job.SentAt), nullString(job.ClaimToken), nullString(job.LastError),
		job.CreatedAt, job.UpdatedAt,
	)
	return err
}

func queryEmailJobs(ctx context.Context, q queryer, query string, args ...any) ([]EmailJob, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	jobs := []EmailJob{}
	for rows.Next() {
		job, err := scanEmailJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, *job)
	}
	return jobs, rows.Err()
}

func (s *Store) GetEmailJob(ctx context.Context, id string) (*EmailJob, error) {
	return scanEmailJob(s.db.QueryRowContext(ctx,
		`SELECT `+emailJobColumns+` FROM email_jobs WHERE id = ?`, id))
}

// ReclaimExpiredEmailJobs returns expired sending leases to pending and clears
// their claim tokens. It runs at startup and on each worker tick.
func (s *Store) ReclaimExpiredEmailJobs(ctx context.Context, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE email_jobs
		 SET state = 'pending', leased_until = NULL, claim_token = NULL,
		     next_attempt_at = ?, updated_at = ?
		 WHERE state = 'sending' AND (leased_until IS NULL OR leased_until <= ?)`,
		now, now, now,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func skipEmailJobTx(ctx context.Context, tx *sql.Tx, id, reason string, now int64) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE email_jobs
		 SET state = 'skipped', skip_reason = ?, leased_until = NULL,
		     claim_token = NULL, updated_at = ?
		 WHERE id = ? AND state = 'pending'`,
		reason, now, id,
	)
	return err
}

// skipReasonForPending checks the current address and preference state for a
// pending job in the same transaction as the claim. It returns an empty string
// when the job may still be sent.
func skipReasonForPending(ctx context.Context, tx *sql.Tx, job *EmailJob, emailEnabled bool, now int64) (string, error) {
	if !emailEnabled {
		return "email_disabled", nil
	}
	if job.Purpose == EmailPurposeForward {
		var (
			address    string
			verifiedAt sql.NullInt64
		)
		err := tx.QueryRowContext(ctx,
			`SELECT address, verified_at FROM email_addresses WHERE auth_sub = ?`,
			job.AuthSub,
		).Scan(&address, &verifiedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return "address_changed", nil
		}
		if err != nil {
			return "", err
		}
		if address != job.ToAddress {
			return "address_changed", nil
		}
		if !verifiedAt.Valid {
			return "no_verified_address", nil
		}
		var forward int
		err = tx.QueryRowContext(ctx,
			`SELECT forward_to_email FROM email_preferences WHERE auth_sub = ?`,
			job.AuthSub,
		).Scan(&forward)
		if errors.Is(err, sql.ErrNoRows) {
			forward = 0
		} else if err != nil {
			return "", err
		}
		if forward != 1 {
			return "forwarding_disabled", nil
		}
		return "", nil
	}
	// Verification jobs are bound to the current address, an unverified row,
	// and an unexpired stored hash. A replacement, confirmation, or expired
	// token skips them before sending an unusable link.
	var (
		address    string
		verifiedAt sql.NullInt64
		hash       sql.NullString
		expiresAt  sql.NullInt64
	)
	err := tx.QueryRowContext(ctx,
		`SELECT address, verified_at, verification_hash, verification_expires_at
		 FROM email_addresses WHERE auth_sub = ?`,
		job.AuthSub,
	).Scan(&address, &verifiedAt, &hash, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "address_changed", nil
	}
	if err != nil {
		return "", err
	}
	if verifiedAt.Valid || address != job.ToAddress || !hash.Valid ||
		!expiresAt.Valid || expiresAt.Int64 <= now {
		return "address_changed", nil
	}
	return "", nil
}

// EmailLimits carries the settings-backed worker caps. Limits <= 0 disable the
// respective cap.
type EmailLimits struct {
	GlobalPerMinute     int
	PerRecipientPerHour int
	LeaseSeconds        int
}

// ClaimNextEmailJob claims one due pending job in a short write transaction.
// Invalid pending jobs (address replaced/removed, forwarding disabled, email
// disabled) are marked skipped as they are encountered. Job-level rate limits
// are checked before claiming; when throttled it returns (nil, nil).
func (s *Store) ClaimNextEmailJob(ctx context.Context, now int64, limits EmailLimits, emailEnabled bool) (*EmailJob, error) {
	lease := limits.LeaseSeconds
	if lease <= 0 {
		lease = EmailLeaseSeconds
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Walk due rows; skip stale ones without claiming. Bound work per call.
	const maxInspect = 100
	for inspected := 0; inspected < maxInspect; inspected++ {
		job, err := scanEmailJob(tx.QueryRowContext(ctx,
			`SELECT `+emailJobColumns+` FROM email_jobs
			 WHERE state = 'pending' AND next_attempt_at IS NOT NULL AND next_attempt_at <= ?
			 ORDER BY next_attempt_at ASC, created_at ASC, id ASC LIMIT 1`,
			now,
		))
		if err != nil {
			return nil, err
		}
		if job == nil {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return nil, nil
		}
		reason, err := skipReasonForPending(ctx, tx, job, emailEnabled, now)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			if err := skipEmailJobTx(ctx, tx, job.ID, reason, now); err != nil {
				return nil, err
			}
			continue
		}
		if limits.GlobalPerMinute > 0 {
			var sent int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM email_jobs WHERE sent_at IS NOT NULL AND sent_at > ?`,
				now-60,
			).Scan(&sent); err != nil {
				return nil, err
			}
			if sent >= limits.GlobalPerMinute {
				// Leave it pending; commit any skips performed above and
				// release the write transaction promptly.
				if err := tx.Commit(); err != nil {
					return nil, err
				}
				return nil, nil
			}
		}
		if limits.PerRecipientPerHour > 0 {
			var sent int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM email_jobs
				 WHERE auth_sub = ? AND sent_at IS NOT NULL AND sent_at > ?`,
				job.AuthSub, now-3600,
			).Scan(&sent); err != nil {
				return nil, err
			}
			if sent >= limits.PerRecipientPerHour {
				if err := tx.Commit(); err != nil {
					return nil, err
				}
				return nil, nil
			}
		}
		token := NewID()
		leasedUntil := now + int64(lease)
		// The claim CAS is on state=pending so concurrent claim attempts
		// cannot both win.
		if _, err := tx.ExecContext(ctx,
			`UPDATE email_jobs
			 SET state = 'sending', attempts = attempts + 1, claim_token = ?,
			     leased_until = ?, updated_at = ?
			 WHERE id = ? AND state = 'pending'`,
			token, leasedUntil, now, job.ID,
		); err != nil {
			return nil, err
		}
		claimed, err := scanEmailJob(tx.QueryRowContext(ctx,
			`SELECT `+emailJobColumns+` FROM email_jobs WHERE id = ?`, job.ID))
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return claimed, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return nil, nil
}

// CompleteEmailJobSent records a successful send only when the caller still
// owns the claim token. A false result means the claim was lost or reclaimed.
func (s *Store) CompleteEmailJobSent(ctx context.Context, id, claimToken string, now int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE email_jobs
		 SET state = 'sent', sent_at = ?, leased_until = NULL, claim_token = NULL,
		     last_error = NULL, updated_at = ?
		 WHERE id = ? AND state = 'sending' AND claim_token = ?`,
		now, now, id, claimToken,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return changed == 1, nil
}

// RetryOrFailEmailJob records a transient or permanent failure with the claim
// token CAS. When attempts reaches maxAttempts the job becomes failed;
// otherwise it returns to pending at nextAttemptAt.
func (s *Store) RetryOrFailEmailJob(ctx context.Context, id, claimToken, errorCode string, attempts, maxAttempts int, nextAttemptAt, now int64) (string, error) {
	state := EmailStatePending
	var next any = nextAttemptAt
	if attempts >= maxAttempts {
		state = EmailStateFailed
		next = nil
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE email_jobs
		 SET state = ?, last_error = ?, next_attempt_at = ?, leased_until = NULL,
		     claim_token = NULL, updated_at = ?
		 WHERE id = ? AND state = 'sending' AND claim_token = ?`,
		state, errorCode, next, now, id, claimToken,
	)
	if err != nil {
		return "", err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if changed == 0 {
		return "", ErrClaimLost
	}
	return state, nil
}

// RetryFailedEmailJob is the admin-only failed -> pending transition. It resets
// attempts, backoff, and error state.
func (s *Store) RetryFailedEmailJob(ctx context.Context, id string, now int64) (*EmailJob, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE email_jobs
		 SET state = 'pending', attempts = 0, next_attempt_at = ?, sent_at = NULL,
		     leased_until = NULL, claim_token = NULL, last_error = NULL,
		     updated_at = ?
		 WHERE id = ? AND state = 'failed'`,
		now, now, id,
	)
	if err != nil {
		return nil, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed == 0 {
		job, err := s.GetEmailJob(ctx, id)
		if err != nil {
			return nil, err
		}
		if job == nil {
			return nil, ErrNotFound
		}
		return nil, ErrInvalidEmailState
	}
	return s.GetEmailJob(ctx, id)
}

// ListEmailJobs returns jobs for tests and administration helpers, ordered by
// creation time.
func (s *Store) ListEmailJobs(ctx context.Context) ([]EmailJob, error) {
	return queryEmailJobs(ctx, s.db,
		`SELECT `+emailJobColumns+` FROM email_jobs ORDER BY created_at ASC, id ASC`)
}

// LastEmailError returns a sanitized error code for tests/diagnostics.
func (s *Store) LastEmailError(ctx context.Context, id string) (string, error) {
	var value sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT last_error FROM email_jobs WHERE id = ?`, id).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !value.Valid {
		return "", nil
	}
	return value.String, nil
}
