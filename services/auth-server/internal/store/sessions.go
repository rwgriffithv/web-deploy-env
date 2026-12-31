package store

import (
	"context"
	"database/sql"
	"errors"
)

type SessionRecord struct {
	ID                string
	Sub               string
	TokenHash         string `json:"-"`
	CreatedAt         int64
	LastSeenAt        int64
	IdleExpiresAt     int64
	AbsoluteExpiresAt int64
	RevokedAt         *int64
	RevokeReason      *string
	ClientID          string
	UserAgent         *string
	ClientIP          *string
}

// SessionSummary is the wire shape for session lists. Human-facing timestamps
// are ISO strings; expiry instants stay epoch seconds.
type SessionSummary struct {
	ID                string  `json:"id"`
	CreatedAt         string  `json:"createdAt"`
	LastSeenAt        string  `json:"lastSeenAt"`
	IdleExpiresAt     int64   `json:"idleExpiresAt"`
	AbsoluteExpiresAt int64   `json:"absoluteExpiresAt"`
	RevokedAt         *string `json:"revokedAt"`
	RevokeReason      *string `json:"revokeReason"`
	ClientID          string  `json:"clientId"`
	UserAgent         *string `json:"userAgent"`
	ClientIP          *string `json:"clientIp"`
	Current           bool    `json:"current"`
}

type NewSession struct {
	ID                string
	Sub               string
	TokenHash         string `json:"-"`
	CreatedAt         int64
	LastSeenAt        int64
	IdleExpiresAt     int64
	AbsoluteExpiresAt int64
	ClientID          string
	UserAgent         *string
	ClientIP          *string
}

func scanSession(row rowScanner) (*SessionRecord, error) {
	var (
		s       SessionRecord
		revoked sql.NullInt64
		reason  sql.NullString
		agent   sql.NullString
		ip      sql.NullString
	)
	if err := row.Scan(
		&s.ID, &s.Sub, &s.TokenHash, &s.CreatedAt, &s.LastSeenAt,
		&s.IdleExpiresAt, &s.AbsoluteExpiresAt, &revoked, &reason,
		&s.ClientID, &agent, &ip,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	s.RevokedAt = nullableInt(revoked)
	s.RevokeReason = nullableString(reason)
	s.UserAgent = nullableString(agent)
	s.ClientIP = nullableString(ip)
	return &s, nil
}

const sessionColumns = `id, sub, token_hash, created_at, last_seen_at,
	idle_expires_at, absolute_expires_at, revoked_at, revoke_reason,
	client_id, user_agent, client_ip`

func (s *Store) CreateSession(ctx context.Context, row NewSession) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (
		   id, sub, token_hash, created_at, last_seen_at,
		   idle_expires_at, absolute_expires_at, client_id, user_agent, client_ip
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.ID, row.Sub, row.TokenHash, row.CreatedAt, row.LastSeenAt,
		row.IdleExpiresAt, row.AbsoluteExpiresAt, row.ClientID, row.UserAgent, row.ClientIP,
	)
	return err
}

func (s *Store) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*SessionRecord, error) {
	return scanSession(s.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions WHERE token_hash = ?`, tokenHash,
	))
}

func (s *Store) GetSessionByID(ctx context.Context, id string) (*SessionRecord, error) {
	return scanSession(s.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, id,
	))
}

// TouchSession extends the idle expiry at most once per interval and never
// beyond the absolute expiry.
func (s *Store) TouchSession(ctx context.Context, id string, now, idleTTL, touchInterval int64) error {
	if touchInterval <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions
		 SET last_seen_at = ?, idle_expires_at = MIN(?, absolute_expires_at)
		 WHERE id = ? AND revoked_at IS NULL
		   AND absolute_expires_at > ? AND idle_expires_at > ?
		   AND last_seen_at <= ?`,
		now, now+idleTTL, id, now, now, now-touchInterval,
	)
	return err
}

func (s *Store) ListSessions(ctx context.Context, sub string, now int64, includeRevoked bool, limit, offset int) ([]SessionSummary, error) {
	query := `SELECT ` + sessionColumns + ` FROM sessions WHERE sub = ?`
	args := []any{sub}
	if !includeRevoked {
		query += ` AND revoked_at IS NULL AND absolute_expires_at > ? AND idle_expires_at > ?`
		args = append(args, now, now)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []SessionSummary{}
	for rows.Next() {
		record, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, SessionSummary{
			ID:                record.ID,
			CreatedAt:         formatTimestamp(record.CreatedAt),
			LastSeenAt:        formatTimestamp(record.LastSeenAt),
			IdleExpiresAt:     record.IdleExpiresAt,
			AbsoluteExpiresAt: record.AbsoluteExpiresAt,
			RevokedAt:         timestampPointer(record.RevokedAt),
			RevokeReason:      record.RevokeReason,
			ClientID:          record.ClientID,
			UserAgent:         record.UserAgent,
			ClientIP:          record.ClientIP,
		})
	}
	return items, rows.Err()
}

// CountSessionsForUser returns the number of rows the matching list call can
// page through.
func (s *Store) CountSessionsForUser(ctx context.Context, sub string, now int64, includeRevoked bool) (int, error) {
	query := `SELECT COUNT(*) FROM sessions WHERE sub = ?`
	args := []any{sub}
	if !includeRevoked {
		query += ` AND revoked_at IS NULL AND absolute_expires_at > ? AND idle_expires_at > ?`
		args = append(args, now, now)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func timestampPointer(value *int64) *string {
	if value == nil {
		return nil
	}
	formatted := formatTimestamp(*value)
	return &formatted
}

func (s *Store) RevokeSession(ctx context.Context, sub, id, reason string, now int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = ?, revoke_reason = ?
		 WHERE id = ? AND sub = ? AND revoked_at IS NULL`,
		now, reason, id, sub,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) RevokeAllSessions(ctx context.Context, sub, reason string, now int64) (int64, error) {
	return revokeAllSessions(ctx, s.db, sub, reason, now)
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func revokeAllSessions(ctx context.Context, db executor, sub, reason string, now int64) (int64, error) {
	result, err := db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = ?, revoke_reason = ?
		 WHERE sub = ? AND revoked_at IS NULL`,
		now, reason, sub,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// RevokeAllSessionsGlobal is used by emergency key rotation.
func (s *Store) RevokeAllSessionsGlobal(ctx context.Context, reason string, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = ?, revoke_reason = ?
		 WHERE revoked_at IS NULL`,
		now, reason,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) RevokeOtherSessions(ctx context.Context, sub, currentID, reason string, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = ?, revoke_reason = ?
		 WHERE sub = ? AND id <> ? AND revoked_at IS NULL`,
		now, reason, sub, currentID,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) PruneSessions(ctx context.Context, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions
		 WHERE absolute_expires_at <= ?
		    OR (revoked_at IS NULL AND idle_expires_at <= ?)`,
		now, now,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) CountSessions(ctx context.Context, now int64) (total, active int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions").Scan(&total); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions
		 WHERE revoked_at IS NULL AND absolute_expires_at > ? AND idle_expires_at > ?`,
		now, now,
	).Scan(&active)
	return total, active, err
}
