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
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/textnorm"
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
	ID         int64   `json:"id"`
	BlobID     string  `json:"blobId"`
	Variant    string  `json:"variant"`
	Format     string  `json:"format"`
	Role       string  `json:"role"`
	Status     string  `json:"status"`
	Mime       string  `json:"mime"`
	VideoCodec *string `json:"videoCodec"`
	AudioCodec *string `json:"audioCodec"`
	Width      *int    `json:"width"`
	Height     *int    `json:"height"`
	DurationMs *int64  `json:"durationMs"`
	Size       *int64  `json:"size"`
	Attempts   int     `json:"attempts"`
	LastError  *string `json:"lastError"`
	ClaimedAt  *string `json:"claimedAt"`
	ClaimToken *string `json:"claimToken"`
	CreatedAt  string  `json:"createdAt"`
	UpdatedAt  string  `json:"updatedAt"`
}

// NewDerivative is a planned derivative row before insertion.
type NewDerivative struct {
	Variant    string
	Format     string
	Role       string
	Status     string
	Mime       string
	VideoCodec *string
	AudioCodec *string
	Width      *int
	Height     *int
	DurationMs *int64
	Size       *int64
}

// ReferenceTag is the tag shape embedded in reference responses.
type ReferenceTag struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Reference is an app-owned key pointing at an asset. Payload is opaque to
// the media service; the consuming app owns its shape. Tags are namespace-scoped
// definitions attached to the reference key through reference_tags.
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
	// TagIDs nil preserves existing memberships (none for a new reference);
	// a non-nil slice replaces the whole tag set atomically.
	TagIDs []string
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

// ReferenceListOptions are validated filters for listing references.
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
}

const schema = `
CREATE TABLE IF NOT EXISTS blobs (
  id TEXT PRIMARY KEY,
  mime TEXT NOT NULL,
  ext TEXT NOT NULL,
  size INTEGER NOT NULL,
  width INTEGER,
  height INTEGER,
  duration_ms INTEGER,
  kind TEXT NOT NULL CHECK (kind IN ('image','video','audio','document')),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS assets (
  id TEXT PRIMARY KEY,
  blob_id TEXT NOT NULL REFERENCES blobs(id) ON DELETE RESTRICT,
  original_name TEXT NOT NULL,
  search_name TEXT NOT NULL,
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
CREATE TABLE IF NOT EXISTS tags (
  id TEXT PRIMARY KEY CHECK (length(id) = 64 AND id NOT GLOB '*[^0-9a-f]*'),
  namespace TEXT NOT NULL,
  name TEXT NOT NULL,
  normalized_name TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CONSTRAINT uq_tags_namespace_normalized_name UNIQUE (namespace, normalized_name),
  CONSTRAINT uq_tags_id_namespace UNIQUE (id, namespace)
) STRICT;
CREATE TABLE IF NOT EXISTS reference_tags (
  namespace TEXT NOT NULL,
  ref_key TEXT NOT NULL,
  tag_id TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (namespace, ref_key, tag_id),
  CONSTRAINT fk_reference_tags_ref FOREIGN KEY (namespace, ref_key)
    REFERENCES asset_refs(namespace, ref_key) ON DELETE CASCADE,
  CONSTRAINT fk_reference_tags_tag FOREIGN KEY (tag_id, namespace)
    REFERENCES tags(id, namespace) ON DELETE CASCADE
) STRICT;
CREATE INDEX IF NOT EXISTS idx_reference_tags_tag
  ON reference_tags(namespace, tag_id, ref_key);
CREATE TABLE IF NOT EXISTS derivatives (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  blob_id TEXT NOT NULL REFERENCES blobs(id) ON DELETE CASCADE,
  variant TEXT NOT NULL,
  format TEXT NOT NULL,
  role TEXT NOT NULL CHECK (role IN ('image','poster','video','audio')),
  status TEXT NOT NULL CHECK (status IN ('pending','running','ready','failed')),
  mime TEXT NOT NULL,
  video_codec TEXT,
  audio_codec TEXT,
  width INTEGER,
  height INTEGER,
  duration_ms INTEGER,
  size INTEGER,
  attempts INTEGER NOT NULL DEFAULT 0,
  last_error TEXT,
  claimed_at TEXT,
  claim_token TEXT,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  UNIQUE (blob_id, variant, format)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_derivatives_blob ON derivatives(blob_id);
CREATE INDEX IF NOT EXISTS idx_derivatives_jobs ON derivatives(role, status, variant, created_at, id);
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE TABLE IF NOT EXISTS upload_sessions (
  upload_id TEXT PRIMARY KEY,
  grant_jti TEXT UNIQUE,
  principal TEXT NOT NULL,
  declared_bytes INTEGER NOT NULL CHECK (declared_bytes >= 0),
  bytes_received INTEGER NOT NULL DEFAULT 0 CHECK (bytes_received >= 0),
  state TEXT NOT NULL CHECK (state IN ('active','completed','failed','aborted','expired')),
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_upload_sessions_principal_active
  ON upload_sessions(principal, created_at) WHERE state = 'active';
CREATE INDEX IF NOT EXISTS idx_upload_sessions_state_created
  ON upload_sessions(state, created_at);
CREATE INDEX IF NOT EXISTS idx_upload_sessions_state_updated
  ON upload_sessions(state, updated_at);
CREATE TABLE IF NOT EXISTS file_deletions (
  path TEXT PRIMARY KEY,
  blob_id TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('original','derivative')),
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
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o770); err != nil {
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
	b.width, b.height, b.duration_ms, b.kind, a.visibility, a.created_at, a.referenced_at, a.unreferenced_at`
const mediaFrom = `assets a JOIN blobs b ON b.id = a.blob_id`
const blobColumns = `id, mime, ext, size, width, height, duration_ms, kind, created_at`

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
	// The lifecycle maintains this invariant: a referenced asset has a NULL
	// unreferenced_at; an unreferenced asset has a timestamp.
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
	return scanBlob(tx.QueryRowContext(ctx, `SELECT `+blobColumns+` FROM blobs WHERE id = ?`, id))
}

// InsertBlob records immutable content metadata. Identical bytes are
// idempotent: an existing blob row is returned unchanged.
func (s *Store) InsertBlob(ctx context.Context, blob NewBlob) (*BlobRow, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO blobs (id, mime, ext, size, width, height, duration_ms, kind)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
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
	return scanBlob(
		s.db.QueryRowContext(ctx, `SELECT `+blobColumns+` FROM blobs WHERE id = ?`, id),
	)
}

// assetSearchName derives the persisted filename search key from the display
// name. Both asset insert paths use this single helper.
func assetSearchName(originalName string) string {
	return textnorm.FilenameSearchKey(originalName)
}

// InsertAsset records one logical instance of a blob. Every upload creates a
// new asset, even when the bytes already exist. New assets are unreferenced
// until an app creates an asset_refs row.
func (s *Store) InsertAsset(ctx context.Context, asset NewAsset) (*MediaRow, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO assets (id, blob_id, original_name, search_name, visibility)
		 VALUES (?, ?, ?, ?, ?)`,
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
		s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = ?`, id),
	)
}

func getMediaTx(ctx context.Context, tx *sql.Tx, id string) (*MediaRow, error) {
	return scanMedia(
		tx.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = ?`, id),
	)
}

// ListMediaByIDs returns asset rows keyed by id. Missing ids are simply
// omitted. Callers keep requested order for deterministic batch responses.
func (s *Store) ListMediaByIDs(ctx context.Context, ids []string) (map[string]*MediaRow, error) {
	out := map[string]*MediaRow{}
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for index, id := range ids {
		args[index] = id
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id IN (`+placeholders+`)`,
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

// UsageBytes sums original blob sizes and ready derivative bytes.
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

// CountMedia returns the total asset and derivative row counts.
func (s *Store) CountMedia(ctx context.Context) (media, derivatives int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM assets").Scan(&media); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM derivatives").Scan(&derivatives)
	return media, derivatives, err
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

// ListOrphanedBlobsOlderThan returns blobs with no asset rows. The age filter
// is the shared upload grace period, independent of asset retention.
func (s *Store) ListOrphanedBlobsOlderThan(ctx context.Context, grace time.Duration) ([]BlobRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+blobColumns+`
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
