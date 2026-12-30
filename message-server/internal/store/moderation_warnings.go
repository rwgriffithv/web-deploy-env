package store

import (
	"context"
	"database/sql"
	"errors"
)

const moderationWarningColumns = `id, auth_sub, reason, issued_by, created_at,
	acknowledged_at, revoked_at, revoked_by`

func scanModerationWarning(row interface{ Scan(dest ...any) error }) (*ModerationWarning, error) {
	var (
		warning   ModerationWarning
		ackAt     sql.NullInt64
		revokedAt sql.NullInt64
		revokedBy sql.NullString
	)
	if err := row.Scan(
		&warning.ID, &warning.AuthSub, &warning.Reason,
		&warning.IssuedBy, &warning.CreatedAt,
		&ackAt, &revokedAt, &revokedBy,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if ackAt.Valid {
		value := ackAt.Int64
		warning.AcknowledgedAt = &value
	}
	if revokedAt.Valid {
		value := revokedAt.Int64
		warning.RevokedAt = &value
	}
	if revokedBy.Valid {
		value := revokedBy.String
		warning.RevokedBy = &value
	}
	return &warning, nil
}

func insertModerationWarningTx(ctx context.Context, tx *sql.Tx, authSub, reason, issuedBy string,
	now int64) (*ModerationWarning, error) {
	warning := &ModerationWarning{
		ID:        NewID(),
		AuthSub:   authSub,
		Reason:    reason,
		IssuedBy:  issuedBy,
		CreatedAt: now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_warnings
		 (id, auth_sub, reason, issued_by, created_at, acknowledged_at, revoked_at, revoked_by)
		 VALUES (?, ?, ?, ?, ?, NULL, NULL, NULL)`,
		warning.ID, warning.AuthSub, warning.Reason, warning.IssuedBy, warning.CreatedAt,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, NULL, ?)`,
		ModerationEventWarningIssued, authSub, issuedBy, now,
	); err != nil {
		return nil, err
	}
	return warning, nil
}

func (s *Store) CreateManualWarning(ctx context.Context, authSub, reason, actor string, now int64) (*ModerationWarning, error) {
	if !validModerationAuthSub(authSub) || !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	cleanReason, err := normalizeModerationReason(reason)
	if err != nil {
		return nil, err
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	warning, err := insertModerationWarningTx(ctx, tx, authSub, cleanReason, actor, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return warning, nil
}

func (s *Store) ListActiveWarnings(ctx context.Context, authSub string) ([]ModerationWarning, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE auth_sub = ? AND acknowledged_at IS NULL AND revoked_at IS NULL
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		authSub, MaxActiveWarningList,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	warnings := []ModerationWarning{}
	for rows.Next() {
		warning, err := scanModerationWarning(rows)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, *warning)
	}
	return warnings, rows.Err()
}

func (s *Store) ListUserWarnings(ctx context.Context, authSub string) ([]ModerationWarning, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE auth_sub = ? ORDER BY created_at DESC, id DESC LIMIT ?`,
		authSub, MaxAdminWarningList,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	warnings := []ModerationWarning{}
	for rows.Next() {
		warning, err := scanModerationWarning(rows)
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, *warning)
	}
	return warnings, rows.Err()
}

func (s *Store) AcknowledgeWarning(ctx context.Context, authSub, warningID string, now int64) error {
	if !validModerationAuthSub(authSub) || warningID == "" || len(warningID) > 128 {
		return ErrNotFound
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	warning, err := scanModerationWarning(tx.QueryRowContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE id = ? AND auth_sub = ?`, warningID, authSub))
	if err != nil {
		return err
	}
	if warning == nil || warning.RevokedAt != nil {
		return ErrNotFound
	}
	if warning.AcknowledgedAt == nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE moderation_warnings SET acknowledged_at = ? WHERE id = ? AND auth_sub = ?`,
			now, warningID, authSub,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RevokeWarning(ctx context.Context, authSub, warningID, actor string, now int64) (*ModerationWarning, error) {
	if !validModerationAuthSub(authSub) || !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	if warningID == "" || len(warningID) > 128 {
		return nil, ErrNotFound
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	warning, err := scanModerationWarning(tx.QueryRowContext(ctx,
		`SELECT `+moderationWarningColumns+` FROM moderation_warnings
		 WHERE id = ? AND auth_sub = ?`, warningID, authSub))
	if err != nil {
		return nil, err
	}
	if warning == nil {
		return nil, ErrNotFound
	}
	if warning.RevokedAt != nil || warning.AcknowledgedAt != nil {
		return nil, ErrWarningNotActive
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE moderation_warnings SET revoked_at = ?, revoked_by = ?
		 WHERE id = ? AND auth_sub = ?`, now, actor, warningID, authSub,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, NULL, ?)`,
		ModerationEventWarningRevoked, authSub, actor, now,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	warning.RevokedAt = &now
	warning.RevokedBy = &actor
	return warning, nil
}
