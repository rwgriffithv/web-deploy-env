// Package store owns the media SQLite schema and every query, mapping
// snake_case rows to domain records in one place.
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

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

// MediaRow is an asset/reference joined with its blob. ID is the app-facing
// asset id; BlobID is the content hash used for storage and dedupe.
type MediaRow struct {
	ID           string     `json:"id"`
	BlobID       string     `json:"blobId"`
	OriginalName string     `json:"originalName"`
	Mime         string     `json:"mime"`
	Ext          string     `json:"ext"`
	Size         int64      `json:"size"`
	Width        *int       `json:"width"`
	Height       *int       `json:"height"`
	Kind         MediaKind  `json:"kind"`
	Visibility   Visibility `json:"visibility"`
	CreatedAt    string     `json:"createdAt"`
	DeletedAt    *string    `json:"deletedAt"`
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

type ListOptions struct {
	Limit      int
	Offset     int
	Kind       MediaKind
	Visibility Visibility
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
  deleted_at TEXT
) STRICT;
CREATE INDEX IF NOT EXISTS idx_assets_blob ON assets(blob_id);
CREATE INDEX IF NOT EXISTS idx_assets_created ON assets(created_at DESC, id DESC);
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
`

type Store struct {
	db *sql.DB
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+dbPath)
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

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping() bool {
	var one int
	return s.db.QueryRow("SELECT 1").Scan(&one) == nil
}

const mediaColumns = `a.id, a.blob_id, a.original_name, b.mime, b.ext, b.size,
	b.width, b.height, b.kind, a.visibility, a.created_at, a.deleted_at`
const mediaFrom = `assets a JOIN blobs b ON b.id = a.blob_id`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMedia(row rowScanner) (*MediaRow, error) {
	var (
		media     MediaRow
		width     sql.NullInt64
		height    sql.NullInt64
		deletedAt sql.NullString
	)
	if err := row.Scan(
		&media.ID, &media.BlobID, &media.OriginalName, &media.Mime, &media.Ext,
		&media.Size, &width, &height, &media.Kind, &media.Visibility,
		&media.CreatedAt, &deletedAt,
	); err != nil {
		if err == sql.ErrNoRows {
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
	if deletedAt.Valid {
		v := deletedAt.String
		media.DeletedAt = &v
	}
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
		if err == sql.ErrNoRows {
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
func (s *Store) InsertBlob(blob NewBlob) (*BlobRow, error) {
	_, err := s.db.Exec(
		`INSERT INTO blobs (id, mime, ext, size, width, height, kind)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO NOTHING`,
		blob.ID, blob.Mime, blob.Ext, blob.Size, blob.Width, blob.Height, blob.Kind,
	)
	if err != nil {
		return nil, err
	}
	row, err := s.GetBlob(blob.ID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("failed to read blob row %s", blob.ID)
	}
	return row, nil
}

func (s *Store) GetBlob(id string) (*BlobRow, error) {
	return scanBlob(
		s.db.QueryRow(`SELECT id, mime, ext, size, width, height, kind, created_at FROM blobs WHERE id = ?`, id),
	)
}

// InsertAsset records one logical reference to a blob. Every upload creates a
// new asset, even when the bytes already exist.
func (s *Store) InsertAsset(asset NewAsset) (*MediaRow, error) {
	_, err := s.db.Exec(
		`INSERT INTO assets (id, blob_id, original_name, visibility)
		 VALUES (?, ?, ?, ?)`,
		asset.ID, asset.BlobID, asset.OriginalName, asset.Visibility,
	)
	if err != nil {
		return nil, err
	}
	row, err := s.GetMedia(asset.ID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("failed to read asset row %s", asset.ID)
	}
	return row, nil
}

func (s *Store) GetMedia(id string) (*MediaRow, error) {
	return scanMedia(
		s.db.QueryRow(`SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = ?`, id),
	)
}

func (s *Store) GetActiveMedia(id string) (*MediaRow, error) {
	return scanMedia(
		s.db.QueryRow(`SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = ? AND a.deleted_at IS NULL`, id),
	)
}

func (s *Store) ListMedia(options ListOptions) ([]MediaRow, error) {
	query := `SELECT ` + mediaColumns + ` FROM ` + mediaFrom + ` WHERE a.deleted_at IS NULL`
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
	rows, err := s.db.Query(query, args...)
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

func (s *Store) SoftDelete(id string) (bool, error) {
	result, err := s.db.Exec(
		"UPDATE assets SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ? AND deleted_at IS NULL",
		id,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// DeleteAsset hard-deletes one reference. The blob is untouched.
func (s *Store) DeleteAsset(id string) (bool, error) {
	result, err := s.db.Exec("DELETE FROM assets WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// DeleteBlobIfOrphaned deletes the blob only when no asset references it.
// Variants cascade. Returns true when the blob row was removed.
func (s *Store) DeleteBlobIfOrphaned(id string) (bool, error) {
	result, err := s.db.Exec(
		`DELETE FROM blobs WHERE id = ?
		   AND NOT EXISTS (SELECT 1 FROM assets WHERE blob_id = ?)`,
		id, id,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) GetVariant(blobID, variant, format string) (*VariantRow, error) {
	var row VariantRow
	err := s.db.QueryRow(
		`SELECT blob_id, variant, format, width, height, size, created_at
		 FROM variants WHERE blob_id = ? AND variant = ? AND format = ?`,
		blobID, variant, format,
	).Scan(&row.BlobID, &row.Variant, &row.Format, &row.Width, &row.Height, &row.Size, &row.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &row, err
}

func (s *Store) UpsertVariant(row VariantRow) error {
	_, err := s.db.Exec(
		`INSERT INTO variants (blob_id, variant, format, width, height, size)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(blob_id, variant, format) DO UPDATE SET
		   width = excluded.width, height = excluded.height, size = excluded.size`,
		row.BlobID, row.Variant, row.Format, row.Width, row.Height, row.Size,
	)
	return err
}

func (s *Store) ListVariants(blobID string) ([]VariantRow, error) {
	rows, err := s.db.Query(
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

func (s *Store) UsageBytes() (int64, error) {
	var total int64
	if err := s.db.QueryRow("SELECT COALESCE(SUM(size), 0) FROM blobs").Scan(&total); err != nil {
		return 0, err
	}
	var variants int64
	if err := s.db.QueryRow("SELECT COALESCE(SUM(size), 0) FROM variants").Scan(&variants); err != nil {
		return 0, err
	}
	return total + variants, nil
}

func (s *Store) CountMedia() (media, variants int, err error) {
	if err = s.db.QueryRow("SELECT COUNT(*) FROM assets").Scan(&media); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRow("SELECT COUNT(*) FROM variants").Scan(&variants)
	return media, variants, err
}

func (s *Store) ClaimUploadGrant(jti, uploadID string) (bool, error) {
	result, err := s.db.Exec(
		"INSERT INTO upload_grants (jti, upload_id) VALUES (?, ?) ON CONFLICT(jti) DO NOTHING",
		jti, uploadID,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) GetUploadGrant(jti string) (string, bool, error) {
	var uploadID string
	err := s.db.QueryRow("SELECT upload_id FROM upload_grants WHERE jti = ?", jti).Scan(&uploadID)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return uploadID, err == nil, err
}

func (s *Store) ListDeletedMediaOlderThan(days int) ([]MediaRow, error) {
	rows, err := s.db.Query(
		`SELECT `+mediaColumns+` FROM `+mediaFrom+`
		 WHERE a.deleted_at IS NOT NULL
		   AND a.deleted_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)`,
		"-"+strconv.Itoa(days)+" days",
	)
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

// ListOrphanedBlobsOlderThan returns blobs with no asset rows. The age filter
// gives an upload a grace period between blob insertion and asset insertion.
func (s *Store) ListOrphanedBlobsOlderThan(days int) ([]BlobRow, error) {
	rows, err := s.db.Query(
		`SELECT b.id, b.mime, b.ext, b.size, b.width, b.height, b.kind, b.created_at
		 FROM blobs b
		 WHERE NOT EXISTS (SELECT 1 FROM assets a WHERE a.blob_id = b.id)
		   AND b.created_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)`,
		"-"+strconv.Itoa(days)+" days",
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

func (s *Store) CleanupUploadGrants(days int) (int64, error) {
	result, err := s.db.Exec(
		"DELETE FROM upload_grants WHERE created_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)",
		"-"+strconv.Itoa(days)+" days",
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) GetSetting(key string) *string {
	var value string
	if err := s.db.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&value); err != nil {
		return nil
	}
	return &value
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value,
		   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		key, value,
	)
	return err
}
