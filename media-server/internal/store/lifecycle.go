package store

import (
	"context"
	"database/sql"
	"time"
)

// DeleteResult describes one asset purge. BlobPurged is true only when the
// blob had no other assets; file deletion intents were enqueued in the same
// transaction.
type DeleteResult struct {
	AssetRemoved bool
	BlobPurged   bool
	Blob         *BlobRow
	Variants     []VariantRow
}

// DeleteUnreferencedAsset hard-deletes an asset only when no reference uses
// it. Blob metadata and file-deletion intents are removed in the same
// transaction when this was the last asset for the blob.
func (s *Store) DeleteUnreferencedAsset(ctx context.Context, assetID string) (DeleteResult, error) {
	var result DeleteResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		asset, err := getMediaTx(ctx, tx, assetID)
		if err != nil {
			return err
		}
		if asset == nil {
			return ErrAssetNotFound
		}
		count, err := referencedCountTx(ctx, tx, assetID)
		if err != nil {
			return err
		}
		if count > 0 {
			return ErrAssetReferenced
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM assets WHERE id = ?", assetID); err != nil {
			return err
		}
		result.AssetRemoved = true
		blob, variants, purged, err := s.deleteBlobIfOrphanedTx(ctx, tx, asset.BlobID)
		if err != nil {
			return err
		}
		result.Blob = blob
		result.Variants = variants
		result.BlobPurged = purged
		return nil
	})
	if err != nil {
		return DeleteResult{}, err
	}
	return result, nil
}

// PurgeBlobIfOrphaned deletes a blob with no assets and enqueues its files.
func (s *Store) PurgeBlobIfOrphaned(ctx context.Context, blobID string) (bool, error) {
	var purged bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		_, _, removed, err := s.deleteBlobIfOrphanedTx(ctx, tx, blobID)
		if err != nil {
			return err
		}
		purged = removed
		return nil
	})
	return purged, err
}

func (s *Store) deleteBlobIfOrphanedTx(ctx context.Context, tx *sql.Tx, blobID string) (*BlobRow, []VariantRow, bool, error) {
	blob, err := scanBlob(tx.QueryRowContext(ctx,
		`SELECT id, mime, ext, size, width, height, kind, created_at FROM blobs WHERE id = ?`,
		blobID,
	))
	if err != nil || blob == nil {
		return blob, nil, false, err
	}
	variants, err := listVariantsTx(ctx, tx, blobID)
	if err != nil {
		return nil, nil, false, err
	}
	result, err := tx.ExecContext(ctx,
		`DELETE FROM blobs WHERE id = ?
		   AND NOT EXISTS (SELECT 1 FROM assets WHERE blob_id = ?)`,
		blobID, blobID,
	)
	if err != nil {
		return nil, nil, false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, nil, false, err
	}
	if changed == 0 {
		return blob, variants, false, nil
	}
	if err := s.enqueueFileDeletionsTx(ctx, tx, *blob, variants); err != nil {
		return nil, nil, false, err
	}
	return blob, variants, true, nil
}

// ListPurgeableAssets returns unreferenced assets past either the abandoned
// upload grace (never referenced) or the unreferenced retention window
// (previously referenced).
func (s *Store) ListPurgeableAssets(ctx context.Context, orphanGrace, retention time.Duration, limit int) ([]MediaRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+mediaColumns+` FROM `+mediaFrom+`
		 WHERE NOT EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)
		   AND a.unreferenced_at IS NOT NULL
		   AND (
		     (a.referenced_at IS NULL AND a.unreferenced_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?))
		     OR
		     (a.referenced_at IS NOT NULL AND a.unreferenced_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?))
		   )
		 ORDER BY a.unreferenced_at ASC
		 LIMIT ?`,
		"-"+secondsString(orphanGrace), "-"+secondsString(retention), limit,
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
