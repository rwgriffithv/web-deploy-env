package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const moderationBanColumns = `auth_sub, banned_until, reason, issued_by, issued_at, updated_at`

func scanModerationBan(row interface{ Scan(dest ...any) error }) (*ModerationBan, error) {
	var (
		ban         ModerationBan
		reason      sql.NullString
		bannedUntil time.Time
		issuedAt    time.Time
		updatedAt   time.Time
	)
	if err := row.Scan(&ban.AuthSub, &bannedUntil, &reason, &ban.IssuedBy,
		&issuedAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	ban.BannedUntil = bannedUntil.Unix()
	ban.IssuedAt = issuedAt.Unix()
	ban.UpdatedAt = updatedAt.Unix()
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
		 WHERE auth_sub = $1 AND banned_until > $2`, authSub, unixTimestamp(now)))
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
	nowTime := unixTimestamp(now)
	bannedUntilTime := unixTimestamp(bannedUntil)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_bans
		 (auth_sub, banned_until, reason, issued_by, issued_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT(auth_sub) DO UPDATE SET
		   banned_until = excluded.banned_until,
		   reason = excluded.reason,
		   issued_by = excluded.issued_by,
		   issued_at = excluded.issued_at,
		   updated_at = excluded.updated_at`,
		authSub, bannedUntilTime, nullString(cleanReason), actor, nowTime, nowTime,
	); err != nil {
		return nil, err
	}
	detail := "durationSeconds=" + itoa(durationSeconds)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES ($1, $2, $3, $4, $5)`,
		ModerationEventBanIssued, authSub, actor, detail, nowTime,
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
	var bannedUntil time.Time
	if err := tx.QueryRowContext(ctx,
		`SELECT banned_until FROM moderation_bans WHERE auth_sub = $1`, authSub,
	).Scan(&bannedUntil); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUserNotBanned
		}
		return err
	}
	if bannedUntil.Unix() <= now {
		return ErrUserNotBanned
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM moderation_bans WHERE auth_sub = $1`, authSub,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO moderation_events (kind, auth_sub, actor, detail, created_at)
		 VALUES ($1, $2, $3, NULL, $4)`,
		ModerationEventBanLifted, authSub, actor, unixTimestamp(now),
	); err != nil {
		return err
	}
	return tx.Commit()
}
