package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
)

type RefreshTokenRow struct {
	Jti           string
	Sub           string
	FamilyID      string
	TokenHash     string
	TokenVersion  int
	ExpiresAt     int64
	ReplacedByJti *string
	RevokedAt     *string
	CreatedAt     string
}

type NewRefresh struct {
	Jti          string
	Sub          string
	FamilyID     string
	TokenHash    string
	TokenVersion int
	ExpiresAt    int64
}

type SessionSummary struct {
	FamilyID     string `json:"familyId"`
	Jti          string `json:"jti"`
	CreatedAt    string `json:"createdAt"`
	ExpiresAt    int64  `json:"expiresAt"`
	TokenVersion int    `json:"tokenVersion"`
}

type AccountTokenRow struct {
	Jti        string
	Sub        string
	Purpose    string
	TokenHash  string
	ExpiresAt  int64
	ConsumedAt *string
	CreatedAt  string
}

// AccountTokenSummary is metadata for tracking UIs; it never includes the
// token or its digest.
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
	TokenHash string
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

func nullableString(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	v := value.String
	return &v
}

func (s *Store) InsertRefresh(ctx context.Context, row NewRefresh) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO refresh_tokens (jti, sub, family_id, token_hash, token_version, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		row.Jti, row.Sub, row.FamilyID, row.TokenHash, row.TokenVersion, row.ExpiresAt,
	)
	return err
}

func (s *Store) GetRefreshByHash(ctx context.Context, tokenHash string) (*RefreshTokenRow, error) {
	var (
		row      RefreshTokenRow
		replaced sql.NullString
		revoked  sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT jti, sub, family_id, token_hash, token_version, expires_at,
		   replaced_by_jti, revoked_at, created_at FROM refresh_tokens WHERE token_hash = ?`,
		tokenHash,
	).Scan(
		&row.Jti, &row.Sub, &row.FamilyID, &row.TokenHash, &row.TokenVersion, &row.ExpiresAt,
		&replaced, &revoked, &row.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.ReplacedByJti = nullableString(replaced)
	row.RevokedAt = nullableString(revoked)
	return &row, nil
}

// RotateRefreshToken marks oldJti replaced by newRow in one immediate
// transaction. It returns false when oldJti was already rotated/revoked (a
// concurrent refresh won), so the caller can treat the loser as reuse
// instead of minting a second live token in the same family.
func (s *Store) RotateRefreshToken(ctx context.Context, oldJti string, newRow NewRefresh) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx,
		`UPDATE refresh_tokens SET replaced_by_jti = ?, revoked_at = `+updatedAt+`
		 WHERE jti = ? AND revoked_at IS NULL`,
		newRow.Jti, oldJti,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed != 1 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO refresh_tokens (jti, sub, family_id, token_hash, token_version, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		newRow.Jti, newRow.Sub, newRow.FamilyID, newRow.TokenHash, newRow.TokenVersion, newRow.ExpiresAt,
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) RevokeRefreshFamily(ctx context.Context, familyID string) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE refresh_tokens SET revoked_at = `+updatedAt+` WHERE family_id = ? AND revoked_at IS NULL`,
		familyID,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) RevokeRefreshFamilyForUser(ctx context.Context, sub, familyID string) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE refresh_tokens SET revoked_at = `+updatedAt+`
		 WHERE sub = ? AND family_id = ? AND revoked_at IS NULL`,
		sub, familyID,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) RevokeAllRefreshTokens(ctx context.Context, sub string) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE refresh_tokens SET revoked_at = `+updatedAt+` WHERE sub = ? AND revoked_at IS NULL`,
		sub,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) PruneExpiredRefreshTokens(ctx context.Context, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM refresh_tokens WHERE expires_at <= ?", now)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) ListActiveSessions(ctx context.Context, sub string, now int64) ([]SessionSummary, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT jti, family_id, token_version, expires_at, created_at FROM refresh_tokens
		 WHERE sub = ? AND revoked_at IS NULL AND expires_at > ? ORDER BY created_at DESC`,
		sub, now,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byFamily := map[string]SessionSummary{}
	order := []string{}
	for rows.Next() {
		var item SessionSummary
		if err := rows.Scan(&item.Jti, &item.FamilyID, &item.TokenVersion, &item.ExpiresAt, &item.CreatedAt); err != nil {
			return nil, err
		}
		// Rotation revokes predecessors, so normally one live row per family;
		// dedupe defensively, keeping the newest (rows are newest first).
		if _, seen := byFamily[item.FamilyID]; !seen {
			byFamily[item.FamilyID] = item
			order = append(order, item.FamilyID)
		}
	}
	sessions := make([]SessionSummary, 0, len(order))
	for _, family := range order {
		sessions = append(sessions, byFamily[family])
	}
	return sessions, rows.Err()
}

// HasActiveRefreshFamily reports whether the family still has a live
// (unrevoked, unexpired) refresh token.
func (s *Store) HasActiveRefreshFamily(ctx context.Context, sub, familyID string, now int64) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM refresh_tokens
		 WHERE sub = ? AND family_id = ? AND revoked_at IS NULL AND expires_at > ? LIMIT 1`,
		sub, familyID, now,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) CountRefreshTokens(ctx context.Context, now int64) (total, active int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM refresh_tokens").Scan(&total); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM refresh_tokens WHERE revoked_at IS NULL AND expires_at > ?", now,
	).Scan(&active)
	return total, active, err
}

func (s *Store) RevokeTokenJti(ctx context.Context, jti, sub string, expiresAt int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO revoked_tokens (jti, sub, expires_at) VALUES (?, ?, ?)
		 ON CONFLICT(jti) DO NOTHING`,
		jti, sub, expiresAt,
	)
	return err
}

// IsTokenRevoked reports whether the jti is on the denylist. A store failure
// is returned rather than collapsed into "not revoked", so an outage cannot
// silently re-enable a revoked token.
func (s *Store) IsTokenRevoked(ctx context.Context, jti string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM revoked_tokens WHERE jti = ?", jti).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) PruneRevokedTokens(ctx context.Context, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx, "DELETE FROM revoked_tokens WHERE expires_at <= ?", now)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// IssueAccountToken stores a token and consumes every older unconsumed token
// of the same purpose for the user, atomically.
func (s *Store) IssueAccountToken(ctx context.Context, row NewAccountToken) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = `+updatedAt+`
		 WHERE sub = ? AND purpose = ? AND consumed_at IS NULL`,
		row.Sub, row.Purpose,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO account_tokens (jti, sub, purpose, token_hash, expires_at)
		 VALUES (?, ?, ?, ?, ?)`,
		row.Jti, row.Sub, row.Purpose, row.TokenHash, row.ExpiresAt,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetAccountTokenByHash(ctx context.Context, tokenHash string) (*AccountTokenRow, error) {
	var (
		row      AccountTokenRow
		purpose  string
		consumed sql.NullString
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT jti, sub, purpose, token_hash, expires_at, consumed_at, created_at
		 FROM account_tokens WHERE token_hash = ?`,
		tokenHash,
	).Scan(&row.Jti, &row.Sub, &purpose, &row.TokenHash, &row.ExpiresAt, &consumed, &row.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.Purpose = purpose
	row.ConsumedAt = nullableString(consumed)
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
			consumed sql.NullString
		)
		if err := rows.Scan(&item.Jti, &item.Purpose, &item.ExpiresAt, &consumed, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.ConsumedAt = nullableString(consumed)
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

func (s *Store) ConsumeAccountToken(ctx context.Context, jti string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE account_tokens SET consumed_at = `+updatedAt+` WHERE jti = ? AND consumed_at IS NULL`,
		jti,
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
		"INSERT INTO audit_events (sub, type, metadata, ip) VALUES (?, ?, ?, ?)",
		sub, typ, payload, ip,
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
		)
		if err := rows.Scan(&event.ID, &sub, &event.Type, &metadata, &ip, &event.CreatedAt); err != nil {
			return nil, err
		}
		event.Sub = nullableString(sub)
		event.IP = nullableString(ip)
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

func (s *Store) PruneEventsOlderThan(ctx context.Context, days int) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM audit_events WHERE created_at <= strftime('%Y-%m-%dT%H:%M:%fZ','now', ?)",
		"-"+strconv.Itoa(days)+" days",
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
