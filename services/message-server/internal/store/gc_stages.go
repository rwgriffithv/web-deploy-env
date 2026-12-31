package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

func gcStageTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) (GcResult, bool, error)) (GcResult, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return GcResult{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	result, full, err := fn(tx)
	if err != nil {
		return GcResult{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return GcResult{}, false, err
	}
	return result, full, nil
}

func execCountTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	result, err := tx.ExecContext(ctx, query, args...)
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

// gcStageExpiredFailedFanout purges up to one bounded batch of messages whose
// failed fan-out retention window has expired, including messages with zero
// remaining deliveries.
func (s *Store) gcStageExpiredFailedFanout(ctx context.Context, failedCutoff int64, tombstoneDays int, now int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		result := GcResult{}
		rows, err := tx.QueryContext(ctx,
			`SELECT message_id FROM fanout_jobs
			 WHERE state = 'failed' AND failed_at IS NOT NULL AND failed_at < $1
			 ORDER BY message_id ASC LIMIT $2`,
			unixTimestamp(failedCutoff), gcBatchSize,
		)
		if err != nil {
			return GcResult{}, false, err
		}
		messageIDs := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return GcResult{}, false, err
			}
			messageIDs = append(messageIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return GcResult{}, false, err
		}
		_ = rows.Close()
		full := len(messageIDs) == gcBatchSize
		for _, messageID := range messageIDs {
			deliveries, err := countTx(ctx, tx,
				`SELECT COUNT(*) FROM deliveries WHERE message_id = $1`, messageID)
			if err != nil {
				return GcResult{}, false, err
			}
			jobs, err := countTx(ctx, tx,
				`SELECT COUNT(*) FROM email_jobs
				 WHERE delivery_id IN (SELECT id FROM deliveries WHERE message_id = $1)`,
				messageID,
			)
			if err != nil {
				return GcResult{}, false, err
			}
			var sourceApp, principal, key, requestHash string
			err = tx.QueryRowContext(ctx,
				`SELECT source_app, sender_principal, idempotency_key, request_hash
				 FROM messages WHERE id = $1`, messageID,
			).Scan(&sourceApp, &principal, &key, &requestHash)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return GcResult{}, false, err
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM deliveries WHERE message_id = $1`, messageID,
			); err != nil {
				return GcResult{}, false, err
			}
			expiresAt := now + int64(tombstoneDays)*86400
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO idempotency_tombstones
				 (source_app, sender_principal, idempotency_key, request_hash,
				  message_id, purged_at, expires_at)
				 VALUES ($1, $2, $3, $4, $5, $6, $7)
				 ON CONFLICT(source_app, sender_principal, idempotency_key) DO UPDATE SET
				   request_hash = excluded.request_hash,
				   message_id = excluded.message_id,
				   purged_at = excluded.purged_at,
				   expires_at = excluded.expires_at`,
				sourceApp, principal, key, requestHash, messageID,
				unixTimestamp(now), unixTimestamp(expiresAt),
			); err != nil {
				return GcResult{}, false, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id = $1`, messageID); err != nil {
				return GcResult{}, false, err
			}
			result.DeliveriesPurged += int(deliveries)
			result.EmailJobsPurged += int(jobs)
			result.MessagesPurged++
			result.TombstonesCreated++
		}
		return result, full, nil
	})
}

func (s *Store) gcStageDeliveryPurge(ctx context.Context, policy GcPolicy, softCutoff int64, maxAgeEnabled bool, maxAgeCutoff, now int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		result := GcResult{}
		query := `SELECT d.id, d.message_id FROM deliveries d
			WHERE (d.deleted_at IS NOT NULL AND d.deleted_at <= $1`
		args := []any{unixTimestamp(softCutoff)}
		if maxAgeEnabled {
			query += ` OR d.created_at <= $2`
			args = append(args, unixTimestamp(maxAgeCutoff))
		}
		failedIdx := len(args) + 1
		query += fmt.Sprintf(`) AND NOT EXISTS (
			SELECT 1 FROM email_jobs j
			WHERE j.delivery_id = d.id AND j.state IN ('pending', 'sending')
		) AND NOT EXISTS (
			SELECT 1 FROM fanout_jobs fj
			WHERE fj.message_id = d.message_id AND (
				fj.state IN ('pending', 'sending') OR (
					fj.state = 'failed' AND fj.failed_at IS NOT NULL AND
					fj.failed_at >= $%d
				)
			)
		) ORDER BY d.id LIMIT $%d`, failedIdx, failedIdx+1)
		if policy.FanoutFailedRetentionDays > 0 {
			args = append(args, unixTimestamp(now-int64(policy.FanoutFailedRetentionDays)*86400))
		} else {
			args = append(args, unixTimestamp(now))
		}
		args = append(args, gcBatchSize)

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return GcResult{}, false, err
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
				return GcResult{}, false, err
			}
			candidates = append(candidates, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return GcResult{}, false, err
		}
		_ = rows.Close()
		full := len(candidates) == gcBatchSize

		seenMessages := map[string]bool{}
		for _, item := range candidates {
			jobCount, err := countTx(ctx, tx,
				`SELECT COUNT(*) FROM email_jobs WHERE delivery_id = $1`, item.id)
			if err != nil {
				return GcResult{}, false, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM deliveries WHERE id = $1`, item.id); err != nil {
				return GcResult{}, false, err
			}
			result.DeliveriesPurged++
			result.EmailJobsPurged += int(jobCount)

			remaining, err := countTx(ctx,
				tx, `SELECT COUNT(*) FROM deliveries WHERE message_id = $1`, item.messageID)
			if err != nil {
				return GcResult{}, false, err
			}
			if remaining > 0 || seenMessages[item.messageID] {
				continue
			}
			seenMessages[item.messageID] = true
			var activeJob int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM fanout_jobs
				 WHERE message_id = $1 AND state IN ('pending', 'sending')`,
				item.messageID,
			).Scan(&activeJob); err != nil {
				return GcResult{}, false, err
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
				 FROM messages WHERE id = $1`, item.messageID,
			).Scan(&sourceApp, &principal, &key, &requestHash)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return GcResult{}, false, err
			}
			expiresAt := now + int64(policy.TombstoneDays)*86400
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO idempotency_tombstones
				 (source_app, sender_principal, idempotency_key, request_hash,
				  message_id, purged_at, expires_at)
				 VALUES ($1, $2, $3, $4, $5, $6, $7)
				 ON CONFLICT(source_app, sender_principal, idempotency_key) DO UPDATE SET
				   request_hash = excluded.request_hash,
				   message_id = excluded.message_id,
				   purged_at = excluded.purged_at,
				   expires_at = excluded.expires_at`,
				sourceApp, principal, key, requestHash, item.messageID,
				unixTimestamp(now), unixTimestamp(expiresAt),
			); err != nil {
				return GcResult{}, false, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE id = $1`, item.messageID); err != nil {
				return GcResult{}, false, err
			}
			result.MessagesPurged++
			result.TombstonesCreated++
		}
		return result, full, nil
	})
}

func (s *Store) gcStageUnreferencedAudiences(ctx context.Context, audienceCutoff int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		purged, err := execCountTx(ctx, tx,
			`DELETE FROM audiences WHERE id IN (
				SELECT a.id FROM audiences a
				WHERE a.updated_at <= $1
				  AND NOT EXISTS (SELECT 1 FROM fanout_jobs fj WHERE fj.audience_id = a.id)
				ORDER BY a.updated_at, a.id LIMIT $2
			)`, unixTimestamp(audienceCutoff), gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{AudiencesPurged: int(purged)}, purged == gcBatchSize, nil
	})
}

func (s *Store) gcStageMembershipIntervals(ctx context.Context, cutoff int64, failedRetentionDays int, now int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		var args []any
		query := `DELETE FROM group_memberships
			WHERE (group_id, auth_sub, added_version) IN (
				SELECT gm.group_id, gm.auth_sub, gm.added_version FROM group_memberships gm
				WHERE gm.removed_version IS NOT NULL AND gm.removed_at IS NOT NULL
				  AND gm.removed_at <= $1
				  AND NOT EXISTS (
					SELECT 1 FROM fanout_jobs fj
					JOIN audiences a ON a.id = fj.audience_id
					WHERE a.group_id = gm.group_id
					  AND (
						fj.state IN ('pending', 'sending') OR (
							fj.state = 'failed' AND fj.failed_at IS NOT NULL AND
							fj.failed_at >= $2)
					  )
					  AND gm.added_version <= a.membership_version
					  AND a.membership_version < gm.removed_version
				  )
				ORDER BY gm.removed_at, gm.group_id, gm.auth_sub, gm.added_version LIMIT $3)`
		args = append(args, unixTimestamp(cutoff))
		if failedRetentionDays > 0 {
			args = append(args, unixTimestamp(now-int64(failedRetentionDays)*86400))
		} else {
			args = append(args, unixTimestamp(now))
		}
		args = append(args, gcBatchSize)
		affected, err := execCountTx(ctx, tx, query, args...)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{}, affected == gcBatchSize, nil
	})
}

func (s *Store) gcStageEmptyThreads(ctx context.Context) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		affected, err := execCountTx(ctx, tx,
			`DELETE FROM threads WHERE id IN (
				SELECT t.id FROM threads t
				WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.thread_id = t.id)
				ORDER BY t.id LIMIT $1
			)`, gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{}, affected == gcBatchSize, nil
	})
}

// gcStageSoftDeletedGroups hard-purges bounded batches of empty soft-deleted
// groups. It writes no app-wrap purge signal and never touches parent tables.
func (s *Store) gcStageSoftDeletedGroups(ctx context.Context, groupCutoff int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		affected, err := execCountTx(ctx, tx,
			`DELETE FROM groups WHERE id IN (
				SELECT g.id FROM groups g
				WHERE g.deleted_at IS NOT NULL AND g.deleted_at <= $1
				  AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.group_id = g.id)
				  AND NOT EXISTS (SELECT 1 FROM threads t WHERE t.group_id = g.id)
				  AND NOT EXISTS (
				    SELECT 1 FROM fanout_jobs fj
				    JOIN audiences a ON a.id = fj.audience_id
				    WHERE a.group_id = g.id
				  )
				  AND NOT EXISTS (SELECT 1 FROM audiences a WHERE a.group_id = g.id)
				ORDER BY g.id LIMIT $2
			)`, unixTimestamp(groupCutoff), gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{}, affected == gcBatchSize, nil
	})
}

func (s *Store) gcStageTerminalEmailJobs(ctx context.Context, cutoff int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		deleted, err := execCountTx(ctx, tx,
			`DELETE FROM email_jobs WHERE id IN (
				SELECT id FROM email_jobs
				WHERE state IN ('sent', 'failed', 'skipped') AND updated_at <= $1
				ORDER BY updated_at, id LIMIT $2
			)`, unixTimestamp(cutoff), gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{EmailJobsPurged: int(deleted)}, deleted == gcBatchSize, nil
	})
}

func (s *Store) gcStageExpiredTombstones(ctx context.Context, now int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		tombstones, err := execCountTx(ctx, tx,
			`DELETE FROM idempotency_tombstones WHERE (source_app, sender_principal, idempotency_key) IN (
				SELECT source_app, sender_principal, idempotency_key FROM idempotency_tombstones
				WHERE expires_at <= $1
				ORDER BY expires_at, source_app, sender_principal, idempotency_key LIMIT $2
			)`, unixTimestamp(now), gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{TombstonesPurged: int(tombstones)}, tombstones == gcBatchSize, nil
	})
}

func (s *Store) gcStageExpiredVerificationHashes(ctx context.Context, now int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		cleared, err := execCountTx(ctx, tx,
			`UPDATE email_addresses
			 SET verification_hash = NULL, verification_expires_at = NULL, updated_at = $1
			 WHERE auth_sub IN (
				SELECT auth_sub FROM email_addresses
				WHERE verification_hash IS NOT NULL AND verification_expires_at IS NOT NULL
				  AND verification_expires_at <= $2 AND verified_at IS NULL
				ORDER BY auth_sub LIMIT $3
			)`, unixTimestamp(now), unixTimestamp(now), gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{VerificationHashesCleared: int(cleared)}, cleared == gcBatchSize, nil
	})
}

func (s *Store) gcStageModerationWarnings(ctx context.Context, cutoff int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		deleted, err := execCountTx(ctx, tx,
			`DELETE FROM moderation_warnings WHERE id IN (
				SELECT id FROM moderation_warnings
				WHERE (acknowledged_at IS NOT NULL OR revoked_at IS NOT NULL)
				  AND created_at <= $1
				ORDER BY created_at, id LIMIT $2
			)`, unixTimestamp(cutoff), gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{ModerationWarningsPurged: int(deleted)}, deleted == gcBatchSize, nil
	})
}

func (s *Store) gcStageModerationEvents(ctx context.Context, cutoff int64) (GcResult, bool, error) {
	return gcStageTx(ctx, s.db, func(tx *sql.Tx) (GcResult, bool, error) {
		deleted, err := execCountTx(ctx, tx,
			`DELETE FROM moderation_events WHERE seq IN (
				SELECT seq FROM moderation_events
				WHERE created_at <= $1
				ORDER BY created_at, seq LIMIT $2
			)`, unixTimestamp(cutoff), gcBatchSize)
		if err != nil {
			return GcResult{}, false, err
		}
		return GcResult{ModerationEventsPurged: int(deleted)}, deleted == gcBatchSize, nil
	})
}
