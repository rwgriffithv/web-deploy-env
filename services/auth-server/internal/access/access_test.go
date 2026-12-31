package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/jwt"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/testdb"
)

type deps struct {
	dsn     string
	db      *store.Store
	policy  *settings.Store
	manager *keys.Manager
	client  *store.Client
	user    *store.UserRecord
}

func testDeps(t *testing.T) *deps {
	t.Helper()
	dir := t.TempDir()
	dsn := testdb.DSN(t)
	db, err := store.Open(context.Background(), store.Options{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(context.Background(), db, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := keys.Open(filepath.Join(dir, "keys"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := db.UpsertClient(context.Background(), store.UpsertClient{
		ClientID: "app", Name: "App", Kind: "first_party", Enabled: true,
		Audiences: []string{"app"}, Scopes: map[string][]string{"app": {"profile:read", "profile:write"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	user, err := db.InsertUser(context.Background(), store.NewUser{
		Sub: "sub-alice", Username: "alice", Name: "Alice", PasswordHash: "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA",
	})
	if err != nil {
		t.Fatal(err)
	}
	return &deps{dsn: dsn, db: db, policy: policy, manager: manager, client: client, user: user}
}

func (d *deps) execSQL(t *testing.T, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("pgx", d.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (d *deps) nowUnix(t *testing.T) int64 {
	t.Helper()
	db, err := sql.Open("pgx", d.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var now int64
	if err := db.QueryRow(`SELECT EXTRACT(EPOCH FROM now())::bigint`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

func errStatus(t *testing.T, err error) (int, string) {
	t.Helper()
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected apierr, got %v", err)
	}
	return apiErr.Status, apiErr.Message
}

func scopeNames(n int) []string {
	scopes := make([]string, n)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("scope:%d", i)
	}
	return scopes
}

func TestSessionLifecycle(t *testing.T) {
	d := testDeps(t)
	ctx := context.Background()
	now := time.Now()
	agent := "test-agent"
	ip := "198.51.100.7"

	raw, record, err := CreateSession(ctx, d.db, d.policy, d.client, d.user, &agent, &ip, now)
	if err != nil {
		t.Fatal(err)
	}
	if raw == "" || record == nil || record.ID == "" {
		t.Fatalf("session = %q %+v", raw, record)
	}
	if record.IdleExpiresAt != record.CreatedAt+1_800 || record.AbsoluteExpiresAt != record.CreatedAt+43_200 {
		t.Fatalf("session expiry: %+v", record)
	}
	if record.UserAgent == nil || *record.UserAgent != agent || record.ClientIP == nil || *record.ClientIP != ip {
		t.Fatalf("session metadata: %+v", record)
	}

	session, err := ResolveSession(ctx, d.db, d.policy, raw, now.Add(time.Minute))
	if err != nil || session == nil || session.User.Sub != d.user.Sub || session.Client.ClientID != "app" {
		t.Fatalf("resolve session: %+v %v", session, err)
	}
	if byID, err := ResolveSessionByID(ctx, d.db, record.ID, now.Add(time.Minute)); err != nil || byID == nil {
		t.Fatalf("resolve by id: %v", err)
	}

	if _, err := ResolveSession(ctx, d.db, d.policy, "not-a-session", now); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("unknown token = %v", err)
	}
	if _, err := ResolveSession(ctx, d.db, d.policy, "", now); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("empty token = %v", err)
	}

	rawExpired, expiredRecord, err := CreateSession(ctx, d.db, d.policy, d.client, d.user, nil, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	d.execSQL(t, `UPDATE sessions
		SET idle_expires_at = now() - interval '1 second',
		    absolute_expires_at = now() - interval '1 second'
		WHERE id = $1`, expiredRecord.ID)
	if _, err := ResolveSessionByID(ctx, d.db, expiredRecord.ID, now); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("expired session by id = %v", err)
	}
	if _, err := ResolveSession(ctx, d.db, d.policy, rawExpired, now); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("expired session = %v", err)
	}

	if _, err := d.db.RevokeSession(ctx, d.user.Sub, record.ID, "logout"); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSession(ctx, d.db, d.policy, raw, now.Add(time.Minute)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("revoked session = %v", err)
	}
}

func TestSessionHonorsAccountAndClientState(t *testing.T) {
	d := testDeps(t)
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)

	raw, record, err := CreateSession(ctx, d.db, d.policy, d.client, d.user, nil, nil, now)
	if err != nil {
		t.Fatal(err)
	}

	// Banning the account invalidates the session.
	if _, err := d.db.BanUser(ctx, d.user.Sub, 3600, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSession(ctx, d.db, d.policy, raw, now.Add(time.Minute)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("banned account = %v", err)
	}
	if _, err := d.db.UnbanUser(ctx, d.user.Sub); err != nil {
		t.Fatal(err)
	}

	// Disabling the client invalidates the session.
	disabled, err := d.db.UpsertClient(ctx, store.UpsertClient{
		ClientID: "app", Name: "App", Kind: "first_party", Enabled: false,
		Audiences: []string{"app"}, Scopes: map[string][]string{"app": {"profile:read"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Enabled {
		t.Fatal("client should be disabled")
	}
	if _, err := ResolveSession(ctx, d.db, d.policy, raw, now.Add(time.Minute)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("disabled client = %v", err)
	}
	if _, err := ResolveSessionByID(ctx, d.db, record.ID, now.Add(time.Minute)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("disabled client by id = %v", err)
	}

	// Re-enabling the same client as a service client must not revive a
	// browser session: sessions belong to first-party clients.
	if _, err := d.db.UpsertClient(ctx, store.UpsertClient{
		ClientID: "app", Name: "App", Kind: "service", Enabled: true,
		Audiences: []string{"app"}, Scopes: map[string][]string{"app": {"profile:read"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSession(ctx, d.db, d.policy, raw, now.Add(time.Minute)); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("service client session = %v", err)
	}
}

func TestSessionStoreErrorsAreNotInvalidSession(t *testing.T) {
	d := testDeps(t)
	now := time.Unix(1_700_000_000, 0)
	raw, _, err := CreateSession(context.Background(), d.db, d.policy, d.client, d.user, nil, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSession(context.Background(), d.db, d.policy, raw, now); err == nil || errors.Is(err, ErrInvalidSession) {
		t.Fatalf("a store failure must not be reported as an invalid session: %v", err)
	}
}

func TestMintAccessToken(t *testing.T) {
	d := testDeps(t)
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	_, record, err := CreateSession(ctx, d.db, d.policy, d.client, d.user, nil, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	session, err := ResolveSessionByID(ctx, d.db, record.ID, now)
	if err != nil {
		t.Fatal(err)
	}

	minted, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "app", []string{"profile:read"}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if minted.SessionID != record.ID || minted.Audience != "app" || minted.ExpiresAt != now.Unix()+900 {
		t.Fatalf("minted: %+v", minted)
	}
	claims, err := jwt.Verify(d.manager, minted.Token, jwt.VerifyOptions{
		Issuer: "https://auth.test", Audience: "app", TokenUse: "access", Typ: "at+jwt",
		Leeway: 60, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != d.user.Sub || claims.ClientID != "app" || claims.SessionID != record.ID ||
		claims.Scope != "profile:read" {
		t.Fatalf("claims: %+v", claims)
	}

	ttl := 300
	if _, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "app", []string{"profile:read"}, &ttl, now); err != nil {
		t.Fatal(err)
	}
	low := 59
	if _, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "app", []string{"profile:read"}, &low, now); err != nil {
		if status, message := errStatus(t, err); status != 400 || message != "invalid_ttl" {
			t.Fatalf("low ttl = %d %s", status, message)
		}
	} else {
		t.Fatal("a TTL below 60 seconds must be rejected")
	}
	high := 901
	if _, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "app", []string{"profile:read"}, &high, now); err != nil {
		if status, message := errStatus(t, err); status != 400 || message != "invalid_ttl" {
			t.Fatalf("high ttl = %d %s", status, message)
		}
	} else {
		t.Fatal("a TTL above the access TTL must be rejected")
	}

	if _, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "app", scopeNames(MaxScopesPerToken+1), nil, now); err != nil {
		if status, message := errStatus(t, err); status != 400 || message != "too_many_scopes" {
			t.Fatalf("direct over-limit scopes = %d %s", status, message)
		}
	} else {
		t.Fatal("MintAccessToken must reject over-limit scopes even for direct callers")
	}

	if _, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "app", []string{"admin"}, nil, now); err != nil {
		if status, message := errStatus(t, err); status != 403 || message != "scope_not_allowed" {
			t.Fatalf("disallowed scope = %d %s", status, message)
		}
	} else {
		t.Fatal("an unregistered scope must be rejected")
	}
	if _, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "other", []string{"profile:read"}, nil, now); err != nil {
		if status, message := errStatus(t, err); status != 403 || message != "scope_not_allowed" {
			t.Fatalf("disallowed audience = %d %s", status, message)
		}
	} else {
		t.Fatal("an unregistered audience must be rejected")
	}
	if _, err := MintAccessToken(ctx, d.db, d.policy, d.manager, "https://auth.test",
		session, "", []string{"profile:read"}, nil, now); err != nil {
		if status, message := errStatus(t, err); status != 400 || message != "invalid_audience" {
			t.Fatalf("empty audience = %d %s", status, message)
		}
	} else {
		t.Fatal("an empty audience must be rejected")
	}
}

func TestAccountTokens(t *testing.T) {
	d := testDeps(t)
	ctx := context.Background()
	now := time.Now()

	before := d.nowUnix(t)
	raw, expiresAt, err := IssueAccountToken(ctx, d.db, d.policy, d.user, "password_reset", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	after := d.nowUnix(t)
	if expiresAt < before+3_598 || expiresAt > after+3_602 {
		t.Fatalf("expiresAt = %d, want ~3600s after database now (%d..%d)", expiresAt, before, after)
	}
	jti, user, err := ResolveAccountToken(ctx, d.db, raw, "password_reset", now)
	if err != nil || user == nil || user.Sub != d.user.Sub || jti == "" {
		t.Fatalf("resolve account token: %q %+v %v", jti, user, err)
	}
	if _, _, err := ResolveAccountToken(ctx, d.db, raw, "verify", now); err != nil {
		if status, message := errStatus(t, err); status != 401 || message != "invalid_token" {
			t.Fatalf("wrong purpose = %d %s", status, message)
		}
	} else {
		t.Fatal("a token must not resolve for another purpose")
	}
	if consumed, err := d.db.ConsumeAccountToken(ctx, jti); err != nil || !consumed {
		t.Fatalf("consume: %v %v", consumed, err)
	}
	if _, _, err := ResolveAccountToken(ctx, d.db, raw, "password_reset", now); err != nil {
		if status, message := errStatus(t, err); status != 401 || message != "invalid_token" {
			t.Fatalf("consumed token = %d %s", status, message)
		}
	} else {
		t.Fatal("a consumed token must not resolve")
	}

	short := 60
	expiring, _, err := IssueAccountToken(ctx, d.db, d.policy, d.user, "verify", &short, now)
	if err != nil {
		t.Fatal(err)
	}
	d.execSQL(t, `UPDATE account_tokens
		SET expires_at = now() - interval '1 second'
		WHERE sub = $1 AND purpose = 'verify'`, d.user.Sub)
	if _, _, err := ResolveAccountToken(ctx, d.db, expiring, "verify", now); err == nil {
		t.Fatal("expired token must not resolve")
	}
}

func TestNormalizeScopes(t *testing.T) {
	scopes, err := NormalizeScopes([]string{" profile:read ", "profile:read", "profile:write"})
	if err != nil || len(scopes) != 2 || scopes[0] != "profile:read" || scopes[1] != "profile:write" {
		t.Fatalf("normalize = %v %v", scopes, err)
	}
	if _, err := NormalizeScopes(nil); err == nil {
		t.Fatal("an empty scope list must be rejected")
	}
	if _, err := NormalizeScopes([]string{" "}); err == nil {
		t.Fatal("blank scopes must be rejected")
	}
	long := ""
	for len(long) <= 128 {
		long += "x"
	}
	if _, err := NormalizeScopes([]string{long}); err == nil {
		t.Fatal("scopes over 128 characters must be rejected")
	}
	atLimit := scopeNames(MaxScopesPerToken)
	if normalized, err := NormalizeScopes(atLimit); err != nil || len(normalized) != MaxScopesPerToken {
		t.Fatalf("scope limit = %d %v", len(normalized), err)
	}
	overLimit := scopeNames(MaxScopesPerToken + 1)
	if _, err := NormalizeScopes(overLimit); err != nil {
		if status, message := errStatus(t, err); status != 400 || message != "too_many_scopes" {
			t.Fatalf("over-limit scopes = %d %s", status, message)
		}
	} else {
		t.Fatal("scope sets over the limit must be rejected")
	}
}
