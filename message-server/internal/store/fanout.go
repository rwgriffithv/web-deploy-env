package store

import (
	"context"
	"database/sql"
	"errors"
)

const (
	FanoutStatePending  = "pending"
	FanoutStateSending  = "sending"
	FanoutStateComplete = "complete"
	FanoutStateFailed   = "failed"

	// FanoutLeaseSeconds is how long a claimed fan-out job stays owned before
	// a restart, tick, or batch CAS considers the lease expired.
	FanoutLeaseSeconds = 120
)

// FanoutJob is one durable audience delivery job. Audience metadata (kind,
// group, membership version, target count) is joined from audiences; GroupID
// is empty and MembershipVersion is 0 for explicit audiences.
type FanoutJob struct {
	MessageID         string  `json:"messageId"`
	AudienceID        string  `json:"-"`
	AudienceKind      string  `json:"audienceKind"`
	GroupID           string  `json:"groupId"`
	MembershipVersion int     `json:"membershipVersion"`
	CursorAuthSub     *string `json:"-"`
	TargetCount       int     `json:"targetCount"`
	DeliveredCount    int     `json:"deliveredCount"`
	State             string  `json:"state"`
	Attempts          int     `json:"attempts"`
	NextAttemptAt     *int64  `json:"-"`
	LeasedUntil       *int64  `json:"-"`
	ClaimToken        *string `json:"-"`
	LastError         *string `json:"lastError,omitempty"`
	CreatedAt         int64   `json:"createdAt"`
	UpdatedAt         int64   `json:"updatedAt"`
	FailedAt          *int64  `json:"failedAt,omitempty"`
	CompletedAt       *int64  `json:"-"`
}

// FanoutJobCursor is the admin fan-out list keyset position.
type FanoutJobCursor struct {
	CreatedAt int64
	MessageID string
}

const fanoutJobColumns = `fj.message_id, fj.cursor_auth_sub, fj.delivered_count,
	fj.state, fj.attempts, fj.next_attempt_at, fj.leased_until, fj.claim_token,
	fj.last_error, fj.created_at, fj.updated_at, fj.failed_at, fj.completed_at,
	a.id, a.kind, COALESCE(a.group_id, ''), COALESCE(a.membership_version, 0), a.target_count`

const fanoutJobFrom = `fanout_jobs fj JOIN audiences a ON a.id = fj.audience_id`

func scanFanoutJob(row interface{ Scan(dest ...any) error }) (*FanoutJob, error) {
	var (
		job           FanoutJob
		cursorAuthSub sql.NullString
		nextAttemptAt sql.NullInt64
		leasedUntil   sql.NullInt64
		claimToken    sql.NullString
		lastError     sql.NullString
		failedAt      sql.NullInt64
		completedAt   sql.NullInt64
	)
	if err := row.Scan(
		&job.MessageID, &cursorAuthSub, &job.DeliveredCount, &job.State,
		&job.Attempts, &nextAttemptAt, &leasedUntil, &claimToken, &lastError,
		&job.CreatedAt, &job.UpdatedAt, &failedAt, &completedAt,
		&job.AudienceID, &job.AudienceKind, &job.GroupID, &job.MembershipVersion, &job.TargetCount,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if cursorAuthSub.Valid {
		value := cursorAuthSub.String
		job.CursorAuthSub = &value
	}
	job.NextAttemptAt = nullInt64Ptr(nextAttemptAt)
	job.LeasedUntil = nullInt64Ptr(leasedUntil)
	if claimToken.Valid {
		value := claimToken.String
		job.ClaimToken = &value
	}
	if lastError.Valid {
		value := lastError.String
		job.LastError = &value
	}
	job.FailedAt = nullInt64Ptr(failedAt)
	job.CompletedAt = nullInt64Ptr(completedAt)
	return &job, nil
}

func getFanoutJobQ(ctx context.Context, q queryer, messageID string) (*FanoutJob, error) {
	return scanFanoutJob(q.QueryRowContext(ctx,
		`SELECT `+fanoutJobColumns+` FROM `+fanoutJobFrom+` WHERE fj.message_id = ?`,
		messageID,
	))
}

// GetFanoutJob returns the fan-out job for a message, or nil when none exists.
func (s *Store) GetFanoutJob(ctx context.Context, messageID string) (*FanoutJob, error) {
	return getFanoutJobQ(ctx, s.db, messageID)
}

// ReclaimExpiredFanoutJobs re-queues expired sending leases while attempts
// remain, or transitions them to failed with lease_expired.
func (s *Store) ReclaimExpiredFanoutJobs(ctx context.Context, now int64, maxAttempts int) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT `+fanoutJobColumns+` FROM `+fanoutJobFrom+`
		 WHERE fj.state = 'sending' AND (fj.leased_until IS NULL OR fj.leased_until <= ?)`,
		now,
	)
	if err != nil {
		return 0, err
	}
	expired := []FanoutJob{}
	for rows.Next() {
		job, err := scanFanoutJob(rows)
		if err != nil {
			_ = rows.Close()
			return 0, err
		}
		expired = append(expired, *job)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	for _, job := range expired {
		if job.Attempts < maxAttempts {
			if _, err := tx.ExecContext(ctx,
				`UPDATE fanout_jobs
				 SET state = 'pending', next_attempt_at = ?, leased_until = NULL,
				     claim_token = NULL, updated_at = ?
				 WHERE message_id = ? AND state = 'sending'`,
				now, now, job.MessageID,
			); err != nil {
				return 0, err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE fanout_jobs
			 SET state = 'failed', failed_at = ?, next_attempt_at = NULL,
			     leased_until = NULL, claim_token = NULL,
			     last_error = 'lease_expired', updated_at = ?
			 WHERE message_id = ? AND state = 'sending'`,
			now, now, job.MessageID,
		); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(expired)), nil
}

// ClaimNextFanoutJob claims one due pending fan-out job with a lease.
func (s *Store) ClaimNextFanoutJob(ctx context.Context, now int64, maxAttempts int) (*FanoutJob, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	job, err := scanFanoutJob(tx.QueryRowContext(ctx,
		`SELECT `+fanoutJobColumns+` FROM `+fanoutJobFrom+`
		 WHERE fj.state = 'pending' AND fj.next_attempt_at IS NOT NULL
		   AND fj.next_attempt_at <= ? AND fj.attempts < ?
		 ORDER BY fj.next_attempt_at ASC, fj.created_at ASC, fj.message_id ASC LIMIT 1`,
		now, maxAttempts,
	))
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, nil
	}
	token := NewID()
	lease := now + FanoutLeaseSeconds
	result, err := tx.ExecContext(ctx,
		`UPDATE fanout_jobs
		 SET state = 'sending', attempts = attempts + 1, claim_token = ?,
		     leased_until = ?, next_attempt_at = NULL, updated_at = ?
		 WHERE message_id = ? AND state = 'pending' AND attempts = ?`,
		token, lease, now, job.MessageID, job.Attempts,
	)
	if err != nil {
		return nil, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if changed != 1 {
		return nil, nil
	}
	claimed, err := scanFanoutJob(tx.QueryRowContext(ctx,
		`SELECT `+fanoutJobColumns+` FROM `+fanoutJobFrom+` WHERE fj.message_id = ?`,
		job.MessageID,
	))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

// FanoutBatchResult reports the outcome of one bounded fan-out batch.
type FanoutBatchResult struct {
	Selected  int
	Inserted  int
	Delivered int
	Target    int
	Remaining int
}

// ProcessFanoutBatch processes one bounded snapshot batch inside a write
// transaction. The claim CAS and lease renewal happen before any delivery or
// cursor write; a lost claim rolls the entire batch back.
func (s *Store) ProcessFanoutBatch(ctx context.Context, messageID, claimToken string, now int64, batchSize int, emailEnabled bool) (FanoutBatchResult, error) {
	result := FanoutBatchResult{}
	if batchSize <= 0 {
		batchSize = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	lease := now + FanoutLeaseSeconds
	cas, err := tx.ExecContext(ctx,
		`UPDATE fanout_jobs SET leased_until = ?, updated_at = ?
		 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
		lease, now, messageID, claimToken,
	)
	if err != nil {
		return result, err
	}
	changed, err := cas.RowsAffected()
	if err != nil {
		return result, err
	}
	if changed != 1 {
		return result, ErrClaimLost
	}
	job, err := getFanoutJobQ(ctx, tx, messageID)
	if err != nil {
		return result, err
	}
	if job == nil {
		return result, ErrNotFound
	}
	result.Target = job.TargetCount
	result.Delivered = job.DeliveredCount
	remainingBudget := job.TargetCount - job.DeliveredCount
	if remainingBudget < 0 {
		remainingBudget = 0
	}
	limit := batchSize
	if remainingBudget < limit {
		limit = remainingBudget
	}
	if limit == 0 {
		if err := tx.Commit(); err != nil {
			return result, err
		}
		return result, nil
	}

	var senderAuthSub sql.NullString
	var forwardToEmail int
	if err := tx.QueryRowContext(ctx,
		`SELECT sender_auth_sub, forward_to_email FROM messages WHERE id = ?`,
		messageID,
	).Scan(&senderAuthSub, &forwardToEmail); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return result, ErrNotFound
		}
		return result, err
	}

	var rows *sql.Rows
	if job.AudienceKind == AudienceKindGroup {
		rows, err = tx.QueryContext(ctx,
			`SELECT gm.auth_sub
			 FROM group_memberships gm
			 WHERE gm.group_id = ?
			   AND gm.added_version <= ?
			   AND (gm.removed_version IS NULL OR gm.removed_version > ?)
			   AND (? IS NULL OR gm.auth_sub > ?)
			   AND (? IS NULL OR gm.auth_sub <> ?)
			 ORDER BY gm.auth_sub ASC LIMIT ?`,
			job.GroupID, job.MembershipVersion, job.MembershipVersion,
			nullString(job.CursorAuthSub), nullString(job.CursorAuthSub),
			nullString(ptrFromNullString(senderAuthSub)), nullString(ptrFromNullString(senderAuthSub)),
			limit,
		)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT ae.auth_sub
			 FROM audience_entries ae
			 WHERE ae.audience_id = ?
			   AND (? IS NULL OR ae.auth_sub > ?)
			 ORDER BY ae.auth_sub ASC LIMIT ?`,
			job.AudienceID,
			nullString(job.CursorAuthSub), nullString(job.CursorAuthSub),
			limit,
		)
	}
	if err != nil {
		return result, err
	}
	recipients := []string{}
	for rows.Next() {
		var authSub string
		if err := rows.Scan(&authSub); err != nil {
			_ = rows.Close()
			return result, err
		}
		recipients = append(recipients, authSub)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return result, err
	}
	_ = rows.Close()
	result.Selected = len(recipients)
	if len(recipients) == 0 {
		if err := tx.Commit(); err != nil {
			return result, err
		}
		return result, nil
	}

	inserted := 0
	for _, recipient := range recipients {
		deliveryID := NewID()
		res, err := tx.ExecContext(ctx,
			`INSERT INTO deliveries
			 (id, message_id, recipient_auth_sub, state, read_at, archived_at,
			  deleted_at, created_at, updated_at)
			 VALUES (?, ?, ?, 'unread', NULL, NULL, NULL, ?, ?)
			 ON CONFLICT(message_id, recipient_auth_sub) DO NOTHING`,
			deliveryID, messageID, recipient, now, now,
		)
		if err != nil {
			return result, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return result, err
		}
		if affected == 0 {
			continue
		}
		inserted++
		if forwardToEmail != 1 {
			continue
		}
		job, err := prepareForwardJobForDelivery(ctx, tx, recipient, deliveryID, now, emailEnabled)
		if err != nil {
			return result, err
		}
		if job == nil {
			continue
		}
		if err := insertEmailJobIgnoreConflict(ctx, tx, *job); err != nil {
			return result, err
		}
	}
	lastAuthSub := recipients[len(recipients)-1]
	res, err := tx.ExecContext(ctx,
		`UPDATE fanout_jobs
		 SET cursor_auth_sub = ?, delivered_count = delivered_count + ?,
		     leased_until = ?, updated_at = ?
		 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
		lastAuthSub, inserted, lease, now, messageID, claimToken,
	)
	if err != nil {
		return result, err
	}
	changed, err = res.RowsAffected()
	if err != nil {
		return result, err
	}
	if changed != 1 {
		return result, ErrClaimLost
	}
	result.Inserted = inserted
	result.Delivered = job.DeliveredCount + inserted
	if err := tx.Commit(); err != nil {
		return result, err
	}
	return result, nil
}

func ptrFromNullString(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	out := value.String
	return &out
}

// RemainingFanoutSnapshot counts snapshot rows after the stored cursor for the
// job's audience kind.
func RemainingFanoutSnapshot(ctx context.Context, q queryer, job *FanoutJob) (int, error) {
	var senderAuthSub sql.NullString
	var forwardToEmail int
	if err := q.QueryRowContext(ctx,
		`SELECT sender_auth_sub, forward_to_email FROM messages WHERE id = ?`,
		job.MessageID,
	).Scan(&senderAuthSub, &forwardToEmail); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	var count int
	var err error
	if job.AudienceKind == AudienceKindGroup {
		err = q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM group_memberships gm
			 WHERE gm.group_id = ?
			   AND gm.added_version <= ?
			   AND (gm.removed_version IS NULL OR gm.removed_version > ?)
			   AND (? IS NULL OR gm.auth_sub > ?)
			   AND (? IS NULL OR gm.auth_sub <> ?)`,
			job.GroupID, job.MembershipVersion, job.MembershipVersion,
			nullString(job.CursorAuthSub), nullString(job.CursorAuthSub),
			nullString(ptrFromNullString(senderAuthSub)), nullString(ptrFromNullString(senderAuthSub)),
		).Scan(&count)
	} else {
		err = q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM audience_entries ae
			 WHERE ae.audience_id = ?
			   AND (? IS NULL OR ae.auth_sub > ?)`,
			job.AudienceID,
			nullString(job.CursorAuthSub), nullString(job.CursorAuthSub),
		).Scan(&count)
	}
	return count, err
}

// FinishFanoutIfExhausted completes a job once the snapshot is exhausted and
// the delivered/target/delivery counts reconcile, otherwise marks it failed
// with snapshot_mismatch.
func (s *Store) FinishFanoutIfExhausted(ctx context.Context, messageID, claimToken string, now int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	cas, err := tx.ExecContext(ctx,
		`UPDATE fanout_jobs SET leased_until = ?, updated_at = ?
		 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
		now+FanoutLeaseSeconds, now, messageID, claimToken,
	)
	if err != nil {
		return false, err
	}
	changed, err := cas.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed != 1 {
		return false, ErrClaimLost
	}
	job, err := getFanoutJobQ(ctx, tx, messageID)
	if err != nil {
		return false, err
	}
	if job == nil {
		return false, ErrNotFound
	}
	remaining, err := RemainingFanoutSnapshot(ctx, tx, job)
	if err != nil {
		return false, err
	}
	if remaining > 0 {
		if job.DeliveredCount >= job.TargetCount {
			if _, err := tx.ExecContext(ctx,
				`UPDATE fanout_jobs
				 SET state = 'failed', failed_at = ?, completed_at = NULL,
				     leased_until = NULL, claim_token = NULL,
				     last_error = 'target_mismatch', updated_at = ?
				 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
				now, now, messageID, claimToken,
			); err != nil {
				return false, err
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return true, nil
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}
	var deliveryCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM deliveries WHERE message_id = ?`, messageID,
	).Scan(&deliveryCount); err != nil {
		return false, err
	}
	if job.DeliveredCount == job.TargetCount && deliveryCount == job.TargetCount {
		if _, err := tx.ExecContext(ctx,
			`UPDATE fanout_jobs
			 SET state = 'complete', completed_at = ?, leased_until = NULL,
			     claim_token = NULL, last_error = NULL, updated_at = ?
			 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
			now, now, messageID, claimToken,
		); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE fanout_jobs
		 SET state = 'failed', failed_at = ?, completed_at = NULL,
		     leased_until = NULL, claim_token = NULL,
		     last_error = 'snapshot_mismatch', updated_at = ?
		 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
		now, now, messageID, claimToken,
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// RetryOrFailFanoutJob applies a transient failure with a claim-token CAS.
func (s *Store) RetryOrFailFanoutJob(ctx context.Context, messageID, claimToken, errorCode string, attempts, maxAttempts int, nextAttemptAt, now int64) (string, error) {
	state := FanoutStatePending
	var next any = nextAttemptAt
	var failedAt any = nil
	if attempts >= maxAttempts {
		state = FanoutStateFailed
		next = nil
		failedAt = now
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE fanout_jobs
		 SET state = ?, next_attempt_at = ?, leased_until = NULL,
		     claim_token = NULL, last_error = ?, failed_at = ?, updated_at = ?
		 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
		state, next, errorCode, failedAt, now, messageID, claimToken,
	)
	if err != nil {
		return "", err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if changed != 1 {
		return "", ErrClaimLost
	}
	return state, nil
}

// RetryFailedFanoutJob is the admin-only failed -> pending transition bounded
// by the failed retention window.
func (s *Store) RetryFailedFanoutJob(ctx context.Context, messageID string, retentionDays int, now int64) (*FanoutJob, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	job, err := getFanoutJobQ(ctx, tx, messageID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, ErrNotFound
	}
	if job.State != FanoutStateFailed || job.FailedAt == nil {
		return nil, ErrFanoutNotRetryable
	}
	retention := int64(retentionDays) * 86400
	if now > *job.FailedAt+retention {
		return nil, ErrFanoutNotRetryable
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE fanout_jobs
		 SET state = 'pending', attempts = 0, next_attempt_at = ?,
		     leased_until = NULL, claim_token = NULL, last_error = NULL,
		     failed_at = NULL, updated_at = ?
		 WHERE message_id = ? AND state = 'failed'`,
		now, now, messageID,
	); err != nil {
		return nil, err
	}
	updated, err := getFanoutJobQ(ctx, tx, messageID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// ReleaseFanoutJob returns an unfinished claimed job to pending for normal
// bounded continuation without consuming a retry attempt.
func (s *Store) ReleaseFanoutJob(ctx context.Context, messageID, claimToken string, nextAttemptAt, now int64) error {
	result, err := s.db.ExecContext(ctx,
		`UPDATE fanout_jobs
		 SET state = 'pending', next_attempt_at = ?,
		     attempts = CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
		     leased_until = NULL, claim_token = NULL, updated_at = ?
		 WHERE message_id = ? AND state = 'sending' AND claim_token = ?`,
		nextAttemptAt, now, messageID, claimToken,
	)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrClaimLost
	}
	return nil
}

// ListFanoutJobs returns admin discovery rows newest-first by (created_at,
// message_id).
func (s *Store) ListFanoutJobs(ctx context.Context, state string, limit int, cursor *FanoutJobCursor) ([]FanoutJob, *FanoutJobCursor, error) {
	clauses := []string{"1 = 1"}
	args := []any{}
	if state != "" {
		if state != FanoutStatePending && state != FanoutStateSending &&
			state != FanoutStateComplete && state != FanoutStateFailed {
			return nil, nil, ErrInvalidRequest
		}
		clauses = append(clauses, "fj.state = ?")
		args = append(args, state)
	}
	if cursor != nil {
		clauses = append(clauses, "(fj.created_at < ? OR (fj.created_at = ? AND fj.message_id < ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.MessageID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+fanoutJobColumns+` FROM `+fanoutJobFrom+`
		 WHERE `+joinClauses(clauses)+`
		 ORDER BY fj.created_at DESC, fj.message_id DESC LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []FanoutJob{}
	for rows.Next() {
		job, err := scanFanoutJob(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, *job)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *FanoutJobCursor
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = &FanoutJobCursor{CreatedAt: last.CreatedAt, MessageID: last.MessageID}
	}
	return items, next, nil
}

func joinClauses(clauses []string) string {
	out := ""
	for i, clause := range clauses {
		if i > 0 {
			out += " AND "
		}
		out += clause
	}
	return out
}

// insertEmailJobIgnoreConflict inserts a forward job without failing when a
// job already exists for the delivery (fan-out retries).
func insertEmailJobIgnoreConflict(ctx context.Context, tx *sql.Tx, job EmailJob) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO email_jobs
		 (id, purpose, auth_sub, delivery_id, to_address, verification_url,
		  state, skip_reason, attempts, next_attempt_at, leased_until, sent_at,
		  claim_token, last_error, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(delivery_id) WHERE delivery_id IS NOT NULL DO NOTHING`,
		job.ID, job.Purpose, job.AuthSub, nullString(job.DeliveryID), job.ToAddress,
		nullString(job.VerificationURL), job.State, nullString(job.SkipReason),
		job.Attempts, nullInt(job.NextAttemptAt), nullInt(job.LeasedUntil),
		nullInt(job.SentAt), nullString(job.ClaimToken), nullString(job.LastError),
		job.CreatedAt, job.UpdatedAt,
	)
	return err
}
