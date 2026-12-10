package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

var (
	ErrAssetNotFound    = errors.New("asset not found")
	ErrAssetReferenced  = errors.New("asset referenced")
	ErrReferenceMissing = errors.New("reference not found")
)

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
	return &ref, nil
}

func getReferenceTx(ctx context.Context, tx *sql.Tx, namespace, key string) (*Reference, error) {
	return scanReference(tx.QueryRowContext(ctx,
		`SELECT namespace, ref_key, asset_id, payload, created_at, updated_at
		 FROM asset_refs WHERE namespace = ? AND ref_key = ?`,
		namespace, key,
	))
}

// GetReference returns a reference and its live asset. A reference whose
// asset is no longer live is treated as missing.
func (s *Store) GetReference(ctx context.Context, namespace, key string) (*Reference, *MediaRow, error) {
	ref, err := scanReference(s.db.QueryRowContext(ctx,
		`SELECT r.namespace, r.ref_key, r.asset_id, r.payload, r.created_at, r.updated_at
		 FROM asset_refs r
		 JOIN assets a ON a.id = r.asset_id
		 WHERE r.namespace = ? AND r.ref_key = ?
		   AND a.unreferenced_at IS NULL
		   AND EXISTS (SELECT 1 FROM asset_refs x WHERE x.asset_id = a.id)`,
		namespace, key,
	))
	if err != nil || ref == nil {
		return ref, nil, err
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

// PutReference atomically creates or moves a reference. The target asset may
// currently be unreferenced (an explicit restore), but it must still exist.
// The previous asset becomes unreferenced only when no other reference uses
// it; the reference is never absent mid-replacement.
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
		old, err := getReferenceTx(ctx, tx, value.Namespace, value.Key)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO asset_refs (namespace, ref_key, asset_id, payload)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(namespace, ref_key) DO UPDATE SET
			   asset_id = excluded.asset_id,
			   payload = excluded.payload,
			   updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
			value.Namespace, value.Key, value.AssetID, payload,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE assets
			 SET referenced_at = COALESCE(referenced_at, strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			     unreferenced_at = NULL
			 WHERE id = ?`,
			value.AssetID,
		); err != nil {
			return err
		}
		if old != nil && old.AssetID != value.AssetID {
			if _, err := tx.ExecContext(ctx,
				`UPDATE assets
				 SET unreferenced_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
				 WHERE id = ?
				   AND NOT EXISTS (SELECT 1 FROM asset_refs WHERE asset_id = ?)`,
				old.AssetID, old.AssetID,
			); err != nil {
				return err
			}
		}
		ref, err = getReferenceTx(ctx, tx, value.Namespace, value.Key)
		if err != nil {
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
// reference uses it. It is idempotent.
func (s *Store) DeleteReference(ctx context.Context, namespace, key string) (bool, error) {
	var removed bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		old, err := getReferenceTx(ctx, tx, namespace, key)
		if err != nil {
			return err
		}
		if old == nil {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM asset_refs WHERE namespace = ? AND ref_key = ?",
			namespace, key,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE assets
			 SET unreferenced_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ?
			   AND NOT EXISTS (SELECT 1 FROM asset_refs WHERE asset_id = ?)`,
			old.AssetID, old.AssetID,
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
		"SELECT COUNT(*) FROM asset_refs WHERE asset_id = ?", assetID,
	).Scan(&count)
	return count, err
}

func (s *Store) CountReferences(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM asset_refs").Scan(&count)
	return count, err
}
