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
	Derivatives  []DerivativeRow
}

func getMediaForUpdateTx(ctx context.Context, tx *sql.Tx, id string) (*MediaRow, error) {
	return scanMedia(tx.QueryRowContext(ctx,
		`SELECT `+mediaColumns+` FROM `+mediaFrom+` WHERE a.id = $1 FOR UPDATE OF a`, id))
}

// DeleteUnreferencedAsset hard-deletes an asset only when no reference uses
// it. Blob metadata and file-deletion intents are removed in the same
// transaction when this was the last asset for the blob.
func (s *Store) DeleteUnreferencedAsset(ctx context.Context, assetID string) (DeleteResult, error) {
	var result DeleteResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		asset, err := getMediaForUpdateTx(ctx, tx, assetID)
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
		if _, err := tx.ExecContext(ctx, "DELETE FROM assets WHERE id = $1", assetID); err != nil {
			return err
		}
		result.AssetRemoved = true
		blob, derivatives, purged, err := s.deleteBlobIfOrphanedTx(ctx, tx, asset.BlobID)
		if err != nil {
			return err
		}
		result.Blob = blob
		result.Derivatives = derivatives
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

func (s *Store) deleteBlobIfOrphanedTx(ctx context.Context, tx *sql.Tx, blobID string) (*BlobRow, []DerivativeRow, bool, error) {
	blob, err := getBlobTx(ctx, tx, blobID)
	if err != nil || blob == nil {
		return blob, nil, false, err
	}
	derivatives, err := listDerivativesTx(ctx, tx, blobID)
	if err != nil {
		return nil, nil, false, err
	}
	result, err := tx.ExecContext(ctx,
		`DELETE FROM blobs WHERE id = $1
		   AND NOT EXISTS (SELECT 1 FROM assets WHERE blob_id = $1)`,
		blobID,
	)
	if err != nil {
		return nil, nil, false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, nil, false, err
	}
	if changed == 0 {
		return blob, derivatives, false, nil
	}
	if err := s.enqueueFileDeletionsTx(ctx, tx, *blob, derivatives); err != nil {
		return nil, nil, false, err
	}
	return blob, derivatives, true, nil
}

// ListPurgeableAssets returns unreferenced assets past either the abandoned
// upload grace or the unreferenced retention window, evaluated with DB time.
func (s *Store) ListPurgeableAssets(ctx context.Context, orphanGrace, retention time.Duration, limit int) ([]MediaRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+mediaColumns+` FROM `+mediaFrom+`
		 WHERE NOT EXISTS (SELECT 1 FROM asset_refs r WHERE r.asset_id = a.id)
		   AND a.unreferenced_at IS NOT NULL
		   AND (
		     (a.referenced_at IS NULL AND a.unreferenced_at <= now() - make_interval(secs => $1))
		     OR
		     (a.referenced_at IS NOT NULL AND a.unreferenced_at <= now() - make_interval(secs => $2))
		   )
		 ORDER BY a.unreferenced_at ASC, a.id ASC
		 LIMIT $3`,
		orphanGrace.Seconds(), retention.Seconds(), limit,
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
