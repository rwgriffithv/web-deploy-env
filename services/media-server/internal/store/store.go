// Package store owns the media PostgreSQL schema and every query, mapping
// snake_case rows to domain records in one place. PostgreSQL server time
// (now()/clock_timestamp()) owns expiry, rate-limit windows, leases, and
// cleanup cutoffs; caller/pod clocks are never authoritative.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/textnorm"
)

type MediaKind string

const (
	KindImage    MediaKind = "image"
	KindVideo    MediaKind = "video"
	KindAudio    MediaKind = "audio"
	KindDocument MediaKind = "document"
)

func (k MediaKind) Valid() bool {
	return k == KindImage || k == KindVideo || k == KindAudio || k == KindDocument
}

type Visibility string

const (
	VisibilityPublic  Visibility = "public"
	VisibilityPrivate Visibility = "private"
)

// BlobRow is immutable content metadata, keyed by the sha256 of the bytes.
type BlobRow struct {
	ID         string    `json:"id"`
	Mime       string    `json:"mime"`
	Ext        string    `json:"ext"`
	Size       int64     `json:"size"`
	Width      *int      `json:"width"`
	Height     *int      `json:"height"`
	DurationMs *int64    `json:"durationMs"`
	Kind       MediaKind `json:"kind"`
	CreatedAt  string    `json:"createdAt"`
}

// MediaRow is an asset joined with its blob. ID is the app-facing asset id;
// BlobID is the content hash used for storage and dedupe.
type MediaRow struct {
	ID             string     `json:"id"`
	BlobID         string     `json:"blobId"`
	OriginalName   string     `json:"originalName"`
	Mime           string     `json:"mime"`
	Ext            string     `json:"ext"`
	Size           int64      `json:"size"`
	Width          *int       `json:"width"`
	Height         *int       `json:"height"`
	DurationMs     *int64     `json:"durationMs"`
	Kind           MediaKind  `json:"kind"`
	Visibility     Visibility `json:"visibility"`
	CreatedAt      string     `json:"createdAt"`
	Referenced     bool       `json:"referenced"`
	ReferencedAt   *string    `json:"referencedAt"`
	UnreferencedAt *string    `json:"unreferencedAt"`
}

type NewBlob struct {
	ID         string
	Mime       string
	Ext        string
	Size       int64
	Width      *int
	Height     *int
	DurationMs *int64
	Kind       MediaKind
}

type NewAsset struct {
	ID           string
	BlobID       string
	OriginalName string
	Visibility   Visibility
}

// DerivativeRow is one row in the unified derivative plan/job table. Row ID is
// the durable job identity used for claim and publish ABA checks.
type DerivativeRow struct {
	ID             int64   `json:"id"`
	BlobID         string  `json:"blobId"`
	Variant        string  `json:"variant"`
	Format         string  `json:"format"`
	Role           string  `json:"role"`
	Status         string  `json:"status"`
	Mime           string  `json:"mime"`
	VideoCodec     *string `json:"videoCodec"`
	AudioCodec     *string `json:"audioCodec"`
	Width          *int    `json:"width"`
	Height         *int    `json:"height"`
	DurationMs     *int64  `json:"durationMs"`
	Size           *int64  `json:"size"`
	SHA256         *string `json:"sha256,omitempty"`
	Attempts       int     `json:"attempts"`
	LastError      *string `json:"lastError"`
	ClaimedAt      *string `json:"claimedAt"`
	ClaimToken     *string `json:"claimToken"`
	ClaimOwner     *string `json:"-"`
	LeaseExpiresAt *string `json:"-"`
	PublishedPath  *string `json:"-"`
	StagedPath     *string `json:"-"`
	CreatedAt      string  `json:"createdAt"`
	UpdatedAt      string  `json:"updatedAt"`
}

// NewDerivative is a planned derivative row before insertion.
type NewDerivative struct {
	Variant       string
	Format        string
	Role          string
	Status        string
	Mime          string
	VideoCodec    *string
	AudioCodec    *string
	Width         *int
	Height        *int
	DurationMs    *int64
	Size          *int64
	SHA256        *string
	PublishedPath *string
}

// ReferenceTag is the tag shape embedded in reference responses.
type ReferenceTag struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Reference is an app-owned key pointing at an asset. Payload is opaque to
// the media service; the consuming app owns its shape.
type Reference struct {
	Namespace string          `json:"namespace"`
	Key       string          `json:"key"`
	AssetID   string          `json:"assetId"`
	Payload   json.RawMessage `json:"payload"`
	Tags      []ReferenceTag  `json:"tags"`
	CreatedAt string          `json:"createdAt"`
	UpdatedAt string          `json:"updatedAt"`
}

type NewReference struct {
	Namespace string
	Key       string
	AssetID   string
	Payload   []byte
	TagIDs    []string
}

// Tag is a namespace-scoped tag definition with the namespace-wide count of
// live tagged references.
type Tag struct {
	ID             string `json:"id"`
	Namespace      string `json:"namespace"`
	Name           string `json:"name"`
	ReferenceCount int    `json:"referenceCount"`
	CreatedAt      string `json:"createdAt"`
	UpdatedAt      string `json:"updatedAt"`
}

type ReferenceListOptions struct {
	Namespace  string
	Prefix     string
	TagID      string
	Query      string
	Visibility Visibility
	Kinds      []MediaKind
	Limit      int
	Offset     int
}

type ListOptions struct {
	Limit      int
	Offset     int
	Kind       MediaKind
	Visibility Visibility
}

// DeletionPlanner converts blob metadata into paths relative to the media
// root. The store records those paths in the deletion outbox inside the same
// transaction that removes the metadata; the worker resolves them later.
type DeletionPlanner interface {
	OriginalRelPath(hash, ext string) (string, error)
	DerivativeRelPath(hash, variant, format string) (string, error)
}

// FileDeletion is one durable unlink intent.
type FileDeletion struct {
	Path          string  `json:"path"`
	BlobID        string  `json:"blobId"`
	Kind          string  `json:"kind"`
	CreatedAt     string  `json:"createdAt"`
	Attempts      int     `json:"attempts"`
	NextAttemptAt string  `json:"nextAttemptAt"`
	LastError     *string `json:"lastError,omitempty"`
	ClaimToken    *string `json:"-"`
	ClaimOwner    *string `json:"-"`
	LeaseExpires  *string `json:"-"`
}

// Timestamp expressions keep the public ISO-8601 millisecond UTC wire shape
// while columns are stored as PostgreSQL timestamptz.
const tsLayout = `'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'`

func tsCol(column string) string {
	return fmt.Sprintf(`to_char(%s AT TIME ZONE 'UTC', %s)`, column, tsLayout)
}

func tsNullCol(column string) string {
	return fmt.Sprintf(`to_char(%s AT TIME ZONE 'UTC', %s)`, column, tsLayout)
}

// withTx runs a write transaction with the standard bounded row-lock and
// statement timeouts. Startup/GC paths use withTxTimeouts explicitly.
func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.withTxTimeouts(ctx, 5*time.Second, 15*time.Second, fn)
}

func (s *Store) withTxTimeouts(
	ctx context.Context,
	lockTimeout, statementTimeout time.Duration,
	fn func(*sql.Tx) error,
) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`SET LOCAL lock_timeout = '%dms'`, lockTimeout.Milliseconds(),
	)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`SET LOCAL statement_timeout = '%dms'`, statementTimeout.Milliseconds(),
	)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

var mediaColumns = `a.id, a.blob_id, a.original_name, b.mime, b.ext, b.size,
	b.width, b.height, b.duration_ms, b.kind, a.visibility, ` + tsCol("a.created_at") + `, ` +
	tsNullCol("a.referenced_at") + `, ` + tsNullCol("a.unreferenced_at")

const mediaFrom = `assets a JOIN blobs b ON b.id = a.blob_id`

var blobColumns = `id, mime, ext, size, width, height, duration_ms, kind, ` + tsCol("created_at")

type rowScanner interface {
	Scan(dest ...any) error
}

func intPtrFromNull(value sql.NullInt64) *int {
	if !value.Valid {
		return nil
	}
	v := int(value.Int64)
	return &v
}

func int64PtrFromNull(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	v := value.Int64
	return &v
}

func stringPtrFromNull(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	v := value.String
	return &v
}

func scanMedia(row rowScanner) (*MediaRow, error) {
	var (
		media          MediaRow
		width          sql.NullInt64
		height         sql.NullInt64
		durationMs     sql.NullInt64
		referencedAt   sql.NullString
		unreferencedAt sql.NullString
	)
	if err := row.Scan(
		&media.ID, &media.BlobID, &media.OriginalName, &media.Mime, &media.Ext,
		&media.Size, &width, &height, &durationMs, &media.Kind, &media.Visibility,
		&media.CreatedAt, &referencedAt, &unreferencedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	media.Width = intPtrFromNull(width)
	media.Height = intPtrFromNull(height)
	media.DurationMs = int64PtrFromNull(durationMs)
	media.ReferencedAt = stringPtrFromNull(referencedAt)
	media.UnreferencedAt = stringPtrFromNull(unreferencedAt)
	media.Referenced = !unreferencedAt.Valid
	return &media, nil
}

func scanBlob(row rowScanner) (*BlobRow, error) {
	var (
		blob       BlobRow
		width      sql.NullInt64
		height     sql.NullInt64
		durationMs sql.NullInt64
	)
	if err := row.Scan(
		&blob.ID, &blob.Mime, &blob.Ext, &blob.Size, &width, &height,
		&durationMs, &blob.Kind, &blob.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	blob.Width = intPtrFromNull(width)
	blob.Height = intPtrFromNull(height)
	blob.DurationMs = int64PtrFromNull(durationMs)
	return &blob, nil
}

func getBlobTx(ctx context.Context, tx *sql.Tx, id string) (*BlobRow, error) {
	return scanBlob(tx.QueryRowContext(ctx, `SELECT `+blobColumns+` FROM blobs WHERE id = $1`, id))
}

// InsertBlob records immutable content metadata. Identical bytes are
// idempotent: an existing blob row is returned unchanged.
func (s *Store) InsertBlob(ctx context.Context, blob NewBlob) (*BlobRow, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO blobs (id, mime, ext, size, width, height, duration_ms, kind)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 ON CONFLICT(id) DO NOTHING`,
		blob.ID, blob.Mime, blob.Ext, blob.Size, blob.Width, blob.Height, blob.DurationMs, blob.Kind,
	)
	if err != nil {
		return nil, err
	}
	row, err := s.GetBlob(ctx, blob.ID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("failed to read blob row %s", blob.ID)
	}
	return row, nil
}

func (s *Store) GetBlob(ctx context.Context, id string) (*BlobRow, error) {
	return scanBlob(s.db.QueryRowContext(ctx, `SELECT `+blobColumns+` FROM blobs WHERE id = $1`, id))
}

func assetSearchName(originalName string) string {
	return textnorm.FilenameSearchKey(originalName)
}

func (s *Store) InsertAsset(ctx context.Context, asset NewAsset) (*MediaRow, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO assets (id, blob_id, original_name, search_name, visibility)
		 VALUES ($1, $2, $3, $4, $5)`,
		asset.ID, asset.BlobID, asset.OriginalName,
		assetSearchName(asset.OriginalName), asset.Visibility,
	)
	if err != nil {
		return nil, err
	}
	row, err := s.GetMedia(ctx, asset.ID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("failed to read asset row %s", asset.ID)
	}
	return row, nil
}

func (s *Store) GetMedia(ctx context.Context, id string) (*MediaRow, error) {
	return scanMedia(
		s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = $1`, id),
	)
}

func getMediaTx(ctx context.Context, tx *sql.Tx, id string) (*MediaRow, error) {
	return scanMedia(
		tx.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = $1`, id),
	)
}

func placeholders(start, count int) string {
	parts := make([]string, count)
	for index := 0; index < count; index++ {
		parts[index] = fmt.Sprintf("$%d", start+index)
	}
	return strings.Join(parts, ",")
}

func (s *Store) ListMediaByIDs(ctx context.Context, ids []string) (map[string]*MediaRow, error) {
	out := map[string]*MediaRow{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for index, id := range ids {
		args[index] = id
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id IN (`+placeholders(1, len(ids))+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		row, err := scanMedia(rows)
		if err != nil {
			return nil, err
		}
		out[row.ID] = row
	}
	return out, rows.Err()
}

func (s *Store) GetReferencedMedia(ctx context.Context, id string) (*MediaRow, error) {
	return scanMedia(
		s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+`
		 WHERE a.id = $1 AND a.unreferenced_at IS NULL
		   AND EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)`, id),
	)
}

func (s *Store) ListMedia(ctx context.Context, options ListOptions) ([]MediaRow, error) {
	query := `SELECT ` + mediaColumns + ` FROM ` + mediaFrom + `
		WHERE a.unreferenced_at IS NULL
		  AND EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)`
	args := []any{}
	if options.Kind != "" {
		args = append(args, options.Kind)
		query += ` AND b.kind = $` + fmt.Sprint(len(args))
	}
	if options.Visibility != "" {
		args = append(args, options.Visibility)
		query += ` AND a.visibility = $` + fmt.Sprint(len(args))
	}
	args = append(args, options.Limit, options.Offset)
	query += fmt.Sprintf(` ORDER BY a.created_at DESC, a.id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []MediaRow{}
	for rows.Next() {
		row, err := scanMedia(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *row)
	}
	return items, rows.Err()
}

func (s *Store) ListReferencedAssets(ctx context.Context) ([]MediaRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+mediaColumns+` FROM `+mediaFrom+`
		 WHERE a.unreferenced_at IS NULL
		   AND EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)
		 ORDER BY a.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []MediaRow{}
	for rows.Next() {
		row, err := scanMedia(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *row)
	}
	return items, rows.Err()
}

func usageBytesTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var originals int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(size), 0) FROM blobs").Scan(&originals); err != nil {
		return 0, err
	}
	var derivatives int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(size), 0) FROM derivatives WHERE status = 'ready'",
	).Scan(&derivatives); err != nil {
		return 0, err
	}
	return originals + derivatives, nil
}

func (s *Store) UsageBytes(ctx context.Context) (int64, error) {
	var originals int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size), 0) FROM blobs").Scan(&originals); err != nil {
		return 0, err
	}
	var derivatives int64
	if err := s.db.QueryRowContext(ctx,
		"SELECT COALESCE(SUM(size), 0) FROM derivatives WHERE status = 'ready'",
	).Scan(&derivatives); err != nil {
		return 0, err
	}
	return originals + derivatives, nil
}

func (s *Store) CountMedia(ctx context.Context) (media, derivatives int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets").Scan(&media); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM derivatives").Scan(&derivatives)
	return media, derivatives, err
}

func (s *Store) CountReferencedAssets(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM assets a
		 WHERE a.unreferenced_at IS NULL
		   AND EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)`,
	).Scan(&count)
	return count, err
}

// ListAllBlobs returns every blob row for reconcile reports.
func (s *Store) ListAllBlobs(ctx context.Context) ([]BlobRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+blobColumns+` FROM blobs b ORDER BY b.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []BlobRow{}
	for rows.Next() {
		row, err := scanBlob(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *row)
	}
	return items, rows.Err()
}

// ListOrphanedBlobsOlderThan returns blobs with no asset rows using DB time.
func (s *Store) ListOrphanedBlobsOlderThan(ctx context.Context, grace time.Duration) ([]BlobRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+blobColumns+`
		 FROM blobs b
		 WHERE NOT EXISTS (SELECT 1 FROM assets a WHERE a.blob_id = b.id)
		   AND b.created_at <= now() - make_interval(secs => $1)`,
		grace.Seconds(),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []BlobRow{}
	for rows.Next() {
		row, err := scanBlob(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *row)
	}
	return items, rows.Err()
}

func (s *Store) GetSetting(ctx context.Context, key string) (*string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = $1", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// AllSettings returns every stored key/value row.
func (s *Store) AllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT key, value FROM settings ORDER BY key")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, rows.Err()
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES ($1, $2)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = now()`,
		key, value,
	)
	return err
}

func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for key, value := range values {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES ($1, $2)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = now()`,
			key, value,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BackdateAssetUnreferenced moves an asset's unreferenced timestamp. It exists
// so retention tests can simulate elapsed DB time without sleeping.
func (s *Store) BackdateAssetUnreferenced(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE assets SET unreferenced_at = $1 WHERE id = $2", at.UTC(), id,
	)
	return err
}

// BackdateBlobCreated moves a blob's creation timestamp for orphan-grace tests.
func (s *Store) BackdateBlobCreated(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE blobs SET created_at = $1 WHERE id = $2", at.UTC(), id,
	)
	return err
}
