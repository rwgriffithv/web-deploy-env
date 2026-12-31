package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrStorageQuotaExceeded is returned when admitting or publishing a file
	// would exceed the configured total storage quota.
	ErrStorageQuotaExceeded = errors.New("storage quota exceeded")
	// ErrDerivativeClaimLost indicates a publish attempt no longer owns the
	// row (purged, re-claimed, or claim token changed).
	ErrDerivativeClaimLost = errors.New("derivative claim lost")
)

// QueueFullError reports that admitting new derivative rows would exceed a
// worker class queue cap.
type QueueFullError struct {
	Role string
}

func (e *QueueFullError) Error() string {
	return e.Role + " transcode queue full"
}

const derivativeColumns = `id, blob_id, variant, format, role, status, mime,
	video_codec, audio_codec, width, height, duration_ms, size, attempts,
	last_error, claimed_at, claim_token, created_at, updated_at`

func scanDerivative(row rowScanner) (*DerivativeRow, error) {
	var (
		item       DerivativeRow
		videoCodec sql.NullString
		audioCodec sql.NullString
		width      sql.NullInt64
		height     sql.NullInt64
		durationMs sql.NullInt64
		size       sql.NullInt64
		lastError  sql.NullString
		claimedAt  sql.NullString
		claimToken sql.NullString
	)
	if err := row.Scan(
		&item.ID, &item.BlobID, &item.Variant, &item.Format, &item.Role, &item.Status,
		&item.Mime, &videoCodec, &audioCodec, &width, &height, &durationMs, &size,
		&item.Attempts, &lastError, &claimedAt, &claimToken, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	item.VideoCodec = stringPtrFromNull(videoCodec)
	item.AudioCodec = stringPtrFromNull(audioCodec)
	item.Width = intPtrFromNull(width)
	item.Height = intPtrFromNull(height)
	item.DurationMs = int64PtrFromNull(durationMs)
	item.Size = int64PtrFromNull(size)
	item.LastError = stringPtrFromNull(lastError)
	item.ClaimedAt = stringPtrFromNull(claimedAt)
	item.ClaimToken = stringPtrFromNull(claimToken)
	return &item, nil
}

func getDerivativeTx(ctx context.Context, tx *sql.Tx, blobID, variant, format string) (*DerivativeRow, error) {
	return scanDerivative(tx.QueryRowContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives
		 WHERE blob_id = ? AND variant = ? AND format = ?`,
		blobID, variant, format,
	))
}

func getDerivativeByIDTx(ctx context.Context, tx *sql.Tx, id int64) (*DerivativeRow, error) {
	return scanDerivative(tx.QueryRowContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives WHERE id = ?`, id,
	))
}

// GetDerivative returns one derivative row by its unique blob/variant/format
// key, or nil when absent.
func (s *Store) GetDerivative(ctx context.Context, blobID, variant, format string) (*DerivativeRow, error) {
	return scanDerivative(s.db.QueryRowContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives
		 WHERE blob_id = ? AND variant = ? AND format = ?`,
		blobID, variant, format,
	))
}

func scanDerivativeRows(rows *sql.Rows) ([]DerivativeRow, error) {
	items := []DerivativeRow{}
	for rows.Next() {
		item, err := scanDerivative(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

func listDerivativesTx(ctx context.Context, tx *sql.Tx, blobID string) ([]DerivativeRow, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives WHERE blob_id = ? ORDER BY id`,
		blobID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanDerivativeRows(rows)
}

// ListDerivatives returns every derivative row for a blob ordered by id.
func (s *Store) ListDerivatives(ctx context.Context, blobID string) ([]DerivativeRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives WHERE blob_id = ? ORDER BY id`,
		blobID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanDerivativeRows(rows)
}

// ListDerivativesByBlobs batches derivative row reads for the batch manifest
// endpoint.
func (s *Store) ListDerivativesByBlobs(ctx context.Context, blobIDs []string) (map[string][]DerivativeRow, error) {
	out := map[string][]DerivativeRow{}
	if len(blobIDs) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(blobIDs)), ",")
	args := make([]any, len(blobIDs))
	for index, id := range blobIDs {
		args[index] = id
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives
		 WHERE blob_id IN (`+placeholders+`) ORDER BY blob_id, id`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		item, err := scanDerivative(rows)
		if err != nil {
			return nil, err
		}
		out[item.BlobID] = append(out[item.BlobID], *item)
	}
	return out, rows.Err()
}

// ListReadyDerivatives returns every ready row so maintenance can detect
// missing files and repair readiness.
func (s *Store) ListReadyDerivatives(ctx context.Context) ([]DerivativeRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives WHERE status = 'ready' ORDER BY blob_id, id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanDerivativeRows(rows)
}

func upsertReadyImageDerivativeTx(
	ctx context.Context,
	tx *sql.Tx,
	blobID, variant, format, mime string,
	width, height int,
	size int64,
) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO derivatives
		   (blob_id, variant, format, role, status, mime, width, height, size)
		 VALUES (?, ?, ?, 'image', 'ready', ?, ?, ?, ?)
		 ON CONFLICT(blob_id, variant, format) DO UPDATE SET
		   role = 'image',
		   status = 'ready',
		   mime = excluded.mime,
		   video_codec = NULL,
		   audio_codec = NULL,
		   width = excluded.width,
		   height = excluded.height,
		   duration_ms = NULL,
		   size = excluded.size,
		   attempts = 0,
		   last_error = NULL,
		   claimed_at = NULL,
		   claim_token = NULL,
		   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		blobID, variant, format, mime, width, height, size,
	)
	return err
}

// UpsertReadyImageDerivative records a lazily generated image variant. It is
// called under the blob hash lock, after the output file is durable.
func (s *Store) UpsertReadyImageDerivative(
	ctx context.Context,
	blobID, variant, format, mime string,
	width, height int,
	size int64,
) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO derivatives
		   (blob_id, variant, format, role, status, mime, width, height, size)
		 VALUES (?, ?, ?, 'image', 'ready', ?, ?, ?, ?)
		 ON CONFLICT(blob_id, variant, format) DO UPDATE SET
		   role = 'image',
		   status = 'ready',
		   mime = excluded.mime,
		   video_codec = NULL,
		   audio_codec = NULL,
		   width = excluded.width,
		   height = excluded.height,
		   duration_ms = NULL,
		   size = excluded.size,
		   attempts = 0,
		   last_error = NULL,
		   claimed_at = NULL,
		   claim_token = NULL,
		   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		blobID, variant, format, mime, width, height, size,
	)
	return err
}

// PublishImageDerivativeRequest is one lazy image derivative publish with
// quota enforcement. Publish runs inside the short BEGIN IMMEDIATE transaction
// after quota passes; the caller holds the blob hash lock and removes the
// destination if this fails after Publish ran.
type PublishImageDerivativeRequest struct {
	BlobID        string
	Variant       string
	Format        string
	Mime          string
	Width         int
	Height        int
	Size          int64
	MaxTotalBytes int64
	Publish       func() error
}

// PublishImageDerivative enforces quota and records a ready image derivative
// atomically. An over-quota output is never published and is recorded failed.
func (s *Store) PublishImageDerivative(ctx context.Context, request PublishImageDerivativeRequest) error {
	quotaExceeded := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		blob, err := getBlobTx(ctx, tx, request.BlobID)
		if err != nil {
			return err
		}
		if blob == nil {
			return ErrDerivativeClaimLost
		}
		existing, err := getDerivativeTx(ctx, tx, request.BlobID, request.Variant, request.Format)
		if err != nil {
			return err
		}
		if request.MaxTotalBytes > 0 {
			usage, err := usageBytesTx(ctx, tx)
			if err != nil {
				return err
			}
			if existing != nil && existing.Status == "ready" && existing.Size != nil {
				usage -= *existing.Size
				if usage < 0 {
					usage = 0
				}
			}
			if usage+request.Size > request.MaxTotalBytes {
				if existing == nil {
					if _, err := tx.ExecContext(ctx,
						`INSERT INTO derivatives
						   (blob_id, variant, format, role, status, mime, width, height, attempts, last_error)
						 VALUES (?, ?, ?, 'image', 'failed', ?, ?, ?, 0, 'quota_exceeded')`,
						request.BlobID, request.Variant, request.Format, request.Mime,
						request.Width, request.Height,
					); err != nil {
						return err
					}
				} else if _, err := tx.ExecContext(ctx,
					`UPDATE derivatives
					 SET role = 'image',
					     status = 'failed',
					     mime = ?,
					     width = ?,
					     height = ?,
					     size = NULL,
					     last_error = 'quota_exceeded',
					     claimed_at = NULL,
					     claim_token = NULL,
					     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
					 WHERE id = ?`,
					request.Mime, request.Width, request.Height, existing.ID,
				); err != nil {
					return err
				}
				quotaExceeded = true
				return nil
			}
		}
		if request.Publish != nil {
			if err := request.Publish(); err != nil {
				return err
			}
		}
		return upsertReadyImageDerivativeTx(
			ctx, tx, request.BlobID, request.Variant, request.Format,
			request.Mime, request.Width, request.Height, request.Size,
		)
	})
	if err != nil {
		return err
	}
	if quotaExceeded {
		return ErrStorageQuotaExceeded
	}
	return nil
}

// IngestRequest is one atomic ingest admission. The store checks queue
// admission, quota, and existing derivative row state inside a single
// BEGIN IMMEDIATE transaction; Publish runs only after those checks pass and
// before the metadata insert/update, all while the caller holds the blob hash
// lock. If the transaction later fails, the caller removes any files published
// by its callback.
type IngestRequest struct {
	Blob             NewBlob
	Asset            NewAsset
	Transcodes       []NewDerivative
	Posters          []NewDerivative
	PublishPosters   map[string]bool
	Publish          func() error
	QueueLimits      map[string]int
	MaxTotalBytes    int64
	SessionID        string
	UploadExpiration time.Duration
	Now              time.Time
}

// DerivativeKey is the stable map key for one blob's (variant, format) row.
func DerivativeKey(variant, format string) string {
	return variant + "\x00" + format
}

func posterKey(variant, format string) string {
	return DerivativeKey(variant, format)
}

// AdmitIngest atomically admits an asset and its planned derivatives.
func (s *Store) AdmitIngest(ctx context.Context, request IngestRequest) (*MediaRow, error) {
	now := request.Now
	if now.IsZero() {
		now = time.Now()
	}
	var row *MediaRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if request.SessionID != "" {
			result, err := tx.ExecContext(ctx,
				`UPDATE upload_sessions
				 SET state = 'completed', updated_at = ?
				 WHERE upload_id = ? AND state = 'active'`,
				formatUploadTimestamp(now), request.SessionID,
			)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed == 0 {
				return ErrUploadSessionNotActive
			}
		}

		existingBlob, err := getBlobTx(ctx, tx, request.Blob.ID)
		if err != nil {
			return err
		}
		existingRows, err := listDerivativesTx(ctx, tx, request.Blob.ID)
		if err != nil {
			return err
		}
		existingByKey := map[string]DerivativeRow{}
		for _, item := range existingRows {
			existingByKey[posterKey(item.Variant, item.Format)] = item
		}

		newPending := map[string]int{}
		for _, plan := range request.Transcodes {
			existing, ok := existingByKey[posterKey(plan.Variant, plan.Format)]
			switch {
			case !ok:
				newPending[plan.Role]++
			case existing.Status == "failed":
				newPending[plan.Role]++
			}
		}
		for role, pending := range newPending {
			if pending == 0 {
				continue
			}
			limit := request.QueueLimits[role]
			if limit <= 0 {
				continue
			}
			var current int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM derivatives
				 WHERE role = ? AND status IN ('pending','running')`,
				role,
			).Scan(&current); err != nil {
				return err
			}
			if current+pending > limit {
				return &QueueFullError{Role: role}
			}
		}

		var additions int64
		if existingBlob == nil {
			additions += request.Blob.Size
		}
		for _, plan := range request.Posters {
			size := int64(0)
			if plan.Size != nil {
				size = *plan.Size
			}
			existing, ok := existingByKey[posterKey(plan.Variant, plan.Format)]
			if !ok {
				additions += size
				continue
			}
			if existing.Status != "ready" {
				additions += size
				continue
			}
			if request.PublishPosters[posterKey(plan.Variant, plan.Format)] {
				oldSize := int64(0)
				if existing.Size != nil {
					oldSize = *existing.Size
				}
				if size > oldSize {
					additions += size - oldSize
				}
			}
		}
		if request.MaxTotalBytes > 0 {
			usage, err := usageBytesTx(ctx, tx)
			if err != nil {
				return err
			}
			var reserved int64
			if request.UploadExpiration > 0 {
				reserved, err = reservedUploadBytesTx(ctx, tx,
					formatUploadTimestamp(now.Add(-request.UploadExpiration)))
			} else {
				err = tx.QueryRowContext(ctx,
					"SELECT COALESCE(SUM(declared_bytes), 0) FROM upload_sessions WHERE state = 'active'",
				).Scan(&reserved)
			}
			if err != nil {
				return err
			}
			if usage+reserved+additions > request.MaxTotalBytes {
				return ErrStorageQuotaExceeded
			}
		}

		if request.Publish != nil {
			if err := request.Publish(); err != nil {
				return err
			}
		}

		if existingBlob == nil {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO blobs (id, mime, ext, size, width, height, duration_ms, kind)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				request.Blob.ID, request.Blob.Mime, request.Blob.Ext, request.Blob.Size,
				request.Blob.Width, request.Blob.Height, request.Blob.DurationMs, request.Blob.Kind,
			); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO assets (id, blob_id, original_name, search_name, visibility)
			 VALUES (?, ?, ?, ?, ?)`,
			request.Asset.ID, request.Asset.BlobID, request.Asset.OriginalName,
			assetSearchName(request.Asset.OriginalName), request.Asset.Visibility,
		); err != nil {
			return err
		}

		for _, plan := range request.Transcodes {
			existing, ok := existingByKey[posterKey(plan.Variant, plan.Format)]
			if !ok {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO derivatives
					   (blob_id, variant, format, role, status, mime, video_codec, audio_codec, attempts)
					 VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, 0)`,
					request.Blob.ID, plan.Variant, plan.Format, plan.Role, plan.Mime,
					plan.VideoCodec, plan.AudioCodec,
				); err != nil {
					return err
				}
				continue
			}
			if existing.Status == "failed" {
				if _, err := tx.ExecContext(ctx,
					`UPDATE derivatives
					 SET status = 'pending',
					     mime = ?,
					     video_codec = ?,
					     audio_codec = ?,
					     width = NULL,
					     height = NULL,
					     duration_ms = NULL,
					     size = NULL,
					     attempts = 0,
					     last_error = NULL,
					     claimed_at = NULL,
					     claim_token = NULL,
					     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
					 WHERE id = ?`,
					plan.Mime, plan.VideoCodec, plan.AudioCodec, existing.ID,
				); err != nil {
					return err
				}
			}
		}

		for _, plan := range request.Posters {
			key := posterKey(plan.Variant, plan.Format)
			existing, ok := existingByKey[key]
			if ok && existing.Status == "ready" && !request.PublishPosters[key] {
				continue
			}
			if !ok {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO derivatives
					   (blob_id, variant, format, role, status, mime, width, height, duration_ms, size, attempts)
					 VALUES (?, ?, ?, 'poster', 'ready', ?, ?, ?, ?, ?, 0)`,
					request.Blob.ID, plan.Variant, plan.Format, plan.Mime,
					plan.Width, plan.Height, plan.DurationMs, plan.Size,
				); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE derivatives
				 SET role = 'poster',
				     status = 'ready',
				     mime = ?,
				     video_codec = NULL,
				     audio_codec = NULL,
				     width = ?,
				     height = ?,
				     duration_ms = ?,
				     size = ?,
				     attempts = 0,
				     last_error = NULL,
				     claimed_at = NULL,
				     claim_token = NULL,
				     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
				 WHERE id = ?`,
				plan.Mime, plan.Width, plan.Height, plan.DurationMs, plan.Size, existing.ID,
			); err != nil {
				return err
			}
		}

		row, err = getMediaTx(ctx, tx, request.Asset.ID)
		return err
	})
	return row, err
}

// ClaimDerivative claims the next pending row for a worker class, incrementing
// attempts and setting a fresh claim token. Generation priority is the fast
// fallback first (h264 then av1; aac then opus); manifest delivery order is
// intentionally independent.
func (s *Store) ClaimDerivative(ctx context.Context, role string, maxAttempts int) (*DerivativeRow, error) {
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	var claimed *DerivativeRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'failed',
			     last_error = 'retry limit reached',
			     claimed_at = NULL,
			     claim_token = NULL,
			     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE role = ? AND status = 'pending' AND attempts >= ?`,
			role, maxAttempts,
		); err != nil {
			return err
		}
		row, err := scanDerivative(tx.QueryRowContext(ctx,
			`SELECT `+derivativeColumns+` FROM derivatives
			 WHERE role = ? AND status = 'pending' AND attempts < ?
			 ORDER BY CASE variant
			   WHEN 'h264' THEN 0
			   WHEN 'aac' THEN 0
			   WHEN 'av1' THEN 1
			   WHEN 'opus' THEN 1
			   ELSE 2
			 END, created_at ASC, id ASC
			 LIMIT 1`,
			role, maxAttempts,
		))
		if err != nil || row == nil {
			return err
		}
		token, err := newClaimToken()
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'running',
			     attempts = attempts + 1,
			     claimed_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
			     claim_token = ?,
			     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ? AND status = 'pending'`,
			token, row.ID,
		)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return nil
		}
		claimed, err = getDerivativeByIDTx(ctx, tx, row.ID)
		return err
	})
	return claimed, err
}

func newClaimToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// PublishDerivativeRequest is the final durable publish of one worker output.
// Publish runs inside the BEGIN IMMEDIATE transaction after claim, blob, and
// quota checks; the caller holds the blob hash lock and removes the destination
// if this method returns an error after Publish ran.
type PublishDerivativeRequest struct {
	ID            int64
	BlobID        string
	ClaimToken    string
	Mime          string
	Width         *int
	Height        *int
	DurationMs    *int64
	Size          int64
	MaxTotalBytes int64
	Publish       func() error
}

// PublishDerivative validates row ownership, quota, publishes the file via the
// callback, and marks the row ready in one short transaction. Over-quota
// outputs mark the row failed without publishing.
func (s *Store) PublishDerivative(ctx context.Context, request PublishDerivativeRequest) error {
	quotaExceeded := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row, err := getDerivativeByIDTx(ctx, tx, request.ID)
		if err != nil {
			return err
		}
		if row == nil || row.Status != "running" || row.BlobID != request.BlobID ||
			row.ClaimToken == nil || *row.ClaimToken != request.ClaimToken {
			return ErrDerivativeClaimLost
		}
		blob, err := getBlobTx(ctx, tx, request.BlobID)
		if err != nil {
			return err
		}
		if blob == nil {
			return ErrDerivativeClaimLost
		}
		if request.MaxTotalBytes > 0 {
			usage, err := usageBytesTx(ctx, tx)
			if err != nil {
				return err
			}
			if usage+request.Size > request.MaxTotalBytes {
				if _, err := tx.ExecContext(ctx,
					`UPDATE derivatives
					 SET status = 'failed',
					     last_error = 'quota_exceeded',
					     claimed_at = NULL,
					     claim_token = NULL,
					     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
					 WHERE id = ? AND status = 'running' AND claim_token = ?`,
					request.ID, request.ClaimToken,
				); err != nil {
					return err
				}
				quotaExceeded = true
				return nil
			}
		}
		if request.Publish != nil {
			if err := request.Publish(); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'ready',
			     mime = ?,
			     width = ?,
			     height = ?,
			     duration_ms = ?,
			     size = ?,
			     last_error = NULL,
			     claimed_at = NULL,
			     claim_token = NULL,
			     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ? AND status = 'running' AND claim_token = ? AND blob_id = ?`,
			request.Mime, request.Width, request.Height, request.DurationMs, request.Size,
			request.ID, request.ClaimToken, request.BlobID,
		)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return ErrDerivativeClaimLost
		}
		return nil
	})
	if err != nil {
		return err
	}
	if quotaExceeded {
		return ErrStorageQuotaExceeded
	}
	return nil
}

// FailDerivative marks a running row failed when the claim token still matches.
func (s *Store) FailDerivative(ctx context.Context, id int64, claimToken, message string) error {
	if len(message) > 1024 {
		message = message[:1024]
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE derivatives
		 SET status = 'failed',
		     last_error = ?,
		     claimed_at = NULL,
		     claim_token = NULL,
		     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ? AND status = 'running' AND claim_token = ?`,
		message, id, claimToken,
	)
	return err
}

// RecoverInterruptedDerivatives resets interrupted running rows on startup or
// shutdown. Rows at the attempt cap become failed; the rest return to pending.
func (s *Store) RecoverInterruptedDerivatives(ctx context.Context, maxAttempts int) (reset int, failed int, err error) {
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		exhausted, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'failed',
			     last_error = 'interrupted: retry limit reached',
			     claimed_at = NULL,
			     claim_token = NULL,
			     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE status = 'running' AND attempts >= ?`,
			maxAttempts,
		)
		if err != nil {
			return err
		}
		failedCount, err := exhausted.RowsAffected()
		if err != nil {
			return err
		}
		requeued, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'pending',
			     claimed_at = NULL,
			     claim_token = NULL,
			     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE status = 'running' AND attempts < ?`,
			maxAttempts,
		)
		if err != nil {
			return err
		}
		resetCount, err := requeued.RowsAffected()
		if err != nil {
			return err
		}
		reset = int(resetCount)
		failed = int(failedCount)
		return nil
	})
	return reset, failed, err
}

// MarkDerivativeMissing marks a ready row whose file disappeared as failed.
func (s *Store) MarkDerivativeMissing(ctx context.Context, id int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE derivatives
		 SET status = 'failed',
		     last_error = 'missing file',
		     width = CASE WHEN role IN ('video','audio') THEN NULL ELSE width END,
		     height = CASE WHEN role IN ('video','audio') THEN NULL ELSE height END,
		     duration_ms = CASE WHEN role IN ('video','audio') THEN NULL ELSE duration_ms END,
		     size = NULL,
		     claimed_at = NULL,
		     claim_token = NULL,
		     updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ? AND status = 'ready'`,
		id,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// DerivativeCounts is the stats summary for derivative rows.
type DerivativeCounts struct {
	Pending int
	Running int
	Ready   int
	Failed  int
	Bytes   int64
}

func (s *Store) DerivativeStats(ctx context.Context) (DerivativeCounts, error) {
	var counts DerivativeCounts
	err := s.db.QueryRowContext(ctx,
		`SELECT
		   COALESCE(SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN status = 'ready' THEN 1 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
		   COALESCE(SUM(CASE WHEN status = 'ready' THEN size ELSE 0 END), 0)
		 FROM derivatives`,
	).Scan(&counts.Pending, &counts.Running, &counts.Ready, &counts.Failed, &counts.Bytes)
	if err != nil {
		return DerivativeCounts{}, fmt.Errorf("derivative stats: %w", err)
	}
	return counts, nil
}
