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

type MediaRow struct {
	ID           string     `json:"id"`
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

type NewMedia struct {
	ID           string
	OriginalName string
	Mime         string
	Ext          string
	Size         int64
	Width        *int
	Height       *int
	Kind         MediaKind
	Visibility   Visibility
}

type VariantRow struct {
	MediaID   string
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
CREATE TABLE IF NOT EXISTS media (
  id TEXT PRIMARY KEY,
  original_name TEXT NOT NULL,
  mime TEXT NOT NULL,
  ext TEXT NOT NULL,
  size INTEGER NOT NULL,
  width INTEGER,
  height INTEGER,
  kind TEXT NOT NULL CHECK (kind IN ('image','video','audio','document')),
  visibility TEXT NOT NULL DEFAULT 'public' CHECK (visibility IN ('public','private')),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  deleted_at TEXT
) STRICT;
CREATE TABLE IF NOT EXISTS variants (
  media_id TEXT NOT NULL REFERENCES media(id) ON DELETE CASCADE,
  variant TEXT NOT NULL,
  format TEXT NOT NULL,
  width INTEGER NOT NULL,
  height INTEGER NOT NULL,
  size INTEGER NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (media_id, variant, format)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_media_created ON media(created_at DESC, id DESC);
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

const mediaColumns = `id, original_name, mime, ext, size, width, height, kind,
	visibility, created_at, deleted_at`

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
		&media.ID, &media.OriginalName, &media.Mime, &media.Ext, &media.Size,
		&width, &height, &media.Kind, &media.Visibility, &media.CreatedAt, &deletedAt,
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

func (s *Store) InsertMedia(media NewMedia) (*MediaRow, error) {
	_, err := s.db.Exec(
		`INSERT INTO media (id, original_name, mime, ext, size, width, height, kind, visibility)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO NOTHING`,
		media.ID, media.OriginalName, media.Mime, media.Ext, media.Size,
		media.Width, media.Height, media.Kind, media.Visibility,
	)
	if err != nil {
		return nil, err
	}
	row, err := s.GetMedia(media.ID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("failed to read media row %s", media.ID)
	}
	return row, nil
}

func (s *Store) GetMedia(id string) (*MediaRow, error) {
	return scanMedia(s.db.QueryRow(`SELECT `+mediaColumns+` FROM media WHERE id = ?`, id))
}

func (s *Store) GetActiveMedia(id string) (*MediaRow, error) {
	return scanMedia(
		s.db.QueryRow(`SELECT `+mediaColumns+` FROM media WHERE id = ? AND deleted_at IS NULL`, id),
	)
}

func (s *Store) ListMedia(options ListOptions) ([]MediaRow, error) {
	query := `SELECT ` + mediaColumns + ` FROM media WHERE deleted_at IS NULL`
	args := []any{}
	if options.Kind != "" {
		query += " AND kind = ?"
		args = append(args, options.Kind)
	}
	if options.Visibility != "" {
		query += " AND visibility = ?"
		args = append(args, options.Visibility)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?"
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

// ReviveMedia restores a soft-deleted row. Visibility is monotonic upward:
// public stays public, and a public request promotes a private row.
func (s *Store) ReviveMedia(id string, visibility Visibility) (*MediaRow, error) {
	_, err := s.db.Exec(
		`UPDATE media SET deleted_at = NULL,
		   visibility = CASE WHEN visibility = 'public' OR ? = 'public'
		     THEN 'public' ELSE 'private' END
		 WHERE id = ?`,
		visibility, id,
	)
	if err != nil {
		return nil, err
	}
	return s.GetMedia(id)
}

func (s *Store) SoftDelete(id string) (bool, error) {
	result, err := s.db.Exec(
		"UPDATE media SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id = ? AND deleted_at IS NULL",
		id,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) DeleteMedia(id string) error {
	_, err := s.db.Exec("DELETE FROM media WHERE id = ?", id)
	return err
}

func (s *Store) GetVariant(mediaID, variant, format string) (*VariantRow, error) {
	var row VariantRow
	err := s.db.QueryRow(
		`SELECT media_id, variant, format, width, height, size, created_at
		 FROM variants WHERE media_id = ? AND variant = ? AND format = ?`,
		mediaID, variant, format,
	).Scan(&row.MediaID, &row.Variant, &row.Format, &row.Width, &row.Height, &row.Size, &row.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &row, err
}

func (s *Store) UpsertVariant(row VariantRow) error {
	_, err := s.db.Exec(
		`INSERT INTO variants (media_id, variant, format, width, height, size)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(media_id, variant, format) DO UPDATE SET
		   width = excluded.width, height = excluded.height, size = excluded.size`,
		row.MediaID, row.Variant, row.Format, row.Width, row.Height, row.Size,
	)
	return err
}

func (s *Store) DeleteVariants(mediaID string) ([]VariantRow, error) {
	rows, err := s.db.Query(
		"SELECT media_id, variant, format, width, height, size, created_at FROM variants WHERE media_id = ?",
		mediaID,
	)
	if err != nil {
		return nil, err
	}
	items := []VariantRow{}
	for rows.Next() {
		var row VariantRow
		if err := rows.Scan(&row.MediaID, &row.Variant, &row.Format, &row.Width, &row.Height, &row.Size, &row.CreatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		items = append(items, row)
	}
	_ = rows.Close()
	if _, err := s.db.Exec("DELETE FROM variants WHERE media_id = ?", mediaID); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Store) UsageBytes() (int64, error) {
	var total int64
	if err := s.db.QueryRow("SELECT COALESCE(SUM(size), 0) FROM media").Scan(&total); err != nil {
		return 0, err
	}
	var variants int64
	if err := s.db.QueryRow("SELECT COALESCE(SUM(size), 0) FROM variants").Scan(&variants); err != nil {
		return 0, err
	}
	return total + variants, nil
}

func (s *Store) CountMedia() (media, variants int, err error) {
	if err = s.db.QueryRow("SELECT COUNT(*) FROM media").Scan(&media); err != nil {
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
		`SELECT `+mediaColumns+` FROM media WHERE deleted_at IS NOT NULL
		 AND deleted_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)`,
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
