package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Client struct {
	ClientID      string              `json:"clientId"`
	Name          string              `json:"name"`
	Kind          string              `json:"kind"`
	Enabled       bool                `json:"enabled"`
	CanIntrospect bool                `json:"canIntrospect"`
	CreatedAt     string              `json:"createdAt"`
	UpdatedAt     string              `json:"updatedAt"`
	Audiences     []string            `json:"audiences"`
	Scopes        map[string][]string `json:"scopes"`
}

type UpsertClient struct {
	ClientID      string
	Name          string
	Kind          string
	Enabled       bool
	CanIntrospect bool
	Audiences     []string
	Scopes        map[string][]string
}

type ClientSecret struct {
	ID        string  `json:"secretId"`
	ClientID  string  `json:"clientId"`
	CreatedAt string  `json:"createdAt"`
	ExpiresAt *int64  `json:"expiresAt"`
	RevokedAt *string `json:"revokedAt"`
}

func scanClient(row rowScanner) (*Client, error) {
	var (
		c       Client
		created time.Time
		updated time.Time
	)
	if err := row.Scan(&c.ClientID, &c.Name, &c.Kind, &c.Enabled, &c.CanIntrospect, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	c.CreatedAt = formatTime(created)
	c.UpdatedAt = formatTime(updated)
	c.Audiences = []string{}
	c.Scopes = map[string][]string{}
	return &c, nil
}

func (s *Store) GetClient(ctx context.Context, clientID string) (*Client, error) {
	client, err := scanClient(s.db.QueryRowContext(ctx,
		`SELECT client_id, name, kind, enabled, can_introspect, created_at, updated_at
		 FROM clients WHERE client_id = $1`, clientID,
	))
	if err != nil || client == nil {
		return client, err
	}
	if err := s.loadClientPolicy(ctx, client); err != nil {
		return nil, err
	}
	return client, nil
}

func (s *Store) loadClientPolicy(ctx context.Context, client *Client) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT audience FROM client_audiences WHERE client_id = $1 ORDER BY audience`,
		client.ClientID,
	)
	if err != nil {
		return err
	}
	for rows.Next() {
		var audience string
		if err := rows.Scan(&audience); err != nil {
			_ = rows.Close()
			return err
		}
		client.Audiences = append(client.Audiences, audience)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	scopeRows, err := s.db.QueryContext(ctx,
		`SELECT audience, scope FROM client_scopes WHERE client_id = $1 ORDER BY audience, scope`,
		client.ClientID,
	)
	if err != nil {
		return err
	}
	defer func() { _ = scopeRows.Close() }()
	for scopeRows.Next() {
		var audience, scope string
		if err := scopeRows.Scan(&audience, &scope); err != nil {
			return err
		}
		client.Scopes[audience] = append(client.Scopes[audience], scope)
	}
	return scopeRows.Err()
}

func (s *Store) ListClients(ctx context.Context) ([]Client, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT client_id, name, kind, enabled, can_introspect, created_at, updated_at
		 FROM clients ORDER BY client_id`,
	)
	if err != nil {
		return nil, err
	}
	clients := []Client{}
	for rows.Next() {
		client, err := scanClient(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		clients = append(clients, *client)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	for i := range clients {
		if err := s.loadClientPolicy(ctx, &clients[i]); err != nil {
			return nil, err
		}
	}
	return clients, nil
}

// UpsertClient replaces the client row and its audience/scope policy in one
// transaction. It is idempotent for seed jobs.
func (s *Store) UpsertClient(ctx context.Context, input UpsertClient) (*Client, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setTxTimeouts(ctx, tx, false); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO clients (client_id, name, kind, enabled, can_introspect, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, date_trunc('second', now()), date_trunc('second', now()))
		 ON CONFLICT(client_id) DO UPDATE SET
		   name = excluded.name, kind = excluded.kind, enabled = excluded.enabled,
		   can_introspect = excluded.can_introspect, updated_at = date_trunc('second', now())`,
		input.ClientID, input.Name, input.Kind, input.Enabled, input.CanIntrospect,
	); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM client_audiences WHERE client_id = $1`, input.ClientID); err != nil {
		return nil, err
	}
	for _, audience := range input.Audiences {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO client_audiences (client_id, audience) VALUES ($1, $2)`,
			input.ClientID, audience,
		); err != nil {
			return nil, err
		}
		for _, scope := range input.Scopes[audience] {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO client_scopes (client_id, audience, scope) VALUES ($1, $2, $3)`,
				input.ClientID, audience, scope,
			); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetClient(ctx, input.ClientID)
}

func (s *Store) ClientAllows(ctx context.Context, clientID, audience, scope string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM client_scopes WHERE client_id = $1 AND audience = $2 AND scope = $3 LIMIT 1`,
		clientID, audience, scope,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) CreateClientSecret(ctx context.Context, id, clientID, hash string, expiresAt *int64) error {
	var expires any
	if expiresAt != nil {
		expires = time.Unix(*expiresAt, 0).UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO client_secrets (id, client_id, secret_hash, created_at, expires_at)
		 VALUES ($1, $2, $3, date_trunc('second', now()), $4)`,
		id, clientID, hash, expires,
	)
	return err
}

// ResolveClientSecret returns the enabled client for a live secret hash, using
// database time for expiry admission.
func (s *Store) ResolveClientSecret(ctx context.Context, hash string) (*Client, error) {
	client, err := scanClient(s.db.QueryRowContext(ctx,
		`SELECT c.client_id, c.name, c.kind, c.enabled, c.can_introspect, c.created_at, c.updated_at
		 FROM client_secrets s
		 JOIN clients c ON c.client_id = s.client_id
		 WHERE s.secret_hash = $1 AND s.revoked_at IS NULL
		   AND (s.expires_at IS NULL OR s.expires_at > now())
		   AND c.enabled = TRUE`,
		hash,
	))
	if err != nil || client == nil {
		return client, err
	}
	return client, nil
}

func (s *Store) ListClientSecrets(ctx context.Context, clientID string) ([]ClientSecret, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, client_id, created_at, expires_at, revoked_at
		 FROM client_secrets WHERE client_id = $1 ORDER BY created_at DESC, id DESC`,
		clientID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []ClientSecret{}
	for rows.Next() {
		var (
			item    ClientSecret
			created time.Time
			expires sql.NullTime
			revoked sql.NullTime
		)
		if err := rows.Scan(&item.ID, &item.ClientID, &created, &expires, &revoked); err != nil {
			return nil, err
		}
		item.CreatedAt = formatTime(created)
		item.ExpiresAt = nullableTimeEpoch(expires)
		item.RevokedAt = nullableTimeString(revoked)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) RevokeClientSecret(ctx context.Context, clientID, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE client_secrets SET revoked_at = now()
		 WHERE id = $1 AND client_id = $2 AND revoked_at IS NULL`,
		id, clientID,
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

func (s *Store) CountClients(ctx context.Context) (total, enabled int, err error) {
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM clients").Scan(&total); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM clients WHERE enabled = TRUE").Scan(&enabled)
	return total, enabled, err
}
