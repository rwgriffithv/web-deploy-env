package store

import (
	"context"
	"database/sql"
	"errors"
)

const gcBatchSize = 100

// GcPolicy is the retention window subset passed from the settings store.
type GcPolicy struct {
	SoftDeleteRetentionDays int
	DeliveryMaxAgeDays      int
	TombstoneDays           int
	EmailJobRetentionDays   int
}

// GcResult reports what one retention pass removed or cleared.
type GcResult struct {
	DeliveriesPurged          int `json:"deliveriesPurged"`
	MessagesPurged            int `json:"messagesPurged"`
	EmailJobsPurged           int `json:"emailJobsPurged"`
	TombstonesCreated         int `json:"tombstonesCreated"`
	TombstonesPurged          int `json:"tombstonesPurged"`
	VerificationHashesCleared int `json:"verificationHashesCleared"`
}

// RunGC applies the R9-B retention rules in short, idempotent transactions.
// Deliveries with pending or sending forward jobs are skipped until a later
// run. A message whose last delivery is purged leaves an idempotency tombstone
// carrying the request hash.
func (s *Store) RunGC(ctx context.Context, policy GcPolicy, now int64) (GcResult, error) {
	result := GcResult{}
	softCutoff := now - int64(policy.SoftDeleteRetentionDays)*86400
	maxAgeEnabled := policy.DeliveryMaxAgeDays > 0
	maxAgeCutoff := now - int64(policy.DeliveryMaxAgeDays)*86400

	for {
		batch, err := s.gcDeliveryBatch(ctx, policy, softCutoff, maxAgeEnabled, maxAgeCutoff, now)
		if err != nil {
			return result, err
		}
		if batch.deliveries == 0 {
			break
		}
		result.DeliveriesPurged += batch.deliveries
		result.MessagesPurged += batch.messages
		result.EmailJobsPurged += batch.jobs
		result.TombstonesCreated += batch.tombstones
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
	return result, nil
}

type gcBatchCounts struct {
	deliveries int
	messages   int
	jobs       int
	tombstones int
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
	) ORDER BY d.id LIMIT ?`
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
