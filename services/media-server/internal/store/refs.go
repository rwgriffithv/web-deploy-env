package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

var (
	ErrAssetNotFound    = errors.New("asset not found")
	ErrAssetReferenced  = errors.New("asset referenced")
	ErrReferenceMissing = errors.New("reference not found")
)

type queryContext interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

var referenceColumns = `r.namespace, r.ref_key, r.asset_id, r.payload::text, ` +
	tsCol("r.created_at") + `, ` + tsCol("r.updated_at")

func scanReference(row rowScanner) (*Reference, error) {
	var ref Reference
	var payload string
	if err := row.Scan(&ref.Namespace, &ref.Key, &ref.AssetID, &payload, &ref.CreatedAt, &ref.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if payload == "" {
		payload = "{}"
	}
	ref.Payload = json.RawMessage(payload)
	ref.Tags = []ReferenceTag{}
	return &ref, nil
}

func getReferenceTx(ctx context.Context, tx *sql.Tx, namespace, key string) (*Reference, error) {
	return scanReference(tx.QueryRowContext(ctx,
		`SELECT `+referenceColumns+`
		 FROM asset_refs r WHERE r.namespace = $1 AND r.ref_key = $2`,
		namespace, key,
	))
}

// lockReferenceTx serializes tag-set replacement, moves, and deletes on one
// reference row. Missing references are not locked.
func lockReferenceTx(ctx context.Context, tx *sql.Tx, namespace, key string) error {
	var one int
	err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM asset_refs WHERE namespace = $1 AND ref_key = $2 FOR UPDATE`,
		namespace, key,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// loadReferenceTags loads memberships for the given references in one query
// and returns a non-nil empty slice for every requested key.
func loadReferenceTags(
	ctx context.Context,
	q queryContext,
	namespace string,
	keys []string,
) (map[string][]ReferenceTag, error) {
	out := make(map[string][]ReferenceTag, len(keys))
	for _, key := range keys {
		out[key] = []ReferenceTag{}
	}
	if len(keys) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(keys)+1)
	args = append(args, namespace)
	for _, key := range keys {
		args = append(args, key)
	}
	rows, err := q.QueryContext(ctx,
		`SELECT rt.ref_key, t.id, t.name
		 FROM reference_tags rt
		 JOIN tags t ON t.id = rt.tag_id AND t.namespace = rt.namespace
		 WHERE rt.namespace = $1 AND rt.ref_key IN (`+placeholders(2, len(keys))+`)
		 ORDER BY rt.ref_key ASC, t.normalized_name ASC, t.id ASC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key string
		var tag ReferenceTag
		if err := rows.Scan(&key, &tag.ID, &tag.Name); err != nil {
			return nil, err
		}
		out[key] = append(out[key], tag)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func attachReferenceTags(ctx context.Context, q queryContext, namespace string, ref *Reference) error {
	if ref == nil {
		return nil
	}
	tags, err := loadReferenceTags(ctx, q, namespace, []string{ref.Key})
	if err != nil {
		return err
	}
	ref.Tags = tags[ref.Key]
	return nil
}

// GetReference returns a reference and its live asset. A reference whose
// asset is no longer live is treated as missing.
func (s *Store) GetReference(ctx context.Context, namespace, key string) (*Reference, *MediaRow, error) {
	ref, err := scanReference(s.db.QueryRowContext(ctx,
		`SELECT `+referenceColumns+`
		 FROM asset_refs r
		 JOIN assets a ON a.id = r.asset_id
		 WHERE r.namespace = $1 AND r.ref_key = $2
		   AND a.unreferenced_at IS NULL
		   AND EXISTS (SELECT 1 FROM asset_refs x WHERE x.asset_id = a.id)`,
		namespace, key,
	))
	if err != nil || ref == nil {
		return ref, nil, err
	}
	if err := attachReferenceTags(ctx, s.db, namespace, ref); err != nil {
		return nil, nil, err
	}
	asset, err := s.GetReferencedMedia(ctx, ref.AssetID)
	if err != nil {
		return nil, nil, err
	}
	if asset == nil {
		return nil, nil, nil
	}
	return ref, asset, nil
}

func normalizeReferenceTagIDs(tagIDs []string) ([]string, error) {
	distinct := make([]string, 0, len(tagIDs))
	seen := make(map[string]struct{}, len(tagIDs))
	for _, id := range tagIDs {
		if !IsValidTagID(id) {
			return nil, ErrInvalidTagID
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		distinct = append(distinct, id)
	}
	if len(distinct) > MaxReferenceTags {
		return nil, ErrTooManyTags
	}
	return distinct, nil
}

func validateReferenceTagIDsExistTx(
	ctx context.Context,
	tx *sql.Tx,
	namespace string,
	distinct []string,
) error {
	if len(distinct) == 0 {
		return nil
	}
	args := make([]any, 0, len(distinct)+1)
	args = append(args, namespace)
	for _, id := range distinct {
		args = append(args, id)
	}
	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tags WHERE namespace = $1 AND id IN (`+placeholders(2, len(distinct))+`)`,
		args...,
	).Scan(&count); err != nil {
		return err
	}
	if count != len(distinct) {
		return ErrInvalidTagID
	}
	return nil
}

func resolveReferenceTagIDsTx(
	ctx context.Context,
	tx *sql.Tx,
	namespace string,
	tagIDs []string,
) ([]string, error) {
	distinct, err := normalizeReferenceTagIDs(tagIDs)
	if err != nil {
		return nil, err
	}
	if err := validateReferenceTagIDsExistTx(ctx, tx, namespace, distinct); err != nil {
		return nil, err
	}
	return distinct, nil
}

func replaceReferenceTagsTx(
	ctx context.Context,
	tx *sql.Tx,
	namespace, key string,
	desired []string,
) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT tag_id FROM reference_tags WHERE namespace = $1 AND ref_key = $2`,
		namespace, key,
	)
	if err != nil {
		return err
	}
	existing := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		existing = append(existing, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	existingSet := make(map[string]struct{}, len(existing))
	for _, id := range existing {
		existingSet[id] = struct{}{}
	}
	desiredSet := make(map[string]struct{}, len(desired))
	toAdd := make([]string, 0, len(desired))
	for _, id := range desired {
		desiredSet[id] = struct{}{}
		if _, exists := existingSet[id]; !exists {
			toAdd = append(toAdd, id)
		}
	}
	toRemove := make([]string, 0, len(existing))
	for _, id := range existing {
		if _, keep := desiredSet[id]; !keep {
			toRemove = append(toRemove, id)
		}
	}
	if len(toRemove) > 0 {
		args := make([]any, 0, len(toRemove)+2)
		args = append(args, namespace, key)
		for _, id := range toRemove {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM reference_tags
			 WHERE namespace = $1 AND ref_key = $2 AND tag_id IN (`+placeholders(3, len(toRemove))+`)`,
			args...,
		); err != nil {
			return err
		}
	}
	for _, id := range toAdd {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO reference_tags (namespace, ref_key, tag_id) VALUES ($1, $2, $3)`,
			namespace, key, id,
		); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceReferenceTags replaces one existing reference's tag set atomically
// without changing the reference, asset, payload, or liveness timestamps.
func (s *Store) ReplaceReferenceTags(
	ctx context.Context,
	namespace, key string,
	tagIDs []string,
) (*Reference, *MediaRow, error) {
	var ref *Reference
	var asset *MediaRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockReferenceTx(ctx, tx, namespace, key); err != nil {
			return err
		}
		existing, err := getReferenceTx(ctx, tx, namespace, key)
		if err != nil {
			return err
		}
		if existing == nil {
			return ErrReferenceMissing
		}
		desired, err := resolveReferenceTagIDsTx(ctx, tx, namespace, tagIDs)
		if err != nil {
			return err
		}
		if err := replaceReferenceTagsTx(ctx, tx, namespace, key, desired); err != nil {
			return err
		}
		ref, err = getReferenceTx(ctx, tx, namespace, key)
		if err != nil {
			return err
		}
		if ref == nil {
			return ErrReferenceMissing
		}
		if err := attachReferenceTags(ctx, tx, namespace, ref); err != nil {
			return err
		}
		asset, err = getMediaTx(ctx, tx, ref.AssetID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return ref, asset, nil
}

// PutReference atomically creates or moves a reference.
func (s *Store) PutReference(ctx context.Context, value NewReference) (*Reference, *MediaRow, error) {
	payload := string(value.Payload)
	if payload == "" {
		payload = "{}"
	}
	var ref *Reference
	var asset *MediaRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		target, err := getMediaTx(ctx, tx, value.AssetID)
		if err != nil {
			return err
		}
		if target == nil {
			return ErrAssetNotFound
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, ContentLockKey(target.BlobID)); err != nil {
			return err
		}
		if err := lockReferenceTx(ctx, tx, value.Namespace, value.Key); err != nil {
			return err
		}
		old, err := getReferenceTx(ctx, tx, value.Namespace, value.Key)
		if err != nil {
			return err
		}
		var desired []string
		replaceTags := value.TagIDs != nil
		if replaceTags {
			desired, err = resolveReferenceTagIDsTx(ctx, tx, value.Namespace, value.TagIDs)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO asset_refs (namespace, ref_key, asset_id, payload)
			 VALUES ($1, $2, $3, $4::jsonb)
			 ON CONFLICT(namespace, ref_key) DO UPDATE SET
			   asset_id = excluded.asset_id,
			   payload = excluded.payload,
			   updated_at = now()`,
			value.Namespace, value.Key, value.AssetID, payload,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE assets
			 SET referenced_at = COALESCE(referenced_at, now()),
			     unreferenced_at = NULL
			 WHERE id = $1`,
			value.AssetID,
		); err != nil {
			return err
		}
		if old != nil && old.AssetID != value.AssetID {
			if _, err := tx.ExecContext(ctx,
				`UPDATE assets
				 SET unreferenced_at = now()
				 WHERE id = $1
				   AND NOT EXISTS (SELECT 1 FROM asset_refs WHERE asset_id = $1)`,
				old.AssetID,
			); err != nil {
				return err
			}
		}
		if replaceTags {
			if err := replaceReferenceTagsTx(ctx, tx, value.Namespace, value.Key, desired); err != nil {
				return err
			}
		}
		ref, err = getReferenceTx(ctx, tx, value.Namespace, value.Key)
		if err != nil {
			return err
		}
		if err := attachReferenceTags(ctx, tx, value.Namespace, ref); err != nil {
			return err
		}
		asset, err = getMediaTx(ctx, tx, value.AssetID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return ref, asset, nil
}

// DeleteReference removes a reference and unreferences its asset when no other
// reference uses it. It is idempotent. Reference tag memberships cascade.
func (s *Store) DeleteReference(ctx context.Context, namespace, key string) (bool, error) {
	var removed bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockReferenceTx(ctx, tx, namespace, key); err != nil {
			return err
		}
		old, err := getReferenceTx(ctx, tx, namespace, key)
		if err != nil {
			return err
		}
		if old == nil {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM asset_refs WHERE namespace = $1 AND ref_key = $2",
			namespace, key,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE assets
			 SET unreferenced_at = now()
			 WHERE id = $1
			   AND NOT EXISTS (SELECT 1 FROM asset_refs WHERE asset_id = $1)`,
			old.AssetID,
		); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

func referencedCountTx(ctx context.Context, tx *sql.Tx, assetID string) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM asset_refs WHERE asset_id = $1", assetID,
	).Scan(&count)
	return count, err
}

func (s *Store) CountReferences(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM asset_refs").Scan(&count)
	return count, err
}

// AssetHasReference reports whether a live asset has a reference in namespace
// whose key starts with prefix. Prefix matching uses left(..., length), so
// wildcard characters in a key are literal.
func (s *Store) AssetHasReference(ctx context.Context, assetID, namespace, prefix string) (bool, error) {
	query := `SELECT EXISTS(
		SELECT 1 FROM asset_refs r
		JOIN assets a ON a.id = r.asset_id
		WHERE r.asset_id = $1 AND r.namespace = $2 AND a.unreferenced_at IS NULL`
	args := []any{assetID, namespace}
	if prefix != "" {
		query += ` AND left(r.ref_key, $3) = $4`
		args = append(args, len(prefix), prefix)
	}
	query += `)`
	var exists bool
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

// ReferenceAsset is one reference and its live asset, matching the management
// API's {ref, asset} item shape.
type ReferenceAsset struct {
	Ref   *Reference `json:"ref"`
	Asset *MediaRow  `json:"asset"`
}

func referenceFilter(options ReferenceListOptions) (string, []any) {
	query := ` WHERE r.namespace = $1 AND a.unreferenced_at IS NULL
		AND EXISTS (SELECT 1 FROM asset_refs x WHERE x.asset_id = a.id)`
	args := []any{options.Namespace}
	if options.Prefix != "" {
		args = append(args, len(options.Prefix))
		query += ` AND left(r.ref_key, $` + itoa(len(args)) + `) = $` + itoa(len(args)+1)
		args = append(args, options.Prefix)
	}
	if options.TagID != "" {
		args = append(args, options.TagID)
		query += ` AND EXISTS (
			SELECT 1 FROM reference_tags rt
			WHERE rt.namespace = r.namespace AND rt.ref_key = r.ref_key AND rt.tag_id = $` + itoa(len(args)) + `
		)`
	}
	if options.Query != "" {
		args = append(args, options.Query)
		query += ` AND position($` + itoa(len(args)) + ` in a.search_name) > 0`
	}
	if options.Visibility != "" {
		args = append(args, options.Visibility)
		query += ` AND a.visibility = $` + itoa(len(args))
	}
	if len(options.Kinds) > 0 {
		start := len(args) + 1
		for _, kind := range options.Kinds {
			args = append(args, kind)
		}
		query += ` AND b.kind IN (` + placeholders(start, len(options.Kinds)) + `)`
	}
	return query, args
}

// ListReferences returns references in a namespace ordered by key, with
// validated filters, pagination, and batched tag loading.
func (s *Store) ListReferences(
	ctx context.Context,
	options ReferenceListOptions,
) ([]ReferenceAsset, int, error) {
	filter, args := referenceFilter(options)
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*)
		 FROM asset_refs r
		 JOIN assets a ON a.id = r.asset_id
		 JOIN blobs b ON b.id = a.blob_id`+filter,
		args...,
	).Scan(&total); err != nil {
		return nil, 0, err
	}
	listArgs := make([]any, 0, len(args)+2)
	listArgs = append(listArgs, args...)
	listArgs = append(listArgs, options.Limit, options.Offset)
	query := `SELECT r.namespace, r.ref_key, r.asset_id, r.payload::text, ` +
		tsCol("r.created_at") + `, ` + tsCol("r.updated_at") + `,
		a.id, a.blob_id, a.original_name, b.mime, b.ext, b.size, b.width, b.height, b.duration_ms,
		b.kind, a.visibility, ` + tsCol("a.created_at") + `, ` + tsNullCol("a.referenced_at") + `, ` + tsNullCol("a.unreferenced_at") + `
		FROM asset_refs r
		JOIN assets a ON a.id = r.asset_id
		JOIN blobs b ON b.id = a.blob_id` + filter + `
		ORDER BY r.ref_key ASC LIMIT $` + itoa(len(listArgs)-1) + ` OFFSET $` + itoa(len(listArgs))
	rows, err := s.db.QueryContext(ctx, query, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	items := []ReferenceAsset{}
	for rows.Next() {
		item, err := scanReferenceAsset(rows)
		if err != nil {
			_ = rows.Close()
			return nil, 0, err
		}
		items = append(items, *item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, err
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	if len(items) > 0 {
		keys := make([]string, 0, len(items))
		for index := range items {
			keys = append(keys, items[index].Ref.Key)
		}
		tagsByKey, err := loadReferenceTags(ctx, s.db, options.Namespace, keys)
		if err != nil {
			return nil, 0, err
		}
		for index := range items {
			key := items[index].Ref.Key
			items[index].Ref.Tags = tagsByKey[key]
			if items[index].Ref.Tags == nil {
				items[index].Ref.Tags = []ReferenceTag{}
			}
		}
	}
	return items, total, nil
}

func scanReferenceAsset(row rowScanner) (*ReferenceAsset, error) {
	var (
		ref            Reference
		payload        string
		media          MediaRow
		width          sql.NullInt64
		height         sql.NullInt64
		durationMs     sql.NullInt64
		referencedAt   sql.NullString
		unreferencedAt sql.NullString
	)
	if err := row.Scan(
		&ref.Namespace, &ref.Key, &ref.AssetID, &payload, &ref.CreatedAt, &ref.UpdatedAt,
		&media.ID, &media.BlobID, &media.OriginalName, &media.Mime, &media.Ext,
		&media.Size, &width, &height, &durationMs, &media.Kind, &media.Visibility,
		&media.CreatedAt, &referencedAt, &unreferencedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if payload == "" {
		payload = "{}"
	}
	ref.Payload = json.RawMessage(payload)
	ref.Tags = []ReferenceTag{}
	if width.Valid {
		v := int(width.Int64)
		media.Width = &v
	}
	if height.Valid {
		v := int(height.Int64)
		media.Height = &v
	}
	if durationMs.Valid {
		v := durationMs.Int64
		media.DurationMs = &v
	}
	if referencedAt.Valid {
		v := referencedAt.String
		media.ReferencedAt = &v
	}
	if unreferencedAt.Valid {
		v := unreferencedAt.String
		media.UnreferencedAt = &v
	}
	media.Referenced = !unreferencedAt.Valid
	return &ReferenceAsset{Ref: &ref, Asset: &media}, nil
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var digits [20]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		index--
		digits[index] = '-'
	}
	return string(digits[index:])
}

var _ = strings.TrimSpace
