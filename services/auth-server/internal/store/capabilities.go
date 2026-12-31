package store

import (
	"context"
	"database/sql"
	"errors"
)

type CapabilityPurpose struct {
	Name                 string   `json:"name"`
	Audience             string   `json:"audience"`
	Description          string   `json:"description"`
	DefaultTTLSeconds    int      `json:"defaultTtlSeconds"`
	MaxTTLSeconds        int      `json:"maxTtlSeconds"`
	ClaimSchema          string   `json:"claimSchema"`
	Revocable            bool     `json:"revocable"`
	RequireIntrospection bool     `json:"requireIntrospection"`
	MaxMintsPerMinute    int      `json:"maxMintsPerMinute"`
	Enabled              bool     `json:"enabled"`
	CreatedAt            string   `json:"createdAt"`
	UpdatedAt            string   `json:"updatedAt"`
	ServiceMinters       []string `json:"serviceMinters"`
	SessionMinters       []string `json:"sessionMinters"`
}

type UpsertPurpose struct {
	Name                 string
	Audience             string
	Description          string
	DefaultTTLSeconds    int
	MaxTTLSeconds        int
	ClaimSchema          string
	Revocable            bool
	RequireIntrospection bool
	MaxMintsPerMinute    int
	Enabled              bool
	ServiceMinters       []string
	SessionMinters       []string
}

func scanPurpose(row rowScanner) (*CapabilityPurpose, error) {
	var (
		p       CapabilityPurpose
		revoc   int
		intro   int
		enabled int
		created int64
		updated int64
	)
	if err := row.Scan(
		&p.Name, &p.Audience, &p.Description, &p.DefaultTTLSeconds, &p.MaxTTLSeconds,
		&p.ClaimSchema, &revoc, &intro, &p.MaxMintsPerMinute, &enabled, &created, &updated,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	p.Revocable = revoc == 1
	p.RequireIntrospection = intro == 1
	p.Enabled = enabled == 1
	p.CreatedAt = formatTimestamp(created)
	p.UpdatedAt = formatTimestamp(updated)
	p.ServiceMinters = []string{}
	p.SessionMinters = []string{}
	return &p, nil
}

const purposeColumns = `name, audience, description, default_ttl_seconds,
	max_ttl_seconds, claim_schema, revocable, require_introspection,
	max_mints_per_minute, enabled, created_at, updated_at`

func (s *Store) GetPurpose(ctx context.Context, name string) (*CapabilityPurpose, error) {
	purpose, err := scanPurpose(s.db.QueryRowContext(ctx,
		`SELECT `+purposeColumns+` FROM capability_purposes WHERE name = ?`, name,
	))
	if err != nil || purpose == nil {
		return purpose, err
	}
	if err := s.loadPurposeMinters(ctx, purpose); err != nil {
		return nil, err
	}
	return purpose, nil
}

func (s *Store) loadPurposeMinters(ctx context.Context, purpose *CapabilityPurpose) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT client_id FROM capability_purpose_minters WHERE purpose = ? ORDER BY client_id`,
		purpose.Name,
	)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		purpose.ServiceMinters = append(purpose.ServiceMinters, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	sessionRows, err := s.db.QueryContext(ctx,
		`SELECT client_id FROM capability_purpose_session_minters WHERE purpose = ? ORDER BY client_id`,
		purpose.Name,
	)
	if err != nil {
		return err
	}
	defer func() { _ = sessionRows.Close() }()
	for sessionRows.Next() {
		var id string
		if err := sessionRows.Scan(&id); err != nil {
			return err
		}
		purpose.SessionMinters = append(purpose.SessionMinters, id)
	}
	return sessionRows.Err()
}

func (s *Store) ListPurposes(ctx context.Context) ([]CapabilityPurpose, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+purposeColumns+` FROM capability_purposes ORDER BY name`,
	)
	if err != nil {
		return nil, err
	}
	purposes := []CapabilityPurpose{}
	for rows.Next() {
		purpose, err := scanPurpose(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		purposes = append(purposes, *purpose)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	for i := range purposes {
		if err := s.loadPurposeMinters(ctx, &purposes[i]); err != nil {
			return nil, err
		}
	}
	return purposes, nil
}

func (s *Store) UpsertPurpose(ctx context.Context, input UpsertPurpose, now int64) (*CapabilityPurpose, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	revoc, intro, enabled := 0, 0, 0
	if input.Revocable {
		revoc = 1
	}
	if input.RequireIntrospection {
		intro = 1
	}
	if input.Enabled {
		enabled = 1
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO capability_purposes (
		   name, audience, description, default_ttl_seconds, max_ttl_seconds,
		   claim_schema, revocable, require_introspection, max_mints_per_minute,
		   enabled, created_at, updated_at
		 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
		   audience = excluded.audience, description = excluded.description,
		   default_ttl_seconds = excluded.default_ttl_seconds,
		   max_ttl_seconds = excluded.max_ttl_seconds,
		   claim_schema = excluded.claim_schema, revocable = excluded.revocable,
		   require_introspection = excluded.require_introspection,
		   max_mints_per_minute = excluded.max_mints_per_minute,
		   enabled = excluded.enabled, updated_at = excluded.updated_at`,
		input.Name, input.Audience, input.Description, input.DefaultTTLSeconds,
		input.MaxTTLSeconds, input.ClaimSchema, revoc, intro,
		input.MaxMintsPerMinute, enabled, now, now,
	); err != nil {
		return nil, err
	}
	if err := replaceMinters(ctx, tx, "capability_purpose_minters", input.Name, input.ServiceMinters); err != nil {
		return nil, err
	}
	if err := replaceMinters(ctx, tx, "capability_purpose_session_minters", input.Name, input.SessionMinters); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetPurpose(ctx, input.Name)
}

func replaceMinters(ctx context.Context, tx *sql.Tx, table, purpose string, clients []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE purpose = ?`, purpose); err != nil {
		return err
	}
	for _, clientID := range clients {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO `+table+` (purpose, client_id) VALUES (?, ?)`,
			purpose, clientID,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SetPurposeMinters(ctx context.Context, name string, service, session []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := replaceMinters(ctx, tx, "capability_purpose_minters", name, service); err != nil {
		return err
	}
	if err := replaceMinters(ctx, tx, "capability_purpose_session_minters", name, session); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeletePurpose(ctx context.Context, name string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM capability_purposes WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) IsServiceMinter(ctx context.Context, purpose, clientID string) (bool, error) {
	return s.exists(ctx,
		`SELECT 1 FROM capability_purpose_minters WHERE purpose = ? AND client_id = ?`,
		purpose, clientID,
	)
}

func (s *Store) IsSessionMinter(ctx context.Context, purpose, clientID string) (bool, error) {
	return s.exists(ctx,
		`SELECT 1 FROM capability_purpose_session_minters WHERE purpose = ? AND client_id = ?`,
		purpose, clientID,
	)
}

func (s *Store) exists(ctx context.Context, query string, args ...any) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

type RevokedCapability struct {
	JTI       string  `json:"jti"`
	Purpose   string  `json:"purpose"`
	ClientID  string  `json:"clientId"`
	Sub       string  `json:"sub"`
	ExpiresAt int64   `json:"expiresAt"`
	RevokedAt string  `json:"revokedAt"`
	Reason    *string `json:"reason"`
}

func (s *Store) RevokeCapability(ctx context.Context, jti, purpose, clientID, sub string, expiresAt int64, reason *string, now int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO revoked_capabilities (jti, purpose, client_id, sub, expires_at, revoked_at, reason)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(jti) DO NOTHING`,
		jti, purpose, clientID, sub, expiresAt, now, reason,
	)
	return err
}

func (s *Store) IsCapabilityRevoked(ctx context.Context, jti string) (bool, error) {
	return s.exists(ctx, `SELECT 1 FROM revoked_capabilities WHERE jti = ?`, jti)
}

func (s *Store) PruneRevokedCapabilities(ctx context.Context, now int64) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM revoked_capabilities WHERE expires_at <= ?`, now)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) CountPurposes(ctx context.Context) (total, enabled int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM capability_purposes").Scan(&total); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM capability_purposes WHERE enabled = 1").Scan(&enabled)
	return total, enabled, err
}
