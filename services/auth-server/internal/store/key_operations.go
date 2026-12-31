package store

import (
	"context"
	"database/sql"
	"errors"
)

// CompleteEmergencyKeyOperation revokes every active session and records the
// emergency rotation operation in the same transaction. Rerunning after a
// crash is idempotent: an existing operation row without revocation_committed_at
// still commits the revocation, while a committed row is left untouched.
func (s *Store) CompleteEmergencyKeyOperation(ctx context.Context, operationID, kind string) (revoked int64, committed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '15s'`); err != nil {
		return 0, false, err
	}
	var existing sql.NullTime
	err = tx.QueryRowContext(ctx,
		`SELECT revocation_committed_at FROM auth_key_operations WHERE operation_id = $1 FOR UPDATE`,
		operationID,
	).Scan(&existing)
	switch {
	case err == nil && existing.Valid:
		return 0, true, tx.Commit()
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return 0, false, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO auth_key_operations (operation_id, kind, state, created_at)
			 VALUES ($1, $2, 'revoking', now())`,
			operationID, kind,
		); err != nil {
			return 0, false, err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE auth_key_operations SET state = 'revoking' WHERE operation_id = $1`,
			operationID,
		); err != nil {
			return 0, false, err
		}
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = now(), revoke_reason = 'emergency_key_rotation'
		 WHERE revoked_at IS NULL`)
	if err != nil {
		return 0, false, err
	}
	revoked, err = result.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE auth_key_operations
		 SET revocation_committed_at = now(), state = 'revoked'
		 WHERE operation_id = $1`,
		operationID,
	); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return revoked, false, nil
}

// EmergencyKeyOperationCommitted reports whether the durable emergency
// revocation marker exists.
func (s *Store) EmergencyKeyOperationCommitted(ctx context.Context, operationID string) (bool, error) {
	var committed bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM auth_key_operations
		   WHERE operation_id = $1 AND revocation_committed_at IS NOT NULL
		 )`, operationID,
	).Scan(&committed)
	return committed, err
}
