package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

type AccountTokenRow struct {
	Jti        string
	Sub        string
	Purpose    string
	TokenHash  string `json:"-"`
	ExpiresAt  int64
	ConsumedAt *string
	CreatedAt  string
}

type AccountTokenSummary struct {
	Jti        string  `json:"jti"`
	Purpose    string  `json:"purpose"`
	ExpiresAt  int64   `json:"expiresAt"`
	ConsumedAt *string `json:"consumedAt"`
	CreatedAt  string  `json:"createdAt"`
}

type NewAccountToken struct {
	Jti       string
	Sub       string
	Purpose   string
	TokenHash string `json:"-"`
	ExpiresAt int64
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
// of the same purpose for the user, atomically.
func (s *Store) IssueAccountToken(ctx context.Context, row NewAccountToken, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = ?
		 WHERE sub = ? AND purpose = ? AND consumed_at IS NULL`,
		now, row.Sub, row.Purpose,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO account_tokens (jti, sub, purpose, token_hash, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		row.Jti, row.Sub, row.Purpose, row.TokenHash, row.ExpiresAt, now,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetAccountTokenByHash(ctx context.Context, tokenHash string) (*AccountTokenRow, error) {
	var (
		row      AccountTokenRow
		consumed sql.NullInt64
		created  int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT jti, sub, purpose, token_hash, expires_at, consumed_at, created_at
		 FROM account_tokens WHERE token_hash = ?`,
		tokenHash,
	).Scan(&row.Jti, &row.Sub, &row.Purpose, &row.TokenHash, &row.ExpiresAt, &consumed, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.ConsumedAt = nullableTimestamp(consumed)
	row.CreatedAt = formatTimestamp(created)
	return &row, nil
}

func (s *Store) ListAccountTokensMetadata(ctx context.Context, sub string, purpose *string, limit, offset int) ([]AccountTokenSummary, error) {
	query := `SELECT jti, purpose, expires_at, consumed_at, created_at FROM account_tokens WHERE sub = ?`
	args := []any{sub}
	if purpose != nil {
		query += " AND purpose = ?"
		args = append(args, *purpose)
	}
	query += " ORDER BY created_at DESC, jti DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []AccountTokenSummary{}
	for rows.Next() {
		var (
			item     AccountTokenSummary
			consumed sql.NullInt64
			created  int64
		)
		if err := rows.Scan(&item.Jti, &item.Purpose, &item.ExpiresAt, &consumed, &created); err != nil {
			return nil, err
		}
		item.ConsumedAt = nullableTimestamp(consumed)
		item.CreatedAt = formatTimestamp(created)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) CountAccountTokens(ctx context.Context, sub string, purpose *string) (int, error) {
	var count int
	var err error
	if purpose != nil {
		err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM account_tokens WHERE sub = ? AND purpose = ?", sub, *purpose).Scan(&count)
	} else {
		err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM account_tokens WHERE sub = ?", sub).Scan(&count)
	}
	return count, err
}

func (s *Store) ConsumeAccountToken(ctx context.Context, jti string, now int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = ? WHERE jti = ? AND consumed_at IS NULL`,
		now, jti,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) PruneExpiredAccountTokens(ctx context.Context, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM account_tokens WHERE expires_at <= ?", now)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) InsertEvent(ctx context.Context, sub *string, typ string, metadata map[string]any, ip *string, now int64) error {
	var payload any
	if metadata != nil {
		encoded, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		payload = string(encoded)
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO audit_events (sub, type, metadata, ip, created_at) VALUES (?, ?, ?, ?, ?)",
		sub, typ, payload, ip, now,
	)
	return err
}

func eventFilter(sub, typ string) (string, []any) {
	clauses := []string{}
	args := []any{}
	if sub != "" {
		clauses = append(clauses, "sub = ?")
		args = append(args, sub)
	}
	if typ != "" {
		clauses = append(clauses, "type = ?")
		args = append(args, typ)
	}
	where := ""
	if len(clauses) > 0 {
		where = " WHERE " + joinAnd(clauses)
	}
	return where, args
}

func joinAnd(clauses []string) string {
	joined := ""
	for i, clause := range clauses {
		if i > 0 {
			joined += " AND "
		}
		joined += clause
	}
	return joined
}

func (s *Store) ListEvents(ctx context.Context, sub, typ string, limit, offset int) ([]AuditEvent, error) {
	where, args := eventFilter(sub, typ)
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, sub, type, metadata, ip, created_at FROM audit_events`+where+`
		 ORDER BY id DESC LIMIT ? OFFSET ?`,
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
			sub      sql.NullString
			metadata sql.NullString
			ip       sql.NullString
			created  int64
		)
		if err := rows.Scan(&event.ID, &sub, &event.Type, &metadata, &ip, &created); err != nil {
			return nil, err
		}
		event.Sub = nullableString(sub)
		event.IP = nullableString(ip)
		event.CreatedAt = formatTimestamp(created)
		if metadata.Valid {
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

func (s *Store) PruneEventsOlderThan(ctx context.Context, days int, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM audit_events WHERE created_at <= ?",
		now-int64(days)*24*60*60,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
