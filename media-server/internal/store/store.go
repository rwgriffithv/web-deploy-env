// Package store owns the media SQLite schema and every query, mapping
// snake_case rows to domain records in one place.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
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
	ID        string    `json:"id"`
	Mime      string    `json:"mime"`
	Ext       string    `json:"ext"`
	Size      int64     `json:"size"`
	Width     *int      `json:"width"`
	Height    *int      `json:"height"`
	Kind      MediaKind `json:"kind"`
	CreatedAt string    `json:"createdAt"`
}

// MediaRow is an asset joined with its blob. ID is the app-facing asset id;
// BlobID is the content hash used for storage and dedupe. Referenced mirrors
// the lifecycle invariant: an asset is live only while at least one reference
// points at it.
type MediaRow struct {
	ID             string     `json:"id"`
	BlobID         string     `json:"blobId"`
	OriginalName   string     `json:"originalName"`
	Mime           string     `json:"mime"`
	Ext            string     `json:"ext"`
	Size           int64      `json:"size"`
	Width          *int       `json:"width"`
	Height         *int       `json:"height"`
	Kind           MediaKind  `json:"kind"`
	Visibility     Visibility `json:"visibility"`
	CreatedAt      string     `json:"createdAt"`
	Referenced     bool       `json:"referenced"`
	ReferencedAt   *string    `json:"referencedAt"`
	UnreferencedAt *string    `json:"unreferencedAt"`
}

type NewBlob struct {
	ID     string
	Mime   string
	Ext    string
	Size   int64
	Width  *int
	Height *int
	Kind   MediaKind
}

type NewAsset struct {
	ID           string
	BlobID       string
	OriginalName string
	Visibility   Visibility
}

type VariantRow struct {
	BlobID    string
	Variant   string
	Format    string
	Width     int
	Height    int
	Size      int64
	CreatedAt string
}

// Reference is an app-owned key pointing at an asset. Payload is opaque to
// the media service; the consuming app owns its shape.
type Reference struct {
	Namespace string          `json:"namespace"`
	Key       string          `json:"key"`
	AssetID   string          `json:"assetId"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt string          `json:"createdAt"`
	UpdatedAt string          `json:"updatedAt"`
}

type NewReference struct {
	Namespace string
	Key       string
	AssetID   string
	Payload   []byte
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
	VariantRelPath(hash, variant, format string) (string, error)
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
}

const schema = `
CREATE TABLE IF NOT EXISTS blobs (
  id TEXT PRIMARY KEY,
  mime TEXT NOT NULL,
  ext TEXT NOT NULL,
  size INTEGER NOT NULL,
  width INTEGER,
  height INTEGER,
  kind TEXT NOT NULL CHECK (kind IN ('image','video','audio','document')),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS assets (
  id TEXT PRIMARY KEY,
  blob_id TEXT NOT NULL REFERENCES blobs(id) ON DELETE RESTRICT,
  original_name TEXT NOT NULL,
  visibility TEXT NOT NULL DEFAULT 'public' CHECK (visibility IN ('public','private')),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  referenced_at TEXT,
  unreferenced_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_assets_blob ON assets(blob_id);
CREATE INDEX IF NOT EXISTS idx_assets_created ON assets(created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_assets_unreferenced ON assets(unreferenced_at)
  WHERE referenced_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS asset_refs (
  namespace TEXT NOT NULL,
  ref_key TEXT NOT NULL,
  asset_id TEXT NOT NULL REFERENCES assets(id) ON DELETE RESTRICT,
  payload TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (namespace, ref_key)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_asset_refs_asset ON asset_refs(asset_id);
CREATE TABLE IF NOT EXISTS variants (
  blob_id TEXT NOT NULL REFERENCES blobs(id) ON DELETE CASCADE,
  variant TEXT NOT NULL,
  format TEXT NOT NULL,
  width INTEGER NOT NULL,
  height INTEGER NOT NULL,
  size INTEGER NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (blob_id, variant, format)
) STRICT;
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS upload_grants (
  jti TEXT PRIMARY KEY,
  upload_id TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS file_deletions (
  path TEXT PRIMARY KEY,
  blob_id TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('original','variant')),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  last_error TEXT
) STRICT;
CREATE INDEX IF NOT EXISTS idx_file_deletions_due ON file_deletions(next_attempt_at);
`

type Store struct {
	db      *sql.DB
	planner DeletionPlanner
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + dbPath
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	db, err := sql.Open("sqlite", dsn+separator+"_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"journal_mode = WAL",
		"synchronous = NORMAL",
		"foreign_keys = ON",
		"busy_timeout = 5000",
	} {
		if _, err := db.Exec("PRAGMA " + pragma); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// SetDeletionPlanner wires the file layout used by purge transactions. It is
// set once at startup, before any request can purge an asset.
func (s *Store) SetDeletionPlanner(planner DeletionPlanner) {
	s.planner = planner
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) bool {
	var one int
	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one) == nil
}

// withTx runs a write transaction. The connection uses _txlock=immediate, so
// read-then-write flows take the write lock before the first read.
func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

const mediaColumns = `a.id, a.blob_id, a.original_name, b.mime, b.ext, b.size,
	b.width, b.height, b.kind, a.visibility, a.created_at, a.referenced_at, a.unreferenced_at`
const mediaFrom = `assets a JOIN blobs b ON b.id = a.blob_id`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMedia(row rowScanner) (*MediaRow, error) {
	var (
		media          MediaRow
		width          sql.NullInt64
		height         sql.NullInt64
		referencedAt   sql.NullString
		unreferencedAt sql.NullString
	)
	if err := row.Scan(
		&media.ID, &media.BlobID, &media.OriginalName, &media.Mime, &media.Ext,
		&media.Size, &width, &height, &media.Kind, &media.Visibility,
		&media.CreatedAt, &referencedAt, &unreferencedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if width.Valid {
		v := int(width.Int64)
		media.Width = &v
	}
	if height.Valid {
		v := int(height.Int64)
		media.Height = &v
	}
	if referencedAt.Valid {
		v := referencedAt.String
		media.ReferencedAt = &v
	}
	if unreferencedAt.Valid {
		v := unreferencedAt.String
		media.UnreferencedAt = &v
	}
	// The lifecycle maintains this invariant: a referenced asset has a NULL
	// unreferenced_at; an unreferenced asset has a timestamp.
	media.Referenced = !unreferencedAt.Valid
	return &media, nil
}

func scanBlob(row rowScanner) (*BlobRow, error) {
	var (
		blob   BlobRow
		width  sql.NullInt64
		height sql.NullInt64
	)
	if err := row.Scan(
		&blob.ID, &blob.Mime, &blob.Ext, &blob.Size, &width, &height,
		&blob.Kind, &blob.CreatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if width.Valid {
		v := int(width.Int64)
		blob.Width = &v
	}
	if height.Valid {
		v := int(height.Int64)
		blob.Height = &v
	}
	return &blob, nil
}

// InsertBlob records immutable content metadata. Identical bytes are
// idempotent: an existing blob row is returned unchanged.
func (s *Store) InsertBlob(ctx context.Context, blob NewBlob) (*BlobRow, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO blobs (id, mime, ext, size, width, height, kind)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO NOTHING`,
		blob.ID, blob.Mime, blob.Ext, blob.Size, blob.Width, blob.Height, blob.Kind,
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
	return scanBlob(
		s.db.QueryRowContext(ctx, `SELECT id, mime, ext, size, width, height, kind, created_at FROM blobs WHERE id = ?`, id),
	)
}

// InsertAsset records one logical instance of a blob. Every upload creates a
// new asset, even when the bytes already exist. New assets are unreferenced
// until an app creates an asset_refs row.
func (s *Store) InsertAsset(ctx context.Context, asset NewAsset) (*MediaRow, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO assets (id, blob_id, original_name, visibility)
		 VALUES (?, ?, ?, ?)`,
		asset.ID, asset.BlobID, asset.OriginalName, asset.Visibility,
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

// IngestAsset inserts blob metadata and the asset in one transaction. A
// failure cannot leave a blob row without its asset.
func (s *Store) IngestAsset(ctx context.Context, blob NewBlob, asset NewAsset) (*MediaRow, error) {
	return s.IngestAssetWithVariant(ctx, blob, asset, nil)
}

// IngestAssetWithVariant also records one derivative in the same transaction.
// Video ingest uses it for the poster generated from the uploaded bytes, so a
// failed metadata commit cannot leave a poster file without its row (or a row
// without its asset).
func (s *Store) IngestAssetWithVariant(
	ctx context.Context,
	blob NewBlob,
	asset NewAsset,
	variant *VariantRow,
) (*MediaRow, error) {
	var row *MediaRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO blobs (id, mime, ext, size, width, height, kind)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO NOTHING`,
			blob.ID, blob.Mime, blob.Ext, blob.Size, blob.Width, blob.Height, blob.Kind,
		)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO assets (id, blob_id, original_name, visibility)
			 VALUES (?, ?, ?, ?)`,
			asset.ID, asset.BlobID, asset.OriginalName, asset.Visibility,
		)
		if err != nil {
			return err
		}
		if variant != nil {
			_, err = tx.ExecContext(ctx,
				`INSERT INTO variants (blob_id, variant, format, width, height, size)
				 VALUES (?, ?, ?, ?, ?, ?)
				 ON CONFLICT(blob_id, variant, format) DO UPDATE SET
				   width = excluded.width, height = excluded.height, size = excluded.size`,
				variant.BlobID, variant.Variant, variant.Format,
				variant.Width, variant.Height, variant.Size,
			)
			if err != nil {
				return err
			}
		}
		row, err = getMediaTx(ctx, tx, asset.ID)
		return err
	})
	return row, err
}

func (s *Store) GetMedia(ctx context.Context, id string) (*MediaRow, error) {
	return scanMedia(
		s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = ?`, id),
	)
}

func getMediaTx(ctx context.Context, tx *sql.Tx, id string) (*MediaRow, error) {
	return scanMedia(
		tx.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = ?`, id),
	)
}

// GetReferencedMedia returns an asset only while at least one app reference
// keeps it live. Reference removal replaces soft-delete as the logical delete.
func (s *Store) GetReferencedMedia(ctx context.Context, id string) (*MediaRow, error) {
	return scanMedia(
		s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+`
		 WHERE a.id = ? AND a.unreferenced_at IS NULL
		   AND EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)`, id),
	)
}

func (s *Store) ListMedia(ctx context.Context, options ListOptions) ([]MediaRow, error) {
	query := `SELECT ` + mediaColumns + ` FROM ` + mediaFrom + `
		WHERE a.unreferenced_at IS NULL
		  AND EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)`
	args := []any{}
	if options.Kind != "" {
		query += " AND b.kind = ?"
		args = append(args, options.Kind)
	}
	if options.Visibility != "" {
		query += " AND a.visibility = ?"
		args = append(args, options.Visibility)
	}
	query += " ORDER BY a.created_at DESC, a.id DESC LIMIT ? OFFSET ?"
	args = append(args, options.Limit, options.Offset)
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

// ListReferencedAssets is the diagnostic set: assets that must have an
// original file on disk.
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

func (s *Store) GetVariant(ctx context.Context, blobID, variant, format string) (*VariantRow, error) {
	var row VariantRow
	err := s.db.QueryRowContext(ctx,
		`SELECT blob_id, variant, format, width, height, size, created_at
		 FROM variants WHERE blob_id = ? AND variant = ? AND format = ?`,
		blobID, variant, format,
	).Scan(&row.BlobID, &row.Variant, &row.Format, &row.Width, &row.Height, &row.Size, &row.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (s *Store) UpsertVariant(ctx context.Context, row VariantRow) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO variants (blob_id, variant, format, width, height, size)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(blob_id, variant, format) DO UPDATE SET
		   width = excluded.width, height = excluded.height, size = excluded.size`,
		row.BlobID, row.Variant, row.Format, row.Width, row.Height, row.Size,
	)
	return err
}

func (s *Store) ListVariants(ctx context.Context, blobID string) ([]VariantRow, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT blob_id, variant, format, width, height, size, created_at FROM variants WHERE blob_id = ?",
		blobID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []VariantRow{}
	for rows.Next() {
		var row VariantRow
		if err := rows.Scan(&row.BlobID, &row.Variant, &row.Format, &row.Width, &row.Height, &row.Size, &row.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, row)
	}
	return items, rows.Err()
}

func listVariantsTx(ctx context.Context, tx *sql.Tx, blobID string) ([]VariantRow, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT blob_id, variant, format, width, height, size, created_at FROM variants WHERE blob_id = ?",
		blobID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []VariantRow{}
	for rows.Next() {
		var row VariantRow
		if err := rows.Scan(&row.BlobID, &row.Variant, &row.Format, &row.Width, &row.Height, &row.Size, &row.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, row)
	}
	return items, rows.Err()
}

func (s *Store) UsageBytes(ctx context.Context) (int64, error) {
	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size), 0) FROM blobs").Scan(&total); err != nil {
		return 0, err
	}
	var variants int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size), 0) FROM variants").Scan(&variants); err != nil {
		return 0, err
	}
	return total + variants, nil
}

func (s *Store) CountMedia(ctx context.Context) (media, variants int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets").Scan(&media); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM variants").Scan(&variants)
	return media, variants, err
}

// CountReferencedAssets is the gauge the admin UI calls "media".
func (s *Store) CountReferencedAssets(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM assets a
		 WHERE a.unreferenced_at IS NULL
		   AND EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)`,
	).Scan(&count)
	return count, err
}

func (s *Store) ClaimUploadGrant(ctx context.Context, jti, uploadID string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		"INSERT INTO upload_grants (jti, upload_id) VALUES (?, ?) ON CONFLICT(jti) DO NOTHING",
		jti, uploadID,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) GetUploadGrant(ctx context.Context, jti string) (string, bool, error) {
	var uploadID string
	err := s.db.QueryRowContext(ctx, "SELECT upload_id FROM upload_grants WHERE jti = ?", jti).Scan(&uploadID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return uploadID, err == nil, err
}

// ListOrphanedBlobsOlderThan returns blobs with no asset rows. The age filter
// is the shared upload grace period, independent of asset retention.
func (s *Store) ListOrphanedBlobsOlderThan(ctx context.Context, grace time.Duration) ([]BlobRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT b.id, b.mime, b.ext, b.size, b.width, b.height, b.kind, b.created_at
		 FROM blobs b
		 WHERE NOT EXISTS (SELECT 1 FROM assets a WHERE a.blob_id = b.id)
		   AND b.created_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)`,
		"-"+secondsString(grace),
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

func (s *Store) CleanupUploadGrants(ctx context.Context, seconds int) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM upload_grants WHERE created_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)",
		"-"+strconv.Itoa(seconds)+" seconds",
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) GetSetting(ctx context.Context, key string) (*string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = ?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
		   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		key, value,
	)
	return err
}

// SetSettings writes several settings in one transaction so a mid-loop
// failure cannot leave a partially applied policy.
func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for key, value := range values {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
			   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
			key, value,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func secondsString(duration time.Duration) string {
	return fmt.Sprintf("%d seconds", int64(duration.Seconds()))
}

// BackdateAssetUnreferenced moves an asset's unreferenced timestamp. It exists
// so retention tests can simulate elapsed time without sleeping; request
// handlers never call it.
func (s *Store) BackdateAssetUnreferenced(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE assets SET unreferenced_at = ? WHERE id = ?",
		at.UTC().Format("2006-01-02T15:04:05.000Z"), id,
	)
	return err
}

// BackdateBlobCreated moves a blob's creation timestamp for orphan-grace
// tests. Request handlers never call it.
func (s *Store) BackdateBlobCreated(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE blobs SET created_at = ? WHERE id = ?",
		at.UTC().Format("2006-01-02T15:04:05.000Z"), id,
	)
	return err
}
