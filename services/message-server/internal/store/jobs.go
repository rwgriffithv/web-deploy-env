package store

import (
	"context"
	"database/sql"
	"errors"
)

// EmailLeaseSeconds is how long a claimed email job stays owned before a
// restart or tick may reclaim it.
const EmailLeaseSeconds = 120

const emailJobColumns = `id, purpose, auth_sub, delivery_id, to_address,
	verification_url, state, skip_reason, attempts, next_attempt_at,
	leased_until, sent_at, claim_token, last_error, created_at, updated_at`

func scanEmailJob(row interface{ Scan(dest ...any) error }) (*EmailJob, error) {
	var (
		job             EmailJob
		deliveryID      sql.NullString
		toAddress       sql.NullString
		verificationURL sql.NullString
		skipReason      sql.NullString
		nextAttemptAt   sql.NullInt64
		leasedUntil     sql.NullInt64
		sentAt          sql.NullInt64
		claimToken      sql.NullString
		lastError       sql.NullString
	)
	if err := row.Scan(
		&job.ID, &job.Purpose, &job.AuthSub, &deliveryID, &toAddress,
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
	if toAddress.Valid {
		value := toAddress.String
		job.ToAddress = &value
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
		job.ID, job.Purpose, job.AuthSub, nullString(job.DeliveryID), nullString(job.ToAddress),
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

// ReclaimExpiredEmailJobs returns expired sending leases to pending.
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
		 SET state = 'skipped', skip_reason = ?, to_address = NULL,
		     verification_url = NULL, leased_until = NULL, claim_token = NULL,
		     updated_at = ?
		 WHERE id = ? AND state = 'pending'`,
		reason, now, id,
	)
	return err
}

// skipReasonForPending checks current eligibility before claim/send. It returns
// an empty string when the job may still be sent. All suppression reasons are
// internal and never exposed to senders.
func skipReasonForPending(ctx context.Context, tx *sql.Tx, job *EmailJob, emailEnabled bool, now int64) (string, error) {
	if !emailEnabled {
		return "email_disabled", nil
	}
	if job.ToAddress == nil || *job.ToAddress == "" {
		// Let the claim proceed so the worker rejects the malformed snapshot
		// as an invalid job instead of treating it as an eligibility skip.
		return "", nil
	}
	if job.Purpose == EmailPurposeNotification {
		if job.DeliveryID == nil {
			return "source_unavailable", nil
		}
		var (
			messageID      string
			deliveryDelete sql.NullInt64
			groupDelete    sql.NullInt64
			senderAuthSub  sql.NullString
			threadID       sql.NullString
			groupID        sql.NullString
			groupLabel     sql.NullString
		)
		err := tx.QueryRowContext(ctx,
			`SELECT m.id, d.deleted_at, g.deleted_at, m.sender_auth_sub,
			        m.thread_id, m.group_id, g.label
			 FROM email_jobs ej
			 JOIN deliveries d ON d.id = ej.delivery_id
			 JOIN messages m ON m.id = d.message_id
			 LEFT JOIN groups g ON g.id = m.group_id
			 WHERE ej.id = ?`, job.ID,
		).Scan(&messageID, &deliveryDelete, &groupDelete, &senderAuthSub,
			&threadID, &groupID, &groupLabel)
		if errors.Is(err, sql.ErrNoRows) {
			return "source_unavailable", nil
		}
		if err != nil {
			return "", err
		}
		if deliveryDelete.Valid || (groupID.Valid && !groupLabel.Valid) || groupDelete.Valid {
			return "source_unavailable", nil
		}
		var (
			address    string
			verifiedAt sql.NullInt64
		)
		err = tx.QueryRowContext(ctx,
			`SELECT address, verified_at FROM email_addresses WHERE auth_sub = ?`,
			job.AuthSub,
		).Scan(&address, &verifiedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return "no_verified_address", nil
		}
		if err != nil {
			return "", err
		}
		if !verifiedAt.Valid {
			return "no_verified_address", nil
		}
		if address != *job.ToAddress {
			return "address_changed", nil
		}
		category := NotificationCategoryGroup
		if threadID.Valid && threadID.String != "" {
			category = NotificationCategoryThread
		} else if !groupID.Valid || (groupLabel.Valid && groupLabel.String == ReservedDirectLabel) {
			category = NotificationCategoryDirect
		}
		prefs, err := getPreferencesQ(ctx, tx, job.AuthSub)
		if err != nil {
			return "", err
		}
		var senderPtr *string
		if senderAuthSub.Valid {
			value := senderAuthSub.String
			senderPtr = &value
		}
		if !preferenceToggleAllows(prefs, category) {
			return "notifications_disabled", nil
		}
		if senderPtr != nil && preferenceMutesSender(prefs, category, *senderPtr) {
			return "sender_muted", nil
		}
		return "", nil
	}
	// Verification jobs are bound to the current address, an unverified row,
	// and an unexpired stored hash.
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
	if verifiedAt.Valid || address != *job.ToAddress || !hash.Valid ||
		!expiresAt.Valid || expiresAt.Int64 <= now {
		return "address_changed", nil
	}
	return "", nil
}

func preferenceToggleAllows(prefs NotificationPreferences, category string) bool {
	switch category {
	case NotificationCategoryThread:
		return prefs.Thread
	case NotificationCategoryDirect:
		return prefs.Direct
	default:
		return prefs.Group
	}
}

func preferenceMutesSender(prefs NotificationPreferences, category, sender string) bool {
	var muted []string
	switch category {
	case NotificationCategoryThread:
		muted = prefs.MutedThread
	case NotificationCategoryDirect:
		muted = prefs.MutedDirect
	default:
		muted = prefs.MutedGroup
	}
	for _, value := range muted {
		if value == sender {
			return true
		}
	}
	return false
}

type EmailLimits struct {
	GlobalPerMinute     int
	PerRecipientPerHour int
	LeaseSeconds        int
}

func emailJobKeysetClause(query string, args []any, hasCursor bool, nextAttemptAt, createdAt int64, id string) (string, []any) {
	if !hasCursor {
		return query, args
	}
	query += ` AND (next_attempt_at > ? OR (next_attempt_at = ? AND (created_at > ? OR (created_at = ? AND id > ?))))`
	args = append(args, nextAttemptAt, nextAttemptAt, createdAt, createdAt, id)
	return query, args
}

// ClaimNextEmailJob claims one due pending job in a short write transaction.
// It returns the claimed job, the number of skip-eligible due jobs transitioned
// to skipped in this call, and an error. A skip sweep runs before the global
// and recipient caps, and the recipient-cap candidate query filters capped
// recipients in SQL so one capped recipient cannot block unrelated recipients.
func (s *Store) ClaimNextEmailJob(ctx context.Context, now int64, limits EmailLimits, emailEnabled bool) (*EmailJob, int, error) {
	lease := limits.LeaseSeconds
	if lease <= 0 {
		lease = EmailLeaseSeconds
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	const maxInspect = 100
	skipped := 0

	// Phase 1: skip sweep before any cap check.
	sweepQuery := `SELECT ` + emailJobColumns + ` FROM email_jobs
		WHERE state = 'pending' AND next_attempt_at IS NOT NULL AND next_attempt_at <= ?`
	var sweepHasCursor bool
	var sweepNext, sweepCreated int64
	var sweepID string
	for inspected := 0; inspected < maxInspect; inspected++ {
		query, args := emailJobKeysetClause(sweepQuery, []any{now},
			sweepHasCursor, sweepNext, sweepCreated, sweepID)
		query += ` ORDER BY next_attempt_at ASC, created_at ASC, id ASC LIMIT 1`
		job, err := scanEmailJob(tx.QueryRowContext(ctx, query, args...))
		if err != nil {
			return nil, 0, err
		}
		if job == nil {
			break
		}
		sweepNext = *job.NextAttemptAt
		sweepCreated = job.CreatedAt
		sweepID = job.ID
		sweepHasCursor = true
		reason, err := skipReasonForPending(ctx, tx, job, emailEnabled, now)
		if err != nil {
			return nil, 0, err
		}
		if reason == "" {
			continue
		}
		if err := skipEmailJobTx(ctx, tx, job.ID, reason, now); err != nil {
			return nil, 0, err
		}
		skipped++
	}

	// Phase 2: global cap once after the skip sweep.
	if limits.GlobalPerMinute > 0 {
		var sent int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM email_jobs WHERE sent_at IS NOT NULL AND sent_at > ?`,
			now-60,
		).Scan(&sent); err != nil {
			return nil, 0, err
		}
		if sent >= limits.GlobalPerMinute {
			if err := tx.Commit(); err != nil {
				return nil, 0, err
			}
			return nil, skipped, nil
		}
	}

	// Phase 3: recipient-cap candidate query with a bounded keyset loop.
	candidateQuery := `SELECT ` + emailJobColumns + ` FROM email_jobs
		WHERE state = 'pending' AND next_attempt_at IS NOT NULL AND next_attempt_at <= ?`
	var candidateHasCursor bool
	var candidateNext, candidateCreated int64
	var candidateID string
	for inspected := 0; inspected < maxInspect; inspected++ {
		query, args := emailJobKeysetClause(candidateQuery, []any{now},
			candidateHasCursor, candidateNext, candidateCreated, candidateID)
		if limits.PerRecipientPerHour > 0 {
			query += ` AND ((SELECT COUNT(*) FROM email_jobs capped
				WHERE capped.auth_sub = email_jobs.auth_sub
				  AND capped.sent_at IS NOT NULL AND capped.sent_at > ?) < ?)`
			args = append(args, now-3600, limits.PerRecipientPerHour)
		}
		query += ` ORDER BY next_attempt_at ASC, created_at ASC, id ASC LIMIT 1`
		job, err := scanEmailJob(tx.QueryRowContext(ctx, query, args...))
		if err != nil {
			return nil, 0, err
		}
		if job == nil {
			break
		}
		candidateNext = *job.NextAttemptAt
		candidateCreated = job.CreatedAt
		candidateID = job.ID
		candidateHasCursor = true
		reason, err := skipReasonForPending(ctx, tx, job, emailEnabled, now)
		if err != nil {
			return nil, 0, err
		}
		if reason != "" {
			if err := skipEmailJobTx(ctx, tx, job.ID, reason, now); err != nil {
				return nil, 0, err
			}
			skipped++
			continue
		}
		token := NewID()
		leasedUntil := now + int64(lease)
		update, err := tx.ExecContext(ctx,
			`UPDATE email_jobs
			 SET state = 'sending', attempts = attempts + 1, claim_token = ?,
			     leased_until = ?, updated_at = ?
			 WHERE id = ? AND state = 'pending'`,
			token, leasedUntil, now, job.ID,
		)
		if err != nil {
			return nil, 0, err
		}
		changed, err := update.RowsAffected()
		if err != nil {
			return nil, 0, err
		}
		if changed != 1 {
			return nil, 0, ErrClaimLost
		}
		claimed, err := scanEmailJob(tx.QueryRowContext(ctx,
			`SELECT `+emailJobColumns+` FROM email_jobs WHERE id = ?`, job.ID))
		if err != nil {
			return nil, 0, err
		}
		if claimed == nil {
			return nil, 0, ErrClaimLost
		}
		if err := tx.Commit(); err != nil {
			return nil, 0, err
		}
		return claimed, skipped, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return nil, skipped, nil
}

func (s *Store) CompleteEmailJobSent(ctx context.Context, id, claimToken string, now int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE email_jobs
		 SET state = 'sent', sent_at = ?, to_address = NULL,
		     verification_url = NULL, leased_until = NULL, claim_token = NULL,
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

// RetryFailedEmailJob is the service-token operational retry for failed jobs.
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
