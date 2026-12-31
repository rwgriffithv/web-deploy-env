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
	// row (purged, re-claimed, expired, or claim token changed).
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

var derivativeColumns = `id, blob_id, variant, format, role, status, mime,
	video_codec, audio_codec, width, height, duration_ms, size, sha256, attempts,
	last_error, ` + tsNullCol("claimed_at") + `, claim_token, claim_owner,
	` + tsNullCol("lease_expires_at") + `, ` + tsNullCol("published_path") + `,
	staged_path, ` + tsCol("created_at") + `, ` + tsCol("updated_at")

func scanDerivative(row rowScanner) (*DerivativeRow, error) {
	var (
		item        DerivativeRow
		videoCodec  sql.NullString
		audioCodec  sql.NullString
		width       sql.NullInt64
		height      sql.NullInt64
		durationMs  sql.NullInt64
		size        sql.NullInt64
		sha256      sql.NullString
		lastError   sql.NullString
		claimedAt   sql.NullString
		claimToken  sql.NullString
		claimOwner  sql.NullString
		leaseExpiry sql.NullString
		published   sql.NullString
		staged      sql.NullString
	)
	if err := row.Scan(
		&item.ID, &item.BlobID, &item.Variant, &item.Format, &item.Role, &item.Status,
		&item.Mime, &videoCodec, &audioCodec, &width, &height, &durationMs, &size, &sha256,
		&item.Attempts, &lastError, &claimedAt, &claimToken, &claimOwner, &leaseExpiry,
		&published, &staged, &item.CreatedAt, &item.UpdatedAt,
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
	item.SHA256 = stringPtrFromNull(sha256)
	item.LastError = stringPtrFromNull(lastError)
	item.ClaimedAt = stringPtrFromNull(claimedAt)
	item.ClaimToken = stringPtrFromNull(claimToken)
	item.ClaimOwner = stringPtrFromNull(claimOwner)
	item.LeaseExpiresAt = stringPtrFromNull(leaseExpiry)
	item.PublishedPath = stringPtrFromNull(published)
	item.StagedPath = stringPtrFromNull(staged)
	return &item, nil
}

func getDerivativeTx(ctx context.Context, tx *sql.Tx, blobID, variant, format string) (*DerivativeRow, error) {
	return scanDerivative(tx.QueryRowContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives
		 WHERE blob_id = $1 AND variant = $2 AND format = $3`,
		blobID, variant, format,
	))
}

func getDerivativeByIDTx(ctx context.Context, tx *sql.Tx, id int64) (*DerivativeRow, error) {
	return scanDerivative(tx.QueryRowContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives WHERE id = $1`, id,
	))
}

// GetDerivative returns one derivative row by its unique blob/variant/format
// key, or nil when absent.
func (s *Store) GetDerivative(ctx context.Context, blobID, variant, format string) (*DerivativeRow, error) {
	return scanDerivative(s.db.QueryRowContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives
		 WHERE blob_id = $1 AND variant = $2 AND format = $3`,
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
		`SELECT `+derivativeColumns+` FROM derivatives WHERE blob_id = $1 ORDER BY id`,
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
		`SELECT `+derivativeColumns+` FROM derivatives WHERE blob_id = $1 ORDER BY id`,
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
	args := make([]any, len(blobIDs))
	for index, id := range blobIDs {
		args[index] = id
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives
		 WHERE blob_id IN (`+placeholders(1, len(blobIDs))+`) ORDER BY blob_id, id`,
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

// ListAllDerivatives returns every derivative row (used by reconcile reports).
func (s *Store) ListAllDerivatives(ctx context.Context) ([]DerivativeRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives ORDER BY blob_id, id`,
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
	sha256Hex string,
	publishedPath string,
) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO derivatives
		   (blob_id, variant, format, role, status, mime, width, height, size, sha256, published_path)
		 VALUES ($1, $2, $3, 'image', 'ready', $4, $5, $6, $7, NULLIF($8,''), NULLIF($9,''))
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
		   sha256 = excluded.sha256,
		   published_path = excluded.published_path,
		   attempts = 0,
		   last_error = NULL,
		   claimed_at = NULL,
		   claim_token = NULL,
		   claim_owner = NULL,
		   lease_expires_at = NULL,
		   staged_path = NULL,
		   updated_at = now()`,
		blobID, variant, format, mime, width, height, size, sha256Hex, publishedPath,
	)
	return err
}

// UpsertReadyImageDerivative records a lazily generated image variant.
func (s *Store) UpsertReadyImageDerivative(
	ctx context.Context,
	blobID, variant, format, mime string,
	width, height int,
	size int64,
) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return upsertReadyImageDerivativeTx(ctx, tx, blobID, variant, format, mime, width, height, size, "", "")
	})
}

// PublishImageDerivativeRequest is one lazy image derivative publish with
// quota enforcement.
type PublishImageDerivativeRequest struct {
	BlobID        string
	Variant       string
	Format        string
	Mime          string
	Width         int
	Height        int
	Size          int64
	SHA256        string
	PublishedPath string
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
						 VALUES ($1, $2, $3, 'image', 'failed', $4, $5, $6, 0, 'quota_exceeded')`,
						request.BlobID, request.Variant, request.Format, request.Mime,
						request.Width, request.Height,
					); err != nil {
						return err
					}
				} else if _, err := tx.ExecContext(ctx,
					`UPDATE derivatives
					 SET role = 'image',
					     status = 'failed',
					     mime = $1,
					     width = $2,
					     height = $3,
					     size = NULL,
					     last_error = 'quota_exceeded',
					     claimed_at = NULL,
					     claim_token = NULL,
					     updated_at = now()
					 WHERE id = $4`,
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
			request.SHA256, request.PublishedPath,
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

// IngestRequest is one atomic ingest admission.
type IngestRequest struct {
	Blob               NewBlob
	Asset              NewAsset
	Transcodes         []NewDerivative
	Posters            []NewDerivative
	PublishPosters     map[string]bool
	PublishPosterPaths map[string]string
	Publish            func() error
	QueueLimits        map[string]int
	MaxTotalBytes      int64
	SessionID          string
	UploadExpiration   time.Duration
	Now                time.Time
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
	var row *MediaRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if request.SessionID != "" {
			result, err := tx.ExecContext(ctx,
				`UPDATE upload_sessions
				 SET state = 'completed', updated_at = now()
				 WHERE upload_id = $1 AND state = 'active'`,
				request.SessionID,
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
				 WHERE role = $1 AND status IN ('pending','running')`,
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
				if err := tx.QueryRowContext(ctx,
					`SELECT COALESCE(SUM(declared_bytes), 0)
					 FROM upload_sessions
					 WHERE state = 'active' AND created_at > now() - make_interval(secs => $1)`,
					request.UploadExpiration.Seconds(),
				).Scan(&reserved); err != nil {
					return err
				}
			} else {
				if err := tx.QueryRowContext(ctx,
					"SELECT COALESCE(SUM(declared_bytes), 0) FROM upload_sessions WHERE state = 'active'",
				).Scan(&reserved); err != nil {
					return err
				}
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
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				request.Blob.ID, request.Blob.Mime, request.Blob.Ext, request.Blob.Size,
				request.Blob.Width, request.Blob.Height, request.Blob.DurationMs, request.Blob.Kind,
			); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO assets (id, blob_id, original_name, search_name, visibility)
			 VALUES ($1, $2, $3, $4, $5)`,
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
					 VALUES ($1, $2, $3, $4, 'pending', $5, $6, $7, 0)`,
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
					     mime = $1,
					     video_codec = $2,
					     audio_codec = $3,
					     width = NULL,
					     height = NULL,
					     duration_ms = NULL,
					     size = NULL,
					     sha256 = NULL,
					     published_path = NULL,
					     staged_path = NULL,
					     attempts = 0,
					     last_error = NULL,
					     claimed_at = NULL,
					     claim_token = NULL,
					     claim_owner = NULL,
					     lease_expires_at = NULL,
					     updated_at = now()
					 WHERE id = $4`,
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
			publishedPath := request.PublishPosterPaths[key]
			if !ok {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO derivatives
					   (blob_id, variant, format, role, status, mime, width, height, duration_ms, size, sha256, published_path, attempts)
					 VALUES ($1, $2, $3, 'poster', 'ready', $4, $5, $6, $7, $8, NULLIF($9,''), NULLIF($10,''), 0)`,
					request.Blob.ID, plan.Variant, plan.Format, plan.Mime,
					plan.Width, plan.Height, plan.DurationMs, plan.Size,
					stringValue(plan.SHA256), publishedPath,
				); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE derivatives
				 SET role = 'poster',
				     status = 'ready',
				     mime = $1,
				     video_codec = NULL,
				     audio_codec = NULL,
				     width = $2,
				     height = $3,
				     duration_ms = $4,
				     size = $5,
				     sha256 = NULLIF($6,''),
				     published_path = NULLIF($7,''),
				     staged_path = NULL,
				     attempts = 0,
				     last_error = NULL,
				     claimed_at = NULL,
				     claim_token = NULL,
				     claim_owner = NULL,
				     lease_expires_at = NULL,
				     updated_at = now()
				 WHERE id = $8`,
				plan.Mime, plan.Width, plan.Height, plan.DurationMs, plan.Size,
				stringValue(plan.SHA256), publishedPath, existing.ID,
			); err != nil {
				return err
			}
		}

		row, err = getMediaTx(ctx, tx, request.Asset.ID)
		return err
	})
	return row, err
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// ClaimDerivative claims the next pending or lease-expired running row for a
// worker class, installing a fresh claim token, owner, 60 s lease, and
// incrementing attempts.
func (s *Store) ClaimDerivative(ctx context.Context, role string, maxAttempts int) (*DerivativeRow, error) {
	return s.ClaimDerivativeForOwner(ctx, role, maxAttempts, "worker", 60*time.Second)
}

func (s *Store) ClaimDerivativeForOwner(
	ctx context.Context,
	role string,
	maxAttempts int,
	owner string,
	leaseTTL time.Duration,
) (*DerivativeRow, error) {
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	if leaseTTL <= 0 {
		leaseTTL = 60 * time.Second
	}
	var claimed *DerivativeRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'failed',
			     last_error = 'retry limit reached',
			     claimed_at = NULL,
			     claim_token = NULL,
			     claim_owner = NULL,
			     lease_expires_at = NULL,
			     updated_at = now()
			 WHERE role = $1 AND status = 'pending' AND attempts >= $2`,
			role, maxAttempts,
		); err != nil {
			return err
		}
		row, err := scanDerivative(tx.QueryRowContext(ctx,
			`SELECT `+derivativeColumns+` FROM derivatives
			 WHERE role = $1
			   AND attempts < $2
			   AND (status = 'pending'
			        OR (status = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= now()))
			 ORDER BY CASE variant
			   WHEN 'h264' THEN 0
			   WHEN 'aac' THEN 0
			   WHEN 'av1' THEN 1
			   WHEN 'opus' THEN 1
			   ELSE 2
			 END, created_at ASC, id ASC
			 LIMIT 1
			 FOR UPDATE SKIP LOCKED`,
			role, maxAttempts,
		))
		if err != nil || row == nil {
			return err
		}
		token, err := newClaimToken()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'running',
			     attempts = attempts + 1,
			     claimed_at = now(),
			     claim_token = $1,
			     claim_owner = $2,
			     lease_expires_at = now() + make_interval(secs => $3),
			     heartbeat_at = now(),
			     updated_at = now()
			 WHERE id = $4`,
			token, owner, leaseTTL.Seconds(), row.ID,
		)
		if err != nil {
			return err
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

// HeartbeatDerivativeClaim CAS-extends a live claim lease. Returns false when
// the token was revoked or the lease expired.
func (s *Store) HeartbeatDerivativeClaim(ctx context.Context, id int64, claimToken string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE derivatives
		 SET lease_expires_at = now() + make_interval(secs => $3),
		     heartbeat_at = now(),
		     updated_at = now()
		 WHERE id = $1 AND claim_token = $2 AND status = 'running'
		   AND lease_expires_at > now()`,
		id, claimToken, ttl.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ReleaseDerivativeClaim returns an unstarted claim to pending immediately
// (SIGTERM drain for claims that have not begun work).
func (s *Store) ReleaseDerivativeClaim(ctx context.Context, id int64, claimToken string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE derivatives
		 SET status = 'pending',
		     attempts = GREATEST(attempts - 1, 0),
		     claimed_at = NULL,
		     claim_token = NULL,
		     claim_owner = NULL,
		     lease_expires_at = NULL,
		     heartbeat_at = NULL,
		     updated_at = now()
		 WHERE id = $1 AND claim_token = $2 AND status = 'running'`,
		id, claimToken,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// PublishDerivativeRequest is the final durable publish of one worker output.
type PublishDerivativeRequest struct {
	ID            int64
	BlobID        string
	ClaimToken    string
	Mime          string
	Width         *int
	Height        *int
	DurationMs    *int64
	Size          int64
	SHA256        string
	PublishedPath string
	MaxTotalBytes int64
	Publish       func() error
}

// PublishDerivative validates row ownership, quota, publishes the token-unique
// file via the callback, and CAS-marks the row ready with the published path.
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
		var expired bool
		if err := tx.QueryRowContext(ctx,
			`SELECT lease_expires_at IS NULL OR lease_expires_at <= now()
			 FROM derivatives WHERE id = $1`, request.ID,
		).Scan(&expired); err != nil {
			return err
		}
		if expired {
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
					     claim_owner = NULL,
					     lease_expires_at = NULL,
					     staged_path = NULL,
					     updated_at = now()
					 WHERE id = $1 AND status = 'running' AND claim_token = $2`,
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
			     mime = $1,
			     width = $2,
			     height = $3,
			     duration_ms = $4,
			     size = $5,
			     sha256 = NULLIF($6,''),
			     published_path = NULLIF($7,''),
			     staged_path = NULL,
			     last_error = NULL,
			     claimed_at = NULL,
			     claim_token = NULL,
			     claim_owner = NULL,
			     lease_expires_at = NULL,
			     updated_at = now()
			 WHERE id = $8 AND status = 'running' AND claim_token = $9 AND blob_id = $10
			   AND lease_expires_at > now()`,
			request.Mime, request.Width, request.Height, request.DurationMs, request.Size,
			request.SHA256, request.PublishedPath,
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
		     last_error = $1,
		     claimed_at = NULL,
		     claim_token = NULL,
		     claim_owner = NULL,
		     lease_expires_at = NULL,
		     staged_path = NULL,
		     updated_at = now()
		 WHERE id = $2 AND status = 'running' AND claim_token = $3`,
		message, id, claimToken,
	)
	return err
}

// RecoverInterruptedDerivatives is retained for test/CLI compatibility; it
// must not be called at startup or shutdown for multi-replica operation
// because dead-owner claims are reclaimed only after their 60 s lease expires.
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
			     claim_owner = NULL,
			     lease_expires_at = NULL,
			     updated_at = now()
			 WHERE status = 'running' AND lease_expires_at IS NOT NULL
			   AND lease_expires_at <= now() AND attempts >= $1`,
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
			     claim_owner = NULL,
			     lease_expires_at = NULL,
			     updated_at = now()
			 WHERE status = 'running' AND lease_expires_at IS NOT NULL
			   AND lease_expires_at <= now() AND attempts < $1`,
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
		     sha256 = NULL,
		     claimed_at = NULL,
		     claim_token = NULL,
		     claim_owner = NULL,
		     lease_expires_at = NULL,
		     updated_at = now()
		 WHERE id = $1 AND status = 'ready'`,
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

var _ = strings.TrimSpace
