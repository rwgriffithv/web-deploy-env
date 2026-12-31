package store

import "context"

// DurablePathProtected reports whether a durable path is currently referenced
// by metadata, a live-or-graced publication intent, an upload chunk row, or a
// queued file deletion. Orphan GC calls it immediately before each unlink.
func (s *Store) DurablePathProtected(ctx context.Context, path string) (bool, error) {
	var protected bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM blobs WHERE original_path = $1
		   UNION ALL
		   SELECT 1 FROM derivatives WHERE published_path = $1 OR staged_path = $1
		   UNION ALL
		   SELECT 1 FROM pending_publications
		     WHERE path = $1 AND expires_at + interval '60 seconds' > clock_timestamp()
		   UNION ALL
		   SELECT 1 FROM file_deletions WHERE path = $1
		   UNION ALL
		   SELECT 1 FROM upload_chunks WHERE file_name = $1
		 )`, path,
	).Scan(&protected)
	return protected, err
}

// ScratchPathProtected reports whether a scratch path is a committed upload
// chunk or lies inside a live active/finishing upload session directory.
func (s *Store) ScratchPathProtected(ctx context.Context, path string) (bool, error) {
	var protected bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM upload_chunks WHERE file_name = $1
		   UNION ALL
		   SELECT 1 FROM upload_sessions
		   WHERE state IN ('active','finishing')
		     AND $1 LIKE 'uploads/' || upload_id || '/%'
		 )`, path,
	).Scan(&protected)
	return protected, err
}
