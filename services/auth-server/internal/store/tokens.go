package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type AccountTokenRow struct {
	Jti        string
	Sub        string
	Purpose    string
	TokenHash  string `json:"-"`
	ExpiresAt  int64
	ConsumedAt *string
	CreatedAt  string
	ServerNow  int64 `json:"-"`
}

type AccountTokenSummary struct {
	Jti        string  `json:"jti"`
	Purpose    string  `json:"purpose"`
	ExpiresAt  int64   `json:"expiresAt"`
	ConsumedAt *string `json:"consumedAt"`
	CreatedAt  string  `json:"createdAt"`
}

type NewAccountToken struct {
	Jti        string
	Sub        string
	Purpose    string
	TokenHash  string `json:"-"`
	TTLSeconds int64
}

type AuditEvent struct {
	ID        int64   `json:"id"`
	Sub       *string `json:"sub"`
	Type      string  `json:"type"`
	Metadata  any     `json:"metadata"`
	IP        *string `json:"ip"`
	CreatedAt string  `json:"createdAt"`
}

// IssueAccountToken stores a token and consumes every older unconsumed token
// of the same purpose for the user, atomically. Expiry is computed from
// PostgreSQL now() plus TTLSeconds and returned as epoch seconds.
func (s *Store) IssueAccountToken(ctx context.Context, row NewAccountToken) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = now()
		 WHERE sub = $1 AND purpose = $2 AND consumed_at IS NULL`,
		row.Sub, row.Purpose,
	); err != nil {
		return 0, err
	}
	var expiresAt int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO account_tokens (jti, sub, purpose, token_hash, expires_at, created_at)
		 VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5::bigint), now())
		 RETURNING EXTRACT(EPOCH FROM expires_at)::bigint`,
		row.Jti, row.Sub, row.Purpose, row.TokenHash, row.TTLSeconds,
	).Scan(&expiresAt); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return expiresAt, nil
}

func (s *Store) GetAccountTokenByHash(ctx context.Context, tokenHash string) (*AccountTokenRow, error) {
	var (
		row      AccountTokenRow
		expires  time.Time
		consumed sql.NullTime
		created  time.Time
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT jti, sub, purpose, token_hash, expires_at, consumed_at, created_at,
		   EXTRACT(EPOCH FROM now())::bigint
		 FROM account_tokens WHERE token_hash = $1`,
		tokenHash,
	).Scan(&row.Jti, &row.Sub, &row.Purpose, &row.TokenHash, &expires, &consumed, &created, &row.ServerNow)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.ExpiresAt = expires.Unix()
	row.ConsumedAt = nullableTimeString(consumed)
	row.CreatedAt = formatTime(created)
	return &row, nil
}

func (s *Store) ListAccountTokensMetadata(ctx context.Context, sub string, purpose *string, limit, offset int) ([]AccountTokenSummary, error) {
	query := `SELECT jti, purpose, expires_at, consumed_at, created_at FROM account_tokens WHERE sub = $1`
	args := []any{sub}
	if purpose != nil {
		args = append(args, *purpose)
		query += " AND purpose = $2"
	}
	limitPlaceholder := len(args) + 1
	offsetPlaceholder := len(args) + 2
	args = append(args, limit, offset)
	query += ` ORDER BY created_at DESC, jti DESC LIMIT $` + itoa(limitPlaceholder) + ` OFFSET $` + itoa(offsetPlaceholder)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []AccountTokenSummary{}
	for rows.Next() {
		var (
			item     AccountTokenSummary
			expires  time.Time
			consumed sql.NullTime
			created  time.Time
		)
		if err := rows.Scan(&item.Jti, &item.Purpose, &expires, &consumed, &created); err != nil {
			return nil, err
		}
		item.ExpiresAt = expires.Unix()
		item.ConsumedAt = nullableTimeString(consumed)
		item.CreatedAt = formatTime(created)
		items = append(items, item)
	}
	return items, rows.Err()
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	negative := value < 0
	if negative {
		value = -value
	}
	for value > 0 {
		pos--
		buf[pos] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

func (s *Store) CountAccountTokens(ctx context.Context, sub string, purpose *string) (int, error) {
	var count int
	var err error
	if purpose != nil {
		err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM account_tokens WHERE sub = $1 AND purpose = $2", sub, *purpose).Scan(&count)
	} else {
		err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM account_tokens WHERE sub = $1", sub).Scan(&count)
	}
	return count, err
}

func (s *Store) ConsumeAccountToken(ctx context.Context, jti string) (bool, error) {
	var consumed string
	err := s.db.QueryRowContext(ctx,
		`UPDATE account_tokens SET consumed_at = now()
		 WHERE jti = $1 AND consumed_at IS NULL AND expires_at > now()
		 RETURNING jti`, jti,
	).Scan(&consumed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// DeleteExpiredAccountTokensBatch deletes up to limit expired account tokens.
func (s *Store) DeleteExpiredAccountTokensBatch(ctx context.Context, limit int) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM account_tokens WHERE jti IN (
		   SELECT jti FROM account_tokens WHERE expires_at <= now() ORDER BY jti LIMIT $1
		 )`, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) InsertEvent(ctx context.Context, sub *string, typ string, metadata map[string]any, ip *string) error {
	var payload any
	if metadata != nil {
		encoded, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		payload = string(encoded)
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO audit_events (sub, type, metadata, ip, created_at) VALUES ($1, $2, $3::jsonb, $4, now())",
		sub, typ, payload, ip,
	)
	return err
}

func eventFilter(sub, typ string) (string, []any) {
	clauses := []string{}
	args := []any{}
	if sub != "" {
		args = append(args, sub)
		clauses = append(clauses, "sub = $"+itoa(len(args)))
	}
	if typ != "" {
		args = append(args, typ)
		clauses = append(clauses, "type = $"+itoa(len(args)))
	}
	where := ""
	if len(clauses) > 0 {
		where = " WHERE " + strings.Join(clauses, " AND ")
	}
	return where, args
}

func (s *Store) ListEvents(ctx context.Context, sub, typ string, limit, offset int) ([]AuditEvent, error) {
	where, args := eventFilter(sub, typ)
	limitPlaceholder := len(args) + 1
	offsetPlaceholder := len(args) + 2
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, sub, type, COALESCE(metadata::text, ''), ip, created_at FROM audit_events`+where+`
		 ORDER BY id DESC LIMIT $`+itoa(limitPlaceholder)+` OFFSET $`+itoa(offsetPlaceholder),
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	events := []AuditEvent{}
	for rows.Next() {
		var (
			event    AuditEvent
			subValue sql.NullString
			metadata sql.NullString
			ip       sql.NullString
			created  time.Time
		)
		if err := rows.Scan(&event.ID, &subValue, &event.Type, &metadata, &ip, &created); err != nil {
			return nil, err
		}
		event.Sub = nullableString(subValue)
		event.IP = nullableString(ip)
		event.CreatedAt = formatTime(created)
		if metadata.Valid && metadata.String != "" {
			var parsed any
			if json.Unmarshal([]byte(metadata.String), &parsed) == nil {
				event.Metadata = parsed
			}
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *Store) CountEvents(ctx context.Context, sub, typ string) (int, error) {
	where, args := eventFilter(sub, typ)
	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_events"+where, args...).Scan(&count)
	return count, err
}

// DeleteEventsOlderThanBatch deletes up to limit events older than days using
// PostgreSQL time.
func (s *Store) DeleteEventsOlderThanBatch(ctx context.Context, days int, limit int) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM audit_events WHERE id IN (
		   SELECT id FROM audit_events
		   WHERE created_at <= now() - make_interval(days => $1)
		   ORDER BY id LIMIT $2
		 )`, days, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
