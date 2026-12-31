package store

import (
	"context"
	"database/sql"
	"errors"
)

const moderationBanColumns = `auth_sub, banned_until, reason, issued_by, issued_at, updated_at`

func scanModerationBan(row interface{ Scan(dest ...any) error }) (*ModerationBan, error) {
	var (
		ban    ModerationBan
		reason sql.NullString
	)
	if err := row.Scan(&ban.AuthSub, &ban.BannedUntil, &reason, &ban.IssuedBy,
		&ban.IssuedAt, &ban.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if reason.Valid {
		value := reason.String
		ban.Reason = &value
	}
	return &ban, nil
}

func (s *Store) GetActiveBan(ctx context.Context, authSub string, now int64) (*ModerationBan, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	if now == 0 {
		now = nowUnix()
	}
	return scanModerationBan(s.db.QueryRowContext(ctx,
		`SELECT `+moderationBanColumns+` FROM moderation_bans
		 WHERE auth_sub = ? AND banned_until > ?`, authSub, now))
}

func (s *Store) BanUser(ctx context.Context, authSub string, durationSeconds int, reason *string, actor string, now int64) (*ModerationBan, error) {
	if !validModerationAuthSub(authSub) {
		return nil, ErrInvalidRequest
	}
	if durationSeconds < 1 || durationSeconds > MaxBanDurationSeconds {
		return nil, ErrInvalidDuration
	}
	if !validModerationActor(actor) {
		return nil, ErrInvalidRequest
	}
	cleanReason, err := normalizeOptionalModerationReason(reason)
	if err != nil {
		return nil, err
	}
	if now == 0 {
		now = nowUnix()
	}
	bannedUntil := now + int64(durationSeconds)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_bans
		 (auth_sub, banned_until, reason, issued_by, issued_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   banned_until = excluded.banned_until,
		   reason = excluded.reason,
		   issued_by = excluded.issued_by,
		   issued_at = excluded.issued_at,
		   updated_at = excluded.updated_at`,
		authSub, bannedUntil, nullString(cleanReason), actor, now, now,
	); err != nil {
		return nil, err
	}
	detail := "durationSeconds=" + itoa(durationSeconds)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		ModerationEventBanIssued, authSub, actor, detail, now,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ModerationBan{
		AuthSub: authSub, BannedUntil: bannedUntil, Reason: cleanReason,
		IssuedBy: actor, IssuedAt: now, UpdatedAt: now,
	}, nil
}

func (s *Store) UnbanUser(ctx context.Context, authSub, actor string, now int64) error {
	if !validModerationAuthSub(authSub) || !validModerationActor(actor) {
		return ErrInvalidRequest
	}
	if now == 0 {
		now = nowUnix()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var bannedUntil int64
	if err := tx.QueryRowContext(ctx,
		`SELECT banned_until FROM moderation_bans WHERE auth_sub = ?`, authSub,
	).Scan(&bannedUntil); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUserNotBanned
		}
		return err
	}
	if bannedUntil <= now {
		return ErrUserNotBanned
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM moderation_bans WHERE auth_sub = ?`, authSub,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES (?, ?, ?, NULL, ?)`,
		ModerationEventBanLifted, authSub, actor, now,
	); err != nil {
		return err
	}
	return tx.Commit()
}
