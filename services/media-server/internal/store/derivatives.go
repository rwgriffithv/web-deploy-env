package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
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

// PathFunc derives claim-token-unique staged and published relative paths for
// a derivative row. internal/storage owns the layout; the store only records it.
type PathFunc func(blobID, claimToken, variant, format string) (stagedRel, publishedRel string, err error)

var derivativeColumns = `id, blob_id, variant, format, role, status, mime,
	video_codec, audio_codec, width, height, duration_ms, size, sha256, attempts,
	last_error, ` + tsNullCol("failed_at") + `, ` + tsNullCol("claimed_at") + `,
	claim_token, claim_owner, ` + tsNullCol("lease_expires_at") + `,
	published_path, staged_path, ` + tsCol("created_at") + `,
	` + tsCol("updated_at")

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
		failedAt    sql.NullString
		claimedAt   sql.NullString
		claimToken  sql.NullString
		claimOwner  sql.NullString
		leaseExpiry sql.NullString
		published   sql.NullString
		staged      sql.NullString
	)
	if err := row.Scan(
		&item.ID, &item.BlobID, &item.Variant, &item.Format, &item.Role, &item.Status,
		&item.Mime, &videoCodec, &audioCodec, &width, &height, &durationMs, &size,
		&sha256, &item.Attempts, &lastError, &failedAt, &claimedAt, &claimToken,
		&claimOwner, &leaseExpiry, &published, &staged, &item.CreatedAt, &item.UpdatedAt,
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
	item.FailedAt = stringPtrFromNull(failedAt)
	item.ClaimedAt = stringPtrFromNull(claimedAt)
	item.ClaimToken = stringPtrFromNull(claimToken)
	item.ClaimOwner = stringPtrFromNull(claimOwner)
	item.LeaseExpiresAt = stringPtrFromNull(leaseExpiry)
	item.PublishedPath = stringPtrFromNull(published)
	item.StagedPath = stringPtrFromNull(staged)
	return &item, nil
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
// missing files and report fail-closed findings.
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

// IngestRequest is one atomic ingest admission. All durable files are already
// published to their claim-token-unique paths and pending_publications rows
// reserved before this transaction. No filesystem operation occurs under row
// locks.
type IngestRequest struct {
	Blob           NewBlob
	Asset          NewAsset
	Transcodes     []NewDerivative
	Posters        []NewDerivative
	PublishPosters map[string]bool
	// PosterReplaceFrom maps poster key to the expected old published path for
	// CAS repair of a missing file. Empty means insert/new path.
	PosterReplaceFrom map[string]string
	// PendingPaths are the durable paths this transaction consumes. Each must
	// have a live pending_publications row owned by PublicationToken.
	PendingPaths         []string
	PublicationToken     string
	PublicationOperation string
	// RepairOriginal, when set, CAS-updates an existing blob's original_path
	// only if it still points at ExpectedOriginalPath.
	RepairOriginal       bool
	ExpectedOriginalPath string
	QueueLimits          map[string]int
	MaxTotalBytes        int64
	Finish               *UploadFinish
}

// UploadFinish fences ingest metadata commit to a current finish lease.
type UploadFinish struct {
	UploadID   string
	ClaimToken string
}

// DerivativeKey is the stable map key for one blob's (variant, format) row.
func DerivativeKey(variant, format string) string {
	return variant + "\x00" + format
}

func posterKey(variant, format string) string {
	return DerivativeKey(variant, format)
}

func enqueueFileDeletionIfAbsentTx(ctx context.Context, tx *sql.Tx, path, blobID, kind string) error {
	if path == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO file_deletions (path, blob_id, kind)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (path) DO NOTHING`, path, blobID, kind,
	)
	return err
}

// AdmitIngest atomically creates/reuses blob metadata, creates the asset and
// planned derivatives, consumes pending publication intents, and completes the
// fenced upload session all in one transaction.
func (s *Store) AdmitIngest(ctx context.Context, request IngestRequest) (*MediaRow, error) {
	var row *MediaRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`SELECT pg_advisory_xact_lock($1)`, ContentLockKey(request.Blob.ID)); err != nil {
			return err
		}
		var finishSession *UploadSession
		if request.Finish != nil {
			session, err := verifyFinishLeaseTx(ctx, tx, request.Finish.UploadID, request.Finish.ClaimToken)
			if err != nil {
				return err
			}
			finishSession = session
		}

		existingBlob, err := scanBlob(tx.QueryRowContext(ctx,
			`SELECT `+blobColumns+` FROM blobs WHERE id = $1 FOR UPDATE`, request.Blob.ID,
		))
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
			key := posterKey(plan.Variant, plan.Format)
			size := int64(0)
			if plan.Size != nil {
				size = *plan.Size
			}
			existing, ok := existingByKey[key]
			if !ok || existing.Status != "ready" ||
				request.PublishPosters[key] {
				if ok && existing.Status == "ready" && existing.Size != nil && roomForUpgrade(size, *existing.Size) {
					additions += size - *existing.Size
				} else {
					additions += size
				}
			}
		}
		if request.MaxTotalBytes > 0 {
			usage, err := usageBytesTx(ctx, tx)
			if err != nil {
				return err
			}
			var reserved int64
			query := `SELECT COALESCE(SUM(declared_bytes), 0)
			          FROM upload_sessions
			          WHERE (state = 'finishing' OR (state = 'active' AND expires_at > clock_timestamp()))`
			args := []any{}
			if request.Finish != nil {
				query += ` AND upload_id <> $1`
				args = append(args, request.Finish.UploadID)
			}
			if err := tx.QueryRowContext(ctx, query, args...).Scan(&reserved); err != nil {
				return err
			}
			if usage+reserved+additions > request.MaxTotalBytes {
				return ErrStorageQuotaExceeded
			}
		}

		for _, path := range request.PendingPaths {
			if err := ConsumePendingPublicationTx(ctx, tx, path, request.PublicationToken, request.PublicationOperation); err != nil {
				return err
			}
		}

		if existingBlob == nil {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO blobs (id, mime, ext, size, width, height, duration_ms, kind, original_path)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				request.Blob.ID, request.Blob.Mime, request.Blob.Ext, request.Blob.Size,
				request.Blob.Width, request.Blob.Height, request.Blob.DurationMs,
				request.Blob.Kind, request.Blob.OriginalPath,
			); err != nil {
				return err
			}
		} else if request.RepairOriginal {
			if _, err := tx.ExecContext(ctx,
				`UPDATE blobs SET original_path = $2
				 WHERE id = $1 AND original_path = $3`,
				request.Blob.ID, request.Blob.OriginalPath, request.ExpectedOriginalPath,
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
					 SET status = 'pending', mime = $1, video_codec = $2, audio_codec = $3,
					     width = NULL, height = NULL, duration_ms = NULL, size = NULL,
					     sha256 = NULL, published_path = NULL, staged_path = NULL,
					     attempts = 0, last_error = NULL, failed_at = NULL,
					     claimed_at = NULL, claim_token = NULL, claim_owner = NULL,
					     lease_expires_at = NULL, updated_at = clock_timestamp()
					 WHERE id = $4 AND status = 'failed'`,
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
			publishedPath := stringValue(plan.PublishedPath)
			if publishedPath == "" {
				return errors.New("ready poster is missing a published path")
			}
			if !ok {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO derivatives
					   (blob_id, variant, format, role, status, mime, width, height,
					    duration_ms, size, sha256, published_path, attempts)
					 VALUES ($1, $2, $3, 'poster', 'ready', $4, $5, $6, $7, $8,
					         NULLIF($9,''), $10, 0)`,
					request.Blob.ID, plan.Variant, plan.Format, plan.Mime,
					plan.Width, plan.Height, plan.DurationMs, plan.Size,
					stringValue(plan.SHA256), publishedPath,
				); err != nil {
					return err
				}
				continue
			}
			if existing.PublishedPath != nil && *existing.PublishedPath != "" &&
				*existing.PublishedPath != publishedPath {
				if err := enqueueFileDeletionIfAbsentTx(ctx, tx, *existing.PublishedPath, request.Blob.ID, "derivative"); err != nil {
					return err
				}
			}
			expectedOld := request.PosterReplaceFrom[key]
			if expectedOld == "" && existing.PublishedPath != nil {
				expectedOld = *existing.PublishedPath
			}
			result, err := tx.ExecContext(ctx,
				`UPDATE derivatives
				 SET role = 'poster', status = 'ready', mime = $1,
				     video_codec = NULL, audio_codec = NULL, width = $2, height = $3,
				     duration_ms = $4, size = $5, sha256 = NULLIF($6,''),
				     published_path = $7, staged_path = NULL, attempts = 0,
				     last_error = NULL, failed_at = NULL, claimed_at = NULL,
				     claim_token = NULL, claim_owner = NULL, lease_expires_at = NULL,
				     updated_at = clock_timestamp()
				 WHERE id = $8 AND status = 'ready'
				   AND COALESCE(published_path, '') = $9`,
				plan.Mime, plan.Width, plan.Height, plan.DurationMs, plan.Size,
				stringValue(plan.SHA256), publishedPath, existing.ID, expectedOld,
			)
			if err != nil {
				return err
			}
			if changed, _ := result.RowsAffected(); changed != 1 {
				// Concurrent repair won; leave our own token file
				// unreferenced and keep the winner's metadata.
				continue
			}
		}

		if finishSession != nil {
			result, err := tx.ExecContext(ctx,
				`UPDATE upload_sessions
				 SET state = 'completed', completed_asset_id = $2,
				     finishing_at = NULL, failure_reason = NULL,
				     updated_at = clock_timestamp()
				 WHERE upload_id = $1 AND state = 'finishing'`,
				request.Finish.UploadID, request.Asset.ID,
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
			result, err = tx.ExecContext(ctx,
				`DELETE FROM upload_leases
				 WHERE upload_id = $1 AND claim_token = $2 AND operation = 'finish'`,
				request.Finish.UploadID, request.Finish.ClaimToken,
			)
			if err != nil {
				return err
			}
			changed, err = result.RowsAffected()
			if err != nil {
				return err
			}
			if changed != 1 {
				return ErrUploadLeaseLost
			}
		}

		// A concurrent ingest or repair may have won the blob metadata race.
		// Any token file published by this request that the committed blob or
		// derivative rows do not reference must be durably queued for deletion.
		finalBlob, err := getBlobTx(ctx, tx, request.Blob.ID)
		if err != nil {
			return err
		}
		finalDerivatives, err := listDerivativesTx(ctx, tx, request.Blob.ID)
		if err != nil {
			return err
		}
		referenced := map[string]bool{}
		if finalBlob != nil && finalBlob.OriginalPath != "" {
			referenced[finalBlob.OriginalPath] = true
		}
		for _, item := range finalDerivatives {
			if item.PublishedPath != nil && *item.PublishedPath != "" {
				referenced[*item.PublishedPath] = true
			}
		}
		for _, path := range request.PendingPaths {
			if path == "" || referenced[path] {
				continue
			}
			kind := "derivative"
			if path == request.Blob.OriginalPath {
				kind = "original"
			}
			if err := enqueueFileDeletionIfAbsentTx(ctx, tx, path, request.Blob.ID, kind); err != nil {
				return err
			}
		}

		row, err = getMediaTx(ctx, tx, request.Asset.ID)
		return err
	})
	return row, err
}

func roomForUpgrade(newSize, oldSize int64) bool {
	return newSize > oldSize
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func newClaimToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func claimDerivativeRowTx(
	ctx context.Context,
	tx *sql.Tx,
	row *DerivativeRow,
	owner string,
	ttl time.Duration,
	maxAttempts int,
	pathFn PathFunc,
) (*DerivativeRow, bool, error) {
	if row == nil || row.Status == "ready" || row.Status == "failed" {
		return row, false, nil
	}
	if row.Attempts >= maxAttempts {
		if _, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'failed', last_error = 'retry limit reached',
			     failed_at = clock_timestamp(), claimed_at = NULL,
			     claim_token = NULL, claim_owner = NULL, lease_expires_at = NULL,
			     heartbeat_at = NULL, staged_path = NULL, published_path = NULL,
			     updated_at = clock_timestamp()
			 WHERE id = $1 AND status IN ('pending','running')`,
			row.ID,
		); err != nil {
			return nil, false, err
		}
		updated, err := getDerivativeByIDTx(ctx, tx, row.ID)
		return updated, false, err
	}
	if row.Status == "running" {
		var expired bool
		if err := tx.QueryRowContext(ctx,
			`SELECT lease_expires_at IS NULL OR lease_expires_at <= clock_timestamp()
			 FROM derivatives WHERE id = $1`, row.ID,
		).Scan(&expired); err != nil {
			return nil, false, err
		}
		if !expired {
			return row, false, nil
		}
	}
	if row.Status == "pending" && row.Attempts > 0 {
		var ready bool
		if err := tx.QueryRowContext(ctx,
			`SELECT updated_at <= clock_timestamp()
			   - make_interval(secs => LEAST(3600, 5 * power(2, GREATEST(attempts - 1, 0))))
			 FROM derivatives WHERE id = $1`, row.ID,
		).Scan(&ready); err != nil {
			return nil, false, err
		}
		if !ready {
			return row, false, nil
		}
	}
	token, err := newClaimToken()
	if err != nil {
		return nil, false, err
	}
	staged, published, err := pathFn(row.BlobID, token, row.Variant, row.Format)
	if err != nil {
		return nil, false, err
	}
	if staged == "" || published == "" || staged == published {
		return nil, false, errors.New("claim path function returned invalid token paths")
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE derivatives
		 SET status = 'running', attempts = attempts + 1,
		     claimed_at = clock_timestamp(), claim_token = $2, claim_owner = $3,
		     lease_expires_at = clock_timestamp() + make_interval(secs => $4),
		     heartbeat_at = clock_timestamp(), staged_path = $5,
		     published_path = $6, failed_at = NULL, last_error = NULL,
		     updated_at = clock_timestamp()
		 WHERE id = $1 AND status IN ('pending','running')
		   AND (status = 'pending' OR lease_expires_at IS NULL
		        OR lease_expires_at <= clock_timestamp())`,
		row.ID, token, owner, ttl.Seconds(), staged, published,
	)
	if err != nil {
		if stringsContainsUnique(err) {
			return nil, false, errors.New("derivative token path collision")
		}
		return nil, false, err
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		return nil, false, ErrDerivativeClaimLost
	}
	updated, err := getDerivativeByIDTx(ctx, tx, row.ID)
	return updated, err == nil, err
}

// ClaimDerivativeForOwner claims the next pending or lease-expired running row
// for a worker class, incrementing attempts only on claim and reserving
// token-unique staged/published paths before any files are created.
func (s *Store) ClaimDerivativeForOwner(
	ctx context.Context,
	role string,
	maxAttempts int,
	owner string,
	leaseTTL time.Duration,
	pathFn PathFunc,
) (*DerivativeRow, error) {
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if leaseTTL <= 0 {
		leaseTTL = 60 * time.Second
	}
	if pathFn == nil {
		return nil, errors.New("derivative path function is required")
	}
	var claimed *DerivativeRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'failed', last_error = 'retry limit reached',
			     failed_at = clock_timestamp(), claimed_at = NULL,
			     claim_token = NULL, claim_owner = NULL, lease_expires_at = NULL,
			     heartbeat_at = NULL, staged_path = NULL, published_path = NULL,
			     updated_at = clock_timestamp()
			 WHERE role = $1 AND status IN ('pending','running')
			   AND attempts >= $2`,
			role, maxAttempts,
		); err != nil {
			return err
		}
		row, err := scanDerivative(tx.QueryRowContext(ctx,
			`SELECT `+derivativeColumns+` FROM derivatives
			 WHERE role = $1
			   AND attempts < $2
			   AND (
			     (status = 'pending' AND (
			        attempts = 0 OR updated_at <= clock_timestamp()
			          - make_interval(secs => LEAST(3600, 5 * power(2, GREATEST(attempts - 1, 0))))
			     ))
			     OR (status = 'running' AND lease_expires_at IS NOT NULL
			         AND lease_expires_at <= clock_timestamp())
			   )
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
		claimed, _, err = claimDerivativeRowTx(ctx, tx, row, owner, leaseTTL, maxAttempts, pathFn)
		return err
	})
	return claimed, err
}

// EnsureAndClaimImageDerivative ensures a lazy image derivative row exists and
// attempts to claim it. claimed reports whether this caller acquired the claim;
// when another replica or goroutine already holds an unexpired claim, it returns
// the current row so callers poll with bounded wait.
func (s *Store) EnsureAndClaimImageDerivative(
	ctx context.Context,
	blobID, variant, format, mime, owner string,
	maxAttempts int,
	leaseTTL time.Duration,
	pathFn PathFunc,
) (*DerivativeRow, bool, error) {
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if leaseTTL <= 0 {
		leaseTTL = 60 * time.Second
	}
	if pathFn == nil {
		return nil, false, errors.New("derivative path function is required")
	}
	var result *DerivativeRow
	claimed := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO derivatives
			   (blob_id, variant, format, role, status, mime, attempts)
			 VALUES ($1, $2, $3, 'image', 'pending', $4, 0)
			 ON CONFLICT (blob_id, variant, format) DO NOTHING`,
			blobID, variant, format, mime,
		); err != nil {
			return err
		}
		row, err := scanDerivative(tx.QueryRowContext(ctx,
			`SELECT `+derivativeColumns+` FROM derivatives
			 WHERE blob_id = $1 AND variant = $2 AND format = $3
			 FOR UPDATE SKIP LOCKED`, blobID, variant, format,
		))
		if err != nil || row == nil {
			return err
		}
		result, claimed, err = claimDerivativeRowTx(ctx, tx, row, owner, leaseTTL, maxAttempts, pathFn)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	if result == nil {
		row, err := s.GetDerivative(ctx, blobID, variant, format)
		return row, false, err
	}
	return result, claimed, nil
}

// HeartbeatDerivativeClaim CAS-extends a live claim lease using DB time.
func (s *Store) HeartbeatDerivativeClaim(ctx context.Context, id int64, claimToken string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE derivatives
		 SET lease_expires_at = clock_timestamp() + make_interval(secs => $3),
		     heartbeat_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = $1 AND claim_token = $2 AND status = 'running'
		   AND lease_expires_at > clock_timestamp()`,
		id, claimToken, ttl.Seconds(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ReleaseDerivativeClaim returns an unstarted claim to pending immediately.
func (s *Store) ReleaseDerivativeClaim(ctx context.Context, id int64, claimToken string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE derivatives
		 SET status = 'pending', attempts = GREATEST(attempts - 1, 0),
		     claimed_at = NULL, claim_token = NULL, claim_owner = NULL,
		     lease_expires_at = NULL, heartbeat_at = NULL,
		     staged_path = NULL, published_path = NULL, updated_at = clock_timestamp()
		 WHERE id = $1 AND claim_token = $2 AND status = 'running'`,
		id, claimToken,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// MarkDerivativeReadyRequest is the metadata CAS after a worker has written,
// hashed, fsynced, and renamed its output to the claim-reserved published path.
type MarkDerivativeReadyRequest struct {
	ID            int64
	BlobID        string
	ClaimToken    string
	Mime          string
	Width         *int
	Height        *int
	DurationMs    *int64
	Size          int64
	SHA256        string
	MaxTotalBytes int64
}

// MarkDerivativeReady CAS-publishes a derivative row only when the current
// unexpired claim token still matches. No filesystem operation occurs here.
func (s *Store) MarkDerivativeReady(ctx context.Context, request MarkDerivativeReadyRequest) error {
	quotaExceeded := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row, err := getDerivativeByIDTx(ctx, tx, request.ID)
		if err != nil {
			return err
		}
		if row == nil || row.Status != "running" || row.BlobID != request.BlobID ||
			row.ClaimToken == nil || *row.ClaimToken != request.ClaimToken ||
			row.PublishedPath == nil || *row.PublishedPath == "" {
			return ErrDerivativeClaimLost
		}
		var expired bool
		if err := tx.QueryRowContext(ctx,
			`SELECT lease_expires_at IS NULL OR lease_expires_at <= clock_timestamp()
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
					 SET status = 'failed', last_error = 'quota_exceeded',
					     failed_at = clock_timestamp(), claimed_at = NULL,
					     claim_token = NULL, claim_owner = NULL,
					     lease_expires_at = NULL, heartbeat_at = NULL,
					     staged_path = NULL, published_path = NULL,
					     updated_at = clock_timestamp()
					 WHERE id = $1 AND status = 'running' AND claim_token = $2`,
					request.ID, request.ClaimToken,
				); err != nil {
					return err
				}
				quotaExceeded = true
				return nil
			}
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'ready', mime = $1, width = $2, height = $3,
			     duration_ms = $4, size = $5, sha256 = NULLIF($6,''),
			     staged_path = NULL, last_error = NULL, failed_at = NULL,
			     claimed_at = NULL, claim_token = NULL, claim_owner = NULL,
			     lease_expires_at = NULL, heartbeat_at = NULL,
			     updated_at = clock_timestamp()
			 WHERE id = $7 AND status = 'running' AND claim_token = $8
			   AND blob_id = $9 AND lease_expires_at > clock_timestamp()
			   AND published_path IS NOT NULL`,
			request.Mime, request.Width, request.Height, request.DurationMs,
			request.Size, request.SHA256, request.ID, request.ClaimToken,
			request.BlobID,
		)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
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

// FailDerivativeClaim records a failure under the current claim token. Rows
// below maxAttempts return to pending with exponential backoff; rows at the cap
// become terminal failed with failed_at so poison inputs cannot loop forever.
func (s *Store) FailDerivativeClaim(
	ctx context.Context,
	id int64,
	claimToken, message string,
	maxAttempts int,
) (bool, error) {
	if len(message) > 1024 {
		message = message[:1024]
	}
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	terminal := false
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var attempts int
		err := tx.QueryRowContext(ctx,
			`SELECT attempts FROM derivatives
			 WHERE id = $1 AND status = 'running' AND claim_token = $2
			 FOR UPDATE`, id, claimToken,
		).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if attempts >= maxAttempts {
			terminal = true
			_, err := tx.ExecContext(ctx,
				`UPDATE derivatives
				 SET status = 'failed', last_error = $3,
				     failed_at = clock_timestamp(), claimed_at = NULL,
				     claim_token = NULL, claim_owner = NULL,
				     lease_expires_at = NULL, heartbeat_at = NULL,
				     staged_path = NULL, published_path = NULL,
				     updated_at = clock_timestamp()
				 WHERE id = $1 AND status = 'running' AND claim_token = $2`,
				id, claimToken, message,
			)
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE derivatives
			 SET status = 'pending', last_error = $3, claimed_at = NULL,
			     claim_token = NULL, claim_owner = NULL,
			     lease_expires_at = NULL, heartbeat_at = NULL,
			     staged_path = NULL, published_path = NULL,
			     updated_at = clock_timestamp()
			 WHERE id = $1 AND status = 'running' AND claim_token = $2`,
			id, claimToken, message,
		)
		return err
	})
	return terminal, err
}

// FailDerivative marks a running row terminal failed when the token matches.
func (s *Store) FailDerivative(ctx context.Context, id int64, claimToken, message string) error {
	_, err := s.FailDerivativeClaim(ctx, id, claimToken, message, 1)
	return err
}

// MarkDerivativeMissing marks a ready row whose file disappeared as failed.
func (s *Store) MarkDerivativeMissing(ctx context.Context, id int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE derivatives
		 SET status = 'failed', last_error = 'missing file',
		     failed_at = clock_timestamp(),
		     width = CASE WHEN role IN ('video','audio') THEN NULL ELSE width END,
		     height = CASE WHEN role IN ('video','audio') THEN NULL ELSE height END,
		     duration_ms = CASE WHEN role IN ('video','audio') THEN NULL ELSE duration_ms END,
		     size = NULL, sha256 = NULL, published_path = NULL,
		     staged_path = NULL, claimed_at = NULL, claim_token = NULL,
		     claim_owner = NULL, lease_expires_at = NULL,
		     updated_at = clock_timestamp()
		 WHERE id = $1 AND status = 'ready'`, id,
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

// ListDerivativeReferencePaths returns all staged/published derivative paths
// so orphan GC protects files whose metadata CAS has not yet committed or that
// are live.
func (s *Store) ListDerivativeReferencePaths(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT staged_path FROM derivatives WHERE staged_path IS NOT NULL
		 UNION ALL
		 SELECT published_path FROM derivatives WHERE published_path IS NOT NULL`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		out[path] = true
	}
	return out, rows.Err()
}

// ListMissingReadyDerivatives returns ready rows lacking a published path.
func (s *Store) ListMissingReadyDerivatives(ctx context.Context) ([]DerivativeRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+derivativeColumns+` FROM derivatives
		 WHERE status = 'ready' AND (published_path IS NULL OR published_path = '')`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanDerivativeRows(rows)
}
