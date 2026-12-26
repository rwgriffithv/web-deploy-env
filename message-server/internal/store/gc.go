package store

import (
	"context"
	"database/sql"
	"errors"
)

const gcBatchSize = 100

// GcPolicy is the retention window subset passed from the settings store.
type GcPolicy struct {
	SoftDeleteRetentionDays        int
	DeliveryMaxAgeDays             int
	TombstoneDays                  int
	EmailJobRetentionDays          int
	GroupMembershipRetentionDays   int
	AudienceRetentionDays          int
	FanoutFailedRetentionDays      int
	ModerationHistoryRetentionDays int
}

// GcResult reports what one retention pass removed or cleared.
type GcResult struct {
	DeliveriesPurged          int `json:"deliveriesPurged"`
	MessagesPurged            int `json:"messagesPurged"`
	EmailJobsPurged           int `json:"emailJobsPurged"`
	AudiencesPurged           int `json:"audiencesPurged"`
	TombstonesCreated         int `json:"tombstonesCreated"`
	TombstonesPurged          int `json:"tombstonesPurged"`
	VerificationHashesCleared int `json:"verificationHashesCleared"`
	ModerationWarningsPurged  int `json:"moderationWarningsPurged"`
	ModerationEventsPurged    int `json:"moderationEventsPurged"`
}

// RunGC applies the retention rules in short, idempotent transactions.
// Deliveries of messages with pending/sending fan-out jobs (or failed jobs
// still inside their retry retention) are skipped. Messages whose last
// delivery is purged leave an idempotency tombstone carrying the request hash;
// expired failed fan-out messages are purged and tombstoned even with zero
// deliveries.
func (s *Store) RunGC(ctx context.Context, policy GcPolicy, now int64) (GcResult, error) {
	result := GcResult{}
	softCutoff := now - int64(policy.SoftDeleteRetentionDays)*86400
	maxAgeEnabled := policy.DeliveryMaxAgeDays > 0
	maxAgeCutoff := now - int64(policy.DeliveryMaxAgeDays)*86400

	if policy.FanoutFailedRetentionDays > 0 {
		failedCutoff := now - int64(policy.FanoutFailedRetentionDays)*86400
		for {
			batch, err := s.gcExpiredFailedFanout(ctx, failedCutoff, policy.TombstoneDays, now)
			if err != nil {
				return result, err
			}
			result.DeliveriesPurged += batch.deliveries
			result.MessagesPurged += batch.messages
			result.EmailJobsPurged += batch.jobs
			result.TombstonesCreated += batch.tombstones
			if batch.messages == 0 {
				break
			}
		}
	}

	for {
		batch, err := s.gcDeliveryBatch(ctx, policy, softCutoff, maxAgeEnabled, maxAgeCutoff, now)
		if err != nil {
			return result, err
		}
		if batch.deliveries == 0 && batch.messages == 0 {
			break
		}
		result.DeliveriesPurged += batch.deliveries
		result.MessagesPurged += batch.messages
		result.EmailJobsPurged += batch.jobs
		result.TombstonesCreated += batch.tombstones
	}

	// Unreferenced audiences are purged in bounded batches before membership
	// interval and group retention checks, so a stale audience never blocks
	// later GC stages with an FK error.
	if policy.AudienceRetentionDays > 0 {
		audienceCutoff := now - int64(policy.AudienceRetentionDays)*86400
		for {
			purged, err := execCount(ctx, s.db,
				`DELETE FROM audiences WHERE id IN (
					SELECT a.id FROM audiences a
					WHERE a.updated_at <= ?
					  AND NOT EXISTS (SELECT 1 FROM fanout_jobs fj WHERE fj.audience_id = a.id)
					ORDER BY a.updated_at LIMIT ?
				)`, audienceCutoff, gcBatchSize)
			if err != nil {
				return result, err
			}
			result.AudiencesPurged += int(purged)
			if purged == 0 {
				break
			}
		}
	}

	if policy.GroupMembershipRetentionDays > 0 {
		if err := s.gcMembershipIntervals(ctx, policy.GroupMembershipRetentionDays,
			policy.FanoutFailedRetentionDays, now); err != nil {
			return result, err
		}
	}

	// Empty threads are removed after message purges; thread_members cascade.
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM threads
		 WHERE NOT EXISTS (SELECT 1 FROM messages WHERE messages.thread_id = threads.id)`,
	); err != nil {
		return result, err
	}

	// Soft-deleted groups are hard-purged only when empty and past retention.
	if policy.GroupMembershipRetentionDays > 0 {
		groupCutoff := now - int64(policy.GroupMembershipRetentionDays)*86400
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM groups
			 WHERE deleted_at IS NOT NULL AND deleted_at <= ?
			   AND NOT EXISTS (SELECT 1 FROM messages WHERE messages.group_id = groups.id)
			   AND NOT EXISTS (SELECT 1 FROM threads WHERE threads.group_id = groups.id)
			   AND NOT EXISTS (
			     SELECT 1 FROM fanout_jobs fj
			     JOIN audiences a ON a.id = fj.audience_id
			     WHERE a.group_id = groups.id
			   )
			   AND NOT EXISTS (SELECT 1 FROM audiences WHERE audiences.group_id = groups.id)`,
			groupCutoff,
		); err != nil {
			return result, err
		}
	}

	if policy.EmailJobRetentionDays > 0 {
		cutoff := now - int64(policy.EmailJobRetentionDays)*86400
		deleted, err := execCount(ctx, s.db,
			`DELETE FROM email_jobs
			 WHERE state IN ('sent', 'failed', 'skipped') AND updated_at <= ?`,
			cutoff,
		)
		if err != nil {
			return result, err
		}
		result.EmailJobsPurged += int(deleted)
	}

	tombstones, err := execCount(ctx, s.db,
		`DELETE FROM idempotency_tombstones WHERE expires_at <= ?`, now)
	if err != nil {
		return result, err
	}
	result.TombstonesPurged = int(tombstones)

	cleared, err := execCount(ctx, s.db,
		`UPDATE email_addresses
		 SET verification_hash = NULL, verification_expires_at = NULL, updated_at = ?
		 WHERE verification_hash IS NOT NULL AND verification_expires_at IS NOT NULL
		   AND verification_expires_at <= ? AND verified_at IS NULL`,
		now, now,
	)
	if err != nil {
		return result, err
	}
	result.VerificationHashesCleared = int(cleared)
	if policy.ModerationHistoryRetentionDays > 0 {
		cutoff := now - int64(policy.ModerationHistoryRetentionDays)*86400
		for {
			deleted, err := execCount(ctx, s.db,
				`DELETE FROM moderation_warnings WHERE id IN (
					SELECT id FROM moderation_warnings
					WHERE (acknowledged_at IS NOT NULL OR revoked_at IS NOT NULL)
					  AND created_at <= ?
					ORDER BY created_at, id LIMIT ?
				)`, cutoff, gcBatchSize)
			if err != nil {
				return result, err
			}
			result.ModerationWarningsPurged += int(deleted)
			if deleted == 0 {
				break
			}
		}
		for {
			deleted, err := execCount(ctx, s.db,
				`DELETE FROM moderation_events WHERE seq IN (
					SELECT seq FROM moderation_events
					WHERE created_at <= ?
					ORDER BY created_at, seq LIMIT ?
				)`, cutoff, gcBatchSize)
			if err != nil {
				return result, err
			}
			result.ModerationEventsPurged += int(deleted)
			if deleted == 0 {
				break
			}
		}
	}
	return result, nil
}

type gcBatchCounts struct {
	deliveries int
	messages   int
	jobs       int
	tombstones int
}

// gcExpiredFailedFanout purges messages whose failed fan-out retention window
// has expired, including messages with zero remaining deliveries.
func (s *Store) gcExpiredFailedFanout(ctx context.Context, failedCutoff int64, tombstoneDays int, now int64) (gcBatchCounts, error) {
	counts := gcBatchCounts{}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return counts, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT message_id FROM fanout_jobs
		 WHERE state = 'failed' AND failed_at IS NOT NULL AND failed_at < ?
		 ORDER BY message_id ASC LIMIT ?`,
		failedCutoff, gcBatchSize,
	)
	if err != nil {
		return counts, err
	}
	messageIDs := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return counts, err
		}
		messageIDs = append(messageIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return counts, err
	}
	_ = rows.Close()
	if len(messageIDs) == 0 {
		return counts, nil
	}
	for _, messageID := range messageIDs {
		deliveries, err := countTx(ctx, tx,
			`SELECT COUNT(*) FROM deliveries WHERE message_id = ?`, messageID)
		if err != nil {
			return counts, err
		}
		jobs, err := countTx(ctx, tx,
			`SELECT COUNT(*) FROM email_jobs
			 WHERE delivery_id IN (SELECT id FROM deliveries WHERE message_id = ?)`,
			messageID,
		)
		if err != nil {
			return counts, err
		}
		var sourceApp, principal, key, requestHash string
		err = tx.QueryRowContext(ctx,
			`SELECT source_app, sender_principal, idempotency_key, request_hash
			 FROM messages WHERE id = ?`, messageID,
		).Scan(&sourceApp, &principal, &key, &requestHash)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return counts, err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM deliveries WHERE message_id = ?`, messageID,
		); err != nil {
			return counts, err
		}
		expiresAt := now + int64(tombstoneDays)*86400
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO idempotency_tombstones
			 (source_app, sender_principal, idempotency_key, request_hash,
			  message_id, purged_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(source_app, sender_principal, idempotency_key) DO UPDATE SET
			   request_hash = excluded.request_hash,
			   message_id = excluded.message_id,
			   purged_at = excluded.purged_at,
			   expires_at = excluded.expires_at`,
			sourceApp, principal, key, requestHash, messageID, now, expiresAt,
		); err != nil {
			return counts, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, messageID); err != nil {
			return counts, err
		}
		counts.deliveries += int(deliveries)
		counts.jobs += int(jobs)
		counts.messages++
		counts.tombstones++
	}
	if err := tx.Commit(); err != nil {
		return gcBatchCounts{}, err
	}
	return counts, nil
}

func (s *Store) gcDeliveryBatch(ctx context.Context, policy GcPolicy, softCutoff int64, maxAgeEnabled bool, maxAgeCutoff, now int64) (gcBatchCounts, error) {
	counts := gcBatchCounts{}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return counts, err
	}
	defer func() { _ = tx.Rollback() }()

	query := `SELECT d.id, d.message_id FROM deliveries d
		WHERE (d.deleted_at IS NOT NULL AND d.deleted_at <= ?`
	args := []any{softCutoff}
	if maxAgeEnabled {
		query += ` OR d.created_at <= ?`
		args = append(args, maxAgeCutoff)
	}
	query += `) AND NOT EXISTS (
		SELECT 1 FROM email_jobs j
		WHERE j.delivery_id = d.id AND j.state IN ('pending', 'sending')
	) AND NOT EXISTS (
		SELECT 1 FROM fanout_jobs fj
		WHERE fj.message_id = d.message_id AND (
			fj.state IN ('pending', 'sending') OR (
				fj.state = 'failed' AND fj.failed_at IS NOT NULL AND
				fj.failed_at >= ?
			)
		)
	) ORDER BY d.id LIMIT ?`
	if policy.FanoutFailedRetentionDays > 0 {
		args = append(args, now-int64(policy.FanoutFailedRetentionDays)*86400)
	} else {
		args = append(args, now)
	}
	args = append(args, gcBatchSize)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return counts, err
	}
	type candidate struct {
		id        string
		messageID string
	}
	candidates := []candidate{}
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.messageID); err != nil {
			_ = rows.Close()
			return counts, err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return counts, err
	}
	_ = rows.Close()
	if len(candidates) == 0 {
		return counts, nil
	}

	seenMessages := map[string]bool{}
	for _, item := range candidates {
		jobCount, err := countTx(ctx, tx,
			`SELECT COUNT(*) FROM email_jobs WHERE delivery_id = ?`, item.id)
		if err != nil {
			return counts, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM deliveries WHERE id = ?`, item.id); err != nil {
			return counts, err
		}
		counts.deliveries++
		counts.jobs += int(jobCount)

		remaining, err := countTx(ctx,
			tx, `SELECT COUNT(*) FROM deliveries WHERE message_id = ?`, item.messageID)
		if err != nil {
			return counts, err
		}
		if remaining > 0 || seenMessages[item.messageID] {
			continue
		}
		seenMessages[item.messageID] = true
		// A message with pending/sending fan-out is exempt; do not create a
		// tombstone or delete it.
		var activeJob int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM fanout_jobs
			 WHERE message_id = ? AND state IN ('pending', 'sending')`,
			item.messageID,
		).Scan(&activeJob); err != nil {
			return counts, err
		}
		if activeJob > 0 {
			continue
		}
		var (
			sourceApp   string
			principal   string
			key         string
			requestHash string
		)
		err = tx.QueryRowContext(ctx,
			`SELECT source_app, sender_principal, idempotency_key, request_hash
			 FROM messages WHERE id = ?`, item.messageID,
		).Scan(&sourceApp, &principal, &key, &requestHash)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return counts, err
		}
		expiresAt := now + int64(policy.TombstoneDays)*86400
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO idempotency_tombstones
			 (source_app, sender_principal, idempotency_key, request_hash,
			  message_id, purged_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(source_app, sender_principal, idempotency_key) DO UPDATE SET
			   request_hash = excluded.request_hash,
			   message_id = excluded.message_id,
			   purged_at = excluded.purged_at,
			   expires_at = excluded.expires_at`,
			sourceApp, principal, key, requestHash, item.messageID, now, expiresAt,
		); err != nil {
			return counts, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, item.messageID); err != nil {
			return counts, err
		}
		counts.messages++
		counts.tombstones++
	}

	if err := tx.Commit(); err != nil {
		return gcBatchCounts{}, err
	}
	return counts, nil
}

func (s *Store) gcMembershipIntervals(ctx context.Context, retentionDays, failedRetentionDays int, now int64) error {
	cutoff := now - int64(retentionDays)*86400
	for {
		var args []any
		query := `DELETE FROM group_memberships
			WHERE rowid IN (
				SELECT gm.rowid FROM group_memberships gm
				WHERE gm.removed_version IS NOT NULL AND gm.removed_at IS NOT NULL
				  AND gm.removed_at <= ?
				  AND NOT EXISTS (
					SELECT 1 FROM fanout_jobs fj
					JOIN audiences a ON a.id = fj.audience_id
					WHERE a.group_id = gm.group_id
					  AND (
						fj.state IN ('pending', 'sending') OR (
							fj.state = 'failed' AND fj.failed_at IS NOT NULL AND
							fj.failed_at >= ?)
					  )
					  AND gm.added_version <= a.membership_version
					  AND a.membership_version < gm.removed_version
				  )
				ORDER BY gm.rowid LIMIT ?)`
		args = append(args, cutoff)
		if failedRetentionDays > 0 {
			args = append(args, now-int64(failedRetentionDays)*86400)
		} else {
			args = append(args, now)
		}
		args = append(args, gcBatchSize*10)
		res, err := s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return nil
		}
	}
}

func execCount(ctx context.Context, db *sql.DB, query string, args ...any) (int64, error) {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func countTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	var count int64
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}
