package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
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
	// ServerNow is PostgreSQL now() captured in the same statement.
	ServerNow int64 `json:"-"`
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
	ID                 string
	Sub                string
	TokenHash          string `json:"-"`
	IdleTTLSeconds     int64
	AbsoluteTTLSeconds int64
	ClientID           string
	UserAgent          *string
	ClientIP           *string
}

func scanSession(row rowScanner) (*SessionRecord, error) {
	var (
		s       SessionRecord
		created time.Time
		last    time.Time
		idle    time.Time
		abs     time.Time
		revoked sql.NullTime
		reason  sql.NullString
		agent   sql.NullString
		ip      sql.NullString
	)
	if err := row.Scan(
		&s.ID, &s.Sub, &s.TokenHash, &created, &last,
		&idle, &abs, &revoked, &reason,
		&s.ClientID, &agent, &ip, &s.ServerNow,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	s.CreatedAt = created.Unix()
	s.LastSeenAt = last.Unix()
	s.IdleExpiresAt = idle.Unix()
	s.AbsoluteExpiresAt = abs.Unix()
	s.RevokedAt = nullableTimeEpoch(revoked)
	s.RevokeReason = nullableString(reason)
	s.UserAgent = nullableString(agent)
	s.ClientIP = nullableString(ip)
	return &s, nil
}

const sessionColumns = `id, sub, token_hash, created_at, last_seen_at,
	idle_expires_at, absolute_expires_at, revoked_at, revoke_reason,
	client_id, user_agent, client_ip`

const sessionSelectColumns = sessionColumns + `, EXTRACT(EPOCH FROM now())::bigint`

func (s *Store) CreateSession(ctx context.Context, row NewSession) (*SessionRecord, error) {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (
		   id, sub, token_hash, created_at, last_seen_at,
		   idle_expires_at, absolute_expires_at, client_id, user_agent, client_ip
		 )
		 SELECT $1, $2, $3, base, base,
		   LEAST(base + make_interval(secs => $4::bigint), base + make_interval(secs => $5::bigint)),
		   base + make_interval(secs => $5::bigint), $6, $7, $8
		 FROM (SELECT date_trunc('second', now()) AS base) times`,
		row.ID, row.Sub, row.TokenHash, row.IdleTTLSeconds, row.AbsoluteTTLSeconds,
		row.ClientID, row.UserAgent, row.ClientIP,
	)
	if err != nil {
		return nil, err
	}
	return s.GetSessionByID(ctx, row.ID)
}

func (s *Store) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*SessionRecord, error) {
	return scanSession(s.db.QueryRowContext(ctx,
		`SELECT `+sessionSelectColumns+` FROM sessions WHERE token_hash = $1`, tokenHash,
	))
}

func (s *Store) GetSessionByID(ctx context.Context, id string) (*SessionRecord, error) {
	return scanSession(s.db.QueryRowContext(ctx,
		`SELECT `+sessionSelectColumns+` FROM sessions WHERE id = $1`, id,
	))
}

// TouchSession extends the idle expiry at most once per interval using
// PostgreSQL time and never beyond the absolute expiry.
func (s *Store) TouchSession(ctx context.Context, id string, idleTTL, touchInterval int64) (*SessionRecord, error) {
	if touchInterval <= 0 {
		return nil, nil
	}
	record, err := scanSession(s.db.QueryRowContext(ctx,
		`UPDATE sessions
		 SET last_seen_at = now(),
		     idle_expires_at = LEAST(now() + make_interval(secs => $2::bigint), absolute_expires_at)
		 WHERE id = $1 AND revoked_at IS NULL
		   AND absolute_expires_at > now() AND idle_expires_at > now()
		   AND last_seen_at <= now() - make_interval(secs => $3::bigint)
		 RETURNING `+sessionSelectColumns,
		id, idleTTL, touchInterval,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return record, err
}

func (s *Store) ListSessions(ctx context.Context, sub string, includeRevoked bool, limit, offset int) ([]SessionSummary, error) {
	query := `SELECT ` + sessionSelectColumns + ` FROM sessions WHERE sub = $1`
	args := []any{sub}
	if !includeRevoked {
		query += ` AND revoked_at IS NULL AND absolute_expires_at > now() AND idle_expires_at > now()`
	}
	args = append(args, limit, offset)
	query += ` ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`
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
func (s *Store) CountSessionsForUser(ctx context.Context, sub string, includeRevoked bool) (int, error) {
	query := `SELECT COUNT(*) FROM sessions WHERE sub = $1`
	if !includeRevoked {
		query += ` AND revoked_at IS NULL AND absolute_expires_at > now() AND idle_expires_at > now()`
	}
	var total int
	if err := s.db.QueryRowContext(ctx, query, sub).Scan(&total); err != nil {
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

func (s *Store) RevokeSession(ctx context.Context, sub, id, reason string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = now(), revoke_reason = $1
		 WHERE id = $2 AND sub = $3 AND revoked_at IS NULL`,
		reason, id, sub,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) RevokeAllSessions(ctx context.Context, sub, reason string) (int64, error) {
	return revokeAllSessions(ctx, s.db, sub, reason)
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func revokeAllSessions(ctx context.Context, db executor, sub, reason string) (int64, error) {
	result, err := db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = now(), revoke_reason = $1
		 WHERE sub = $2 AND revoked_at IS NULL`,
		reason, sub,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// RevokeAllSessionsGlobal revokes every active session using database time.
func (s *Store) RevokeAllSessionsGlobal(ctx context.Context, reason string) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = now(), revoke_reason = $1
		 WHERE revoked_at IS NULL`,
		reason,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) RevokeOtherSessions(ctx context.Context, sub, currentID, reason string) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = now(), revoke_reason = $1
		 WHERE sub = $2 AND id <> $3 AND revoked_at IS NULL`,
		reason, sub, currentID,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// DeleteExpiredSessionsBatch deletes up to limit expired sessions using
// database time and returns the deleted count.
func (s *Store) DeleteExpiredSessionsBatch(ctx context.Context, limit int) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE id IN (
		   SELECT id FROM sessions
		   WHERE absolute_expires_at <= now()
		      OR (revoked_at IS NULL AND idle_expires_at <= now())
		   ORDER BY id LIMIT $1
		 )`, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) CountSessions(ctx context.Context) (total, active int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions").Scan(&total); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions
		 WHERE revoked_at IS NULL AND absolute_expires_at > now() AND idle_expires_at > now()`,
	).Scan(&active)
	return total, active, err
}
