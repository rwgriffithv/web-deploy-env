package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

const (
	testHashA = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA"
	testHashB = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaDI"
	testHashC = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaDM"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenCreatesPrivateParentDirectory(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "db", "auth.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	info, err := os.Stat(filepath.Dir(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o007 != 0 {
		t.Fatalf("db parent directory mode = %#o, has world bits", perm)
	}
}

func TestDatabaseFilesHaveNoWorldBitsWithUmask007(t *testing.T) {
	if os.Getenv("AUTH_UMASK_HELPER") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDatabaseFilesHaveNoWorldBitsWithUmask007$")
		cmd.Env = append(os.Environ(), "AUTH_UMASK_HELPER=1")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("umask helper failed: %v\n%s", err, output)
		}
		return
	}
	syscall.Umask(0o007)
	dir := filepath.Join(t.TempDir(), "db")
	s, err := Open(filepath.Join(dir, "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.SetSetting(context.Background(), "umask_mode_check", "1", 1_000); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o770 {
		t.Fatalf("database directory mode = %o, want 0770", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Fatalf("sqlite file %s mode = %o has world bits", entry.Name(), info.Mode().Perm())
		}
		seen[entry.Name()] = true
	}
	for _, name := range []string{"auth.db", "auth.db-wal", "auth.db-shm"} {
		if !seen[name] {
			t.Fatalf("missing sqlite file %s in %v", name, entries)
		}
	}
}

func seedUser(t *testing.T, s *Store, username string) *UserRecord {
	t.Helper()
	user, err := s.InsertUser(context.Background(), NewUser{
		Sub: "sub-" + username, Username: username, Name: username, PasswordHash: testHashA,
	})
	if err != nil {
		t.Fatal(err)
	}
	return user
}

func seedClient(t *testing.T, s *Store, clientID, kind string, canIntrospect bool, audience string, scopes ...string) *Client {
	t.Helper()
	client, err := s.UpsertClient(context.Background(), UpsertClient{
		ClientID: clientID, Name: clientID, Kind: kind, Enabled: true,
		CanIntrospect: canIntrospect, Audiences: []string{audience},
		Scopes: map[string][]string{audience: scopes},
	}, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func seedSession(t *testing.T, s *Store, user *UserRecord, clientID, id string, created, idle, absolute int64) *SessionRecord {
	t.Helper()
	record := NewSession{
		ID: id, Sub: user.Sub, TokenHash: "hash-" + id,
		CreatedAt: created, LastSeenAt: created,
		IdleExpiresAt: idle, AbsoluteExpiresAt: absolute, ClientID: clientID,
	}
	if err := s.CreateSession(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetSessionByID(context.Background(), id)
	if err != nil || stored == nil {
		t.Fatalf("get session %s: %v", id, err)
	}
	return stored
}

func TestStoreHonorsCanceledContext(t *testing.T) {
	s := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.GetUserBySub(ctx, "missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetUserBySub error = %v, want context.Canceled", err)
	}
	if s.Ping(ctx) {
		t.Fatal("Ping with a canceled context succeeded")
	}
}

func TestUsers(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	if found, _ := s.GetUserBySub(context.Background(), user.Sub); found == nil || found.Username != "alice" {
		t.Fatal("get by sub")
	}
	if found, _ := s.GetUserByUsername(context.Background(), "ALICE"); found == nil || found.Sub != user.Sub {
		t.Fatal("username lookup is case-insensitive")
	}
	if found, _ := s.GetUserByUsername(context.Background(), "nobody"); found != nil {
		t.Fatal("unknown username is nil")
	}
	shaped := seedUser(t, s, "carol@example.com")
	if found, _ := s.GetUserByUsername(context.Background(), "CAROL@EXAMPLE.COM"); found == nil || found.Sub != shaped.Sub {
		t.Fatal("email-shaped usernames are allowed")
	}
	if _, err := s.InsertUser(context.Background(), NewUser{Sub: "dup", Username: "alice", Name: "A", PasswordHash: "x"}); !IsUniqueViolation(err) {
		t.Fatalf("duplicate username must be a unique violation, got %v", err)
	}

	// List filters and totals exclude soft-deleted accounts.
	seedUser(t, s, "alina")
	if items, _ := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10}); len(items) != 3 {
		t.Fatalf("list = %d", len(items))
	}
	if items, _ := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10, Q: "ali"}); len(items) != 2 {
		t.Fatalf("q filter = %d", len(items))
	}
	if total, _ := s.CountMatchingUsers(context.Background(), ListUsersOptions{Q: "ali"}); total != 2 {
		t.Fatalf("count = %d", total)
	}
	if items, _ := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10, Username: "ALICE"}); len(items) != 1 {
		t.Fatal("exact username filter")
	}
	if _, err := s.SoftDeleteUser(context.Background(), user.Sub, 2_000); err != nil {
		t.Fatal(err)
	}
	if items, _ := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10, Username: "alice"}); len(items) != 0 {
		t.Fatal("soft-deleted users are hidden")
	}
	if deleted, _ := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10, Deleted: true}); len(deleted) != 1 {
		t.Fatalf("deleted list = %d", len(deleted))
	}
}

func TestUserLifecycle(t *testing.T) {
	s := openTest(t)
	client := seedClient(t, s, "app", "first_party", false, "app", "profile:read")
	user := seedUser(t, s, "alice")

	name := "Alice A."
	updated, err := s.UpdateProfile(context.Background(), user.Sub, ProfilePatch{Name: &name}, 2_000)
	if err != nil || updated == nil || updated.Name != "Alice A." {
		t.Fatalf("update profile: %v", err)
	}

	seedSession(t, s, user, client.ClientID, "sid-1", 1_000, 2_000, 10_000)
	if err := s.SetPasswordAndRevoke(context.Background(), user.Sub, testHashB, 3_000); err != nil {
		t.Fatal(err)
	}
	after, _ := s.GetUserBySub(context.Background(), user.Sub)
	if after.PasswordHash != testHashB {
		t.Fatal("password change")
	}
	if session, _ := s.GetSessionByID(context.Background(), "sid-1"); session == nil || session.RevokedAt == nil {
		t.Fatal("password change must revoke sessions")
	}

	banned, _ := s.BanUser(context.Background(), user.Sub, 3_100, nil, 3_050)
	if !banned.IsBanned(3_099) || banned.IsBanned(3_100) {
		t.Fatal("ban is live until its timestamp")
	}
	if unbanned, _ := s.UnbanUser(context.Background(), user.Sub, 3_200); unbanned.IsBanned(3_201) {
		t.Fatal("unban clears the ban")
	}

	if deleted, _ := s.SoftDeleteUser(context.Background(), user.Sub, 4_000); !deleted {
		t.Fatal("soft delete")
	}
	if deleted, _ := s.SoftDeleteUser(context.Background(), user.Sub, 4_000); deleted {
		t.Fatal("second soft delete is a no-op")
	}
	if restored, _ := s.RestoreUser(context.Background(), user.Sub, 4_100); restored == nil || restored.DeletedAt != nil {
		t.Fatal("restore")
	}
	if restored, err := s.RestoreUser(context.Background(), user.Sub, 4_200); err != nil || restored != nil {
		t.Fatalf("restoring a live user must be a no-op, got %v %v", restored, err)
	}
	if _, err := s.SoftDeleteUser(context.Background(), user.Sub, 4_300); err != nil {
		t.Fatal(err)
	}
	if purged, _ := s.PurgeUser(context.Background(), user.Sub); !purged {
		t.Fatal("purge after soft delete")
	}
	if found, _ := s.GetUserBySub(context.Background(), user.Sub); found != nil {
		t.Fatal("purged user is gone")
	}
}

func TestSetPasswordAndRevoke(t *testing.T) {
	s := openTest(t)
	client := seedClient(t, s, "app", "first_party", false, "app", "profile:read")
	user := seedUser(t, s, "alice")
	seedSession(t, s, user, client.ClientID, "sid-1", 1_000, 2_000, 10_000)
	if err := s.IssueAccountToken(context.Background(), NewAccountToken{
		Jti: "token-1", Sub: user.Sub, Purpose: "password_reset",
		TokenHash: "reset-hash", ExpiresAt: 2_000_000,
	}, 1_000); err != nil {
		t.Fatal(err)
	}

	if err := s.SetPasswordAndRevoke(context.Background(), user.Sub, testHashB, 5_000); err != nil {
		t.Fatal(err)
	}
	after, err := s.GetUserBySub(context.Background(), user.Sub)
	if err != nil || after == nil {
		t.Fatalf("get user: %v", err)
	}
	if after.PasswordHash != testHashB {
		t.Fatal("password change must update the hash")
	}
	session, err := s.GetSessionByID(context.Background(), "sid-1")
	if err != nil || session == nil {
		t.Fatalf("get session: %v", err)
	}
	if session.RevokedAt == nil || session.RevokeReason == nil || *session.RevokeReason != "password_change" {
		t.Fatal("password change must revoke sessions")
	}
	reset, err := s.GetAccountTokenByHash(context.Background(), "reset-hash")
	if err != nil || reset == nil {
		t.Fatalf("get reset token: %v", err)
	}
	if reset.ConsumedAt == nil {
		t.Fatal("password change must consume outstanding reset tokens")
	}
}

func TestSetPasswordWithResetToken(t *testing.T) {
	s := openTest(t)
	client := seedClient(t, s, "app", "first_party", false, "app", "profile:read")
	user := seedUser(t, s, "alice")
	seedSession(t, s, user, client.ClientID, "sid-1", 1_000, 2_000, 10_000)
	if err := s.IssueAccountToken(context.Background(), NewAccountToken{
		Jti: "reset-1", Sub: user.Sub, Purpose: "password_reset",
		TokenHash: "reset-hash", ExpiresAt: 2_000_000,
	}, 1_000); err != nil {
		t.Fatal(err)
	}

	changed, err := s.SetPasswordWithResetToken(context.Background(), user.Sub, "other-token", testHashB, 5_000)
	if err != nil || changed {
		t.Fatalf("mismatched token: changed=%v err=%v", changed, err)
	}
	before, err := s.GetUserBySub(context.Background(), user.Sub)
	if err != nil || before == nil {
		t.Fatalf("get user: %v", err)
	}
	if before.PasswordHash != user.PasswordHash {
		t.Fatal("a rejected token must not change the password")
	}
	reset, err := s.GetAccountTokenByHash(context.Background(), "reset-hash")
	if err != nil || reset == nil || reset.ConsumedAt != nil {
		t.Fatalf("rejected token must stay unconsumed: %+v %v", reset, err)
	}

	changed, err = s.SetPasswordWithResetToken(context.Background(), user.Sub, "reset-1", testHashB, 5_100)
	if err != nil || !changed {
		t.Fatalf("reset: changed=%v err=%v", changed, err)
	}
	after, err := s.GetUserBySub(context.Background(), user.Sub)
	if err != nil || after == nil {
		t.Fatalf("get user: %v", err)
	}
	if after.PasswordHash != testHashB {
		t.Fatal("reset must update the password")
	}
	reset, err = s.GetAccountTokenByHash(context.Background(), "reset-hash")
	if err != nil || reset == nil || reset.ConsumedAt == nil {
		t.Fatalf("reset token must be consumed: %+v %v", reset, err)
	}
	if session, _ := s.GetSessionByID(context.Background(), "sid-1"); session == nil || session.RevokedAt == nil {
		t.Fatal("reset must revoke sessions")
	}

	changed, err = s.SetPasswordWithResetToken(context.Background(), user.Sub, "reset-1", testHashC, 5_200)
	if err != nil || changed {
		t.Fatalf("reused token: changed=%v err=%v", changed, err)
	}
	final, err := s.GetUserBySub(context.Background(), user.Sub)
	if err != nil || final == nil || final.PasswordHash != testHashB {
		t.Fatal("a reused token must not change the password again")
	}
}

func TestSessions(t *testing.T) {
	s := openTest(t)
	client := seedClient(t, s, "app", "first_party", false, "app", "profile:read")
	user := seedUser(t, s, "alice")
	base := int64(1_000_000)

	record := seedSession(t, s, user, client.ClientID, "sid-1", base, base+1_800, base+43_200)
	if record.TokenHash != "hash-sid-1" || record.ClientID != "app" {
		t.Fatalf("session: %+v", record)
	}
	if found, _ := s.GetSessionByTokenHash(context.Background(), "hash-sid-1"); found == nil || found.ID != "sid-1" {
		t.Fatal("lookup by token hash")
	}
	if found, _ := s.GetSessionByTokenHash(context.Background(), "missing"); found != nil {
		t.Fatal("unknown token hash is nil")
	}

	// Touching inside the interval is a no-op.
	if err := s.TouchSession(context.Background(), "sid-1", base+30, 1_800, 60); err != nil {
		t.Fatal(err)
	}
	if found, _ := s.GetSessionByID(context.Background(), "sid-1"); found.LastSeenAt != base {
		t.Fatalf("touch inside interval wrote last_seen_at = %d", found.LastSeenAt)
	}
	// A later touch extends idle but never beyond absolute.
	if err := s.TouchSession(context.Background(), "sid-1", base+120, 1_800, 60); err != nil {
		t.Fatal(err)
	}
	found, _ := s.GetSessionByID(context.Background(), "sid-1")
	if found.LastSeenAt != base+120 || found.IdleExpiresAt != base+1_920 {
		t.Fatalf("touch: %+v", found)
	}
	if err := s.TouchSession(context.Background(), "sid-1", base+1_900, 100_000, 60); err != nil {
		t.Fatal(err)
	}
	found, _ = s.GetSessionByID(context.Background(), "sid-1")
	if found.IdleExpiresAt != base+43_200 {
		t.Fatalf("idle expiry must cap at absolute, got %d", found.IdleExpiresAt)
	}

	seedSession(t, s, user, client.ClientID, "sid-2", base+200, base+2_000, base+43_200)
	if items, _ := s.ListSessions(context.Background(), user.Sub, base+300, false, 50, 0); len(items) != 2 {
		t.Fatalf("active sessions = %d", len(items))
	}
	if count, err := s.RevokeOtherSessions(context.Background(), user.Sub, "sid-1", "logout", base+300); err != nil || count != 1 {
		t.Fatalf("revoke others = %d %v", count, err)
	}
	if items, _ := s.ListSessions(context.Background(), user.Sub, base+300, false, 50, 0); len(items) != 1 || items[0].ID != "sid-1" {
		t.Fatalf("after revoke others: %+v", items)
	}
	if items, _ := s.ListSessions(context.Background(), user.Sub, base+300, true, 50, 0); len(items) != 2 {
		t.Fatalf("including revoked = %d", len(items))
	}
	if total, _ := s.CountSessionsForUser(context.Background(), user.Sub, base+300, true); total != 2 {
		t.Fatalf("count including revoked = %d", total)
	}
	if items, _ := s.ListSessions(context.Background(), user.Sub, base+300, true, 1, 1); len(items) != 1 || items[0].ID != "sid-1" {
		t.Fatalf("paginated revoked list: %+v", items)
	}

	if revoked, _ := s.RevokeSession(context.Background(), "other", "sid-1", "logout", base+400); revoked {
		t.Fatal("revoking another user's session must fail")
	}
	if revoked, _ := s.RevokeSession(context.Background(), user.Sub, "sid-1", "logout", base+400); !revoked {
		t.Fatal("revoke own session")
	}
	if revoked, _ := s.RevokeSession(context.Background(), user.Sub, "sid-1", "logout", base+401); revoked {
		t.Fatal("a revoked session must not revoke twice")
	}
	if count, _ := s.RevokeAllSessions(context.Background(), user.Sub, "admin_revoke_all", base+500); count != 0 {
		t.Fatalf("revoke all active = %d", count)
	}

	seedSession(t, s, user, client.ClientID, "sid-3", base+600, base+2_400, base+43_800)
	if count, _ := s.RevokeAllSessions(context.Background(), user.Sub, "admin_revoke_all", base+700); count != 1 {
		t.Fatalf("revoke all = %d", count)
	}
	total, active, err := s.CountSessions(context.Background(), base+800)
	if err != nil || total != 3 || active != 0 {
		t.Fatalf("counts = %d/%d %v", total, active, err)
	}
	seedSession(t, s, user, client.ClientID, "sid-expired", base+800, base+900, base+901)
	if pruned, _ := s.PruneSessions(context.Background(), base+1_000); pruned != 1 {
		t.Fatalf("prune = %d, want only the absolute-expired session", pruned)
	}
	if remaining, _ := s.ListSessions(context.Background(), user.Sub, base+1_000, true, 50, 0); len(remaining) != 3 {
		t.Fatalf("revoked history must survive until absolute expiry: %+v", remaining)
	}
	if pruned, _ := s.PruneSessions(context.Background(), base+50_000); pruned != 3 {
		t.Fatalf("prune after absolute expiry = %d", pruned)
	}
	if remaining, _ := s.ListSessions(context.Background(), user.Sub, base+50_000, true, 50, 0); len(remaining) != 0 {
		t.Fatalf("after absolute expiry: %+v", remaining)
	}
}

func TestClients(t *testing.T) {
	s := openTest(t)
	client := seedClient(t, s, "app", "first_party", false, "app", "profile:read", "profile:write")
	if !client.Enabled || client.CanIntrospect || client.Kind != "first_party" {
		t.Fatalf("client: %+v", client)
	}
	if len(client.Audiences) != 1 || len(client.Scopes["app"]) != 2 {
		t.Fatalf("client policy: %+v", client)
	}
	if allowed, _ := s.ClientAllows(context.Background(), "app", "app", "profile:read"); !allowed {
		t.Fatal("allowed scope")
	}
	if allowed, _ := s.ClientAllows(context.Background(), "app", "app", "admin"); allowed {
		t.Fatal("unregistered scope")
	}
	if allowed, _ := s.ClientAllows(context.Background(), "app", "other", "profile:read"); allowed {
		t.Fatal("unregistered audience")
	}

	seedClient(t, s, "worker", "service", true, "app", "service:call")
	clients, err := s.ListClients(context.Background())
	if err != nil || len(clients) != 2 {
		t.Fatalf("list clients = %d %v", len(clients), err)
	}
	for _, item := range clients {
		if len(item.Audiences) == 0 || len(item.Scopes) == 0 {
			t.Fatalf("list must include policy: %+v", item)
		}
	}

	if err := s.CreateClientSecret(context.Background(), "secret-1", "worker", "hash-1", 1_000, nil); err != nil {
		t.Fatal(err)
	}
	expires := int64(2_000)
	if err := s.CreateClientSecret(context.Background(), "secret-2", "worker", "hash-2", 1_000, &expires); err != nil {
		t.Fatal(err)
	}
	resolved, err := s.ResolveClientSecret(context.Background(), "hash-1", 1_500)
	if err != nil || resolved == nil || resolved.ClientID != "worker" {
		t.Fatalf("resolve secret: %+v %v", resolved, err)
	}
	if resolved, _ := s.ResolveClientSecret(context.Background(), "hash-2", 2_000); resolved != nil {
		t.Fatal("expired secret must not resolve")
	}
	secrets, err := s.ListClientSecrets(context.Background(), "worker")
	if err != nil || len(secrets) != 2 {
		t.Fatalf("list secrets = %d %v", len(secrets), err)
	}
	if revoked, _ := s.RevokeClientSecret(context.Background(), "worker", "secret-1", 3_000); !revoked {
		t.Fatal("revoke secret")
	}
	if resolved, _ := s.ResolveClientSecret(context.Background(), "hash-1", 3_100); resolved != nil {
		t.Fatal("revoked secret must not resolve")
	}
	total, enabled, err := s.CountClients(context.Background())
	if err != nil || total != 2 || enabled != 2 {
		t.Fatalf("client counts = %d/%d %v", total, enabled, err)
	}
}

func TestCapabilities(t *testing.T) {
	s := openTest(t)
	seedClient(t, s, "ingest", "service", false, "storage", "service:call")
	seedClient(t, s, "app", "first_party", false, "storage", "capability:request")
	schema := `{"required":["bucket"],"properties":{"bucket":{"type":"string"},"max_bytes":{"type":"integer"}}}`

	purpose, err := s.UpsertPurpose(context.Background(), UpsertPurpose{
		Name: "raw_asset_fetch", Audience: "storage-proxy", Description: "raw fetch",
		DefaultTTLSeconds: 300, MaxTTLSeconds: 600, ClaimSchema: schema,
		Revocable: true, RequireIntrospection: true, MaxMintsPerMinute: 30, Enabled: true,
		ServiceMinters: []string{"ingest"}, SessionMinters: []string{"app"},
	}, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	if purpose.Name != "raw_asset_fetch" || !purpose.Revocable || !purpose.RequireIntrospection {
		t.Fatalf("purpose: %+v", purpose)
	}
	if len(purpose.ServiceMinters) != 1 || len(purpose.SessionMinters) != 1 {
		t.Fatalf("minters: %+v", purpose)
	}
	if ok, _ := s.IsServiceMinter(context.Background(), "raw_asset_fetch", "ingest"); !ok {
		t.Fatal("service minter")
	}
	if ok, _ := s.IsServiceMinter(context.Background(), "raw_asset_fetch", "app"); ok {
		t.Fatal("first-party client is not a service minter")
	}
	if ok, _ := s.IsSessionMinter(context.Background(), "raw_asset_fetch", "app"); !ok {
		t.Fatal("session minter")
	}

	if err := s.SetPurposeMinters(context.Background(), "raw_asset_fetch", []string{"ingest"}, nil); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.IsSessionMinter(context.Background(), "raw_asset_fetch", "app"); ok {
		t.Fatal("minters must be replaced")
	}

	if _, err := s.UpsertPurpose(context.Background(), UpsertPurpose{
		Name: "second", Audience: "storage-proxy", DefaultTTLSeconds: 60, MaxTTLSeconds: 120,
		ClaimSchema: schema, MaxMintsPerMinute: 10, Enabled: true,
	}, 1_000); err != nil {
		t.Fatal(err)
	}
	purposes, err := s.ListPurposes(context.Background())
	if err != nil || len(purposes) != 2 {
		t.Fatalf("list purposes = %d %v", len(purposes), err)
	}
	total, enabled, err := s.CountPurposes(context.Background())
	if err != nil || total != 2 || enabled != 2 {
		t.Fatalf("purpose counts = %d/%d %v", total, enabled, err)
	}

	if err := s.RevokeCapability(context.Background(), "jti-1", "raw_asset_fetch", "ingest",
		"client:ingest", 1_500, ptr("test"), 1_100); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeCapability(context.Background(), "jti-1", "raw_asset_fetch", "ingest",
		"client:ingest", 1_500, nil, 1_200); err != nil {
		t.Fatalf("repeat revocation must be idempotent: %v", err)
	}
	if revoked, _ := s.IsCapabilityRevoked(context.Background(), "jti-1"); !revoked {
		t.Fatal("revoked capability")
	}
	if pruned, _ := s.PruneRevokedCapabilities(context.Background(), 1_500); pruned != 1 {
		t.Fatalf("prune revoked = %d", pruned)
	}
	if revoked, _ := s.IsCapabilityRevoked(context.Background(), "jti-1"); revoked {
		t.Fatal("pruned revocation must be gone")
	}

	if deleted, _ := s.DeletePurpose(context.Background(), "second"); !deleted {
		t.Fatal("delete purpose")
	}
	if deleted, _ := s.DeletePurpose(context.Background(), "second"); deleted {
		t.Fatal("second delete is a no-op")
	}
}

func TestAccountTokens(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	now := int64(1_000_000)
	if err := s.IssueAccountToken(context.Background(), NewAccountToken{Jti: "v1", Sub: user.Sub, Purpose: "verify", TokenHash: "vh1", ExpiresAt: now + 3600}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.IssueAccountToken(context.Background(), NewAccountToken{Jti: "i1", Sub: user.Sub, Purpose: "invite", TokenHash: "ih1", ExpiresAt: now + 3600}, now); err != nil {
		t.Fatal(err)
	}
	// Superseding is scoped to the purpose.
	if err := s.IssueAccountToken(context.Background(), NewAccountToken{Jti: "v2", Sub: user.Sub, Purpose: "verify", TokenHash: "vh2", ExpiresAt: now + 7200}, now+1); err != nil {
		t.Fatal(err)
	}
	if row, _ := s.GetAccountTokenByHash(context.Background(), "vh1"); row == nil || row.ConsumedAt == nil {
		t.Fatal("older verify token is consumed")
	}
	if row, _ := s.GetAccountTokenByHash(context.Background(), "ih1"); row == nil || row.ConsumedAt != nil {
		t.Fatal("invite token is untouched")
	}

	items, err := s.ListAccountTokensMetadata(context.Background(), user.Sub, nil, 10, 0)
	if err != nil || len(items) != 3 {
		t.Fatalf("metadata list: %d %v", len(items), err)
	}
	verify := "verify"
	onlyVerify, _ := s.ListAccountTokensMetadata(context.Background(), user.Sub, &verify, 10, 0)
	if len(onlyVerify) != 2 || onlyVerify[0].Jti != "v2" {
		t.Fatalf("purpose filter: %v", onlyVerify)
	}
	if total, _ := s.CountAccountTokens(context.Background(), user.Sub, nil); total != 3 {
		t.Fatalf("total = %d", total)
	}

	if consumed, _ := s.ConsumeAccountToken(context.Background(), "v2", now+2); !consumed {
		t.Fatal("consume")
	}
	if consumed, _ := s.ConsumeAccountToken(context.Background(), "v2", now+3); consumed {
		t.Fatal("second consume fails")
	}
	if pruned, _ := s.PruneExpiredAccountTokens(context.Background(), now+7200); pruned != 3 {
		t.Fatalf("pruned = %d", pruned)
	}
}

func TestEventsAndSettings(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	now := int64(1_000_000)
	if err := s.InsertEvent(context.Background(), &user.Sub, "user.created", map[string]any{"username": "alice"}, nil, now); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertEvent(context.Background(), nil, "login.failed", nil, ptr("203.0.113.7"), now); err != nil {
		t.Fatal(err)
	}
	events, err := s.ListEvents(context.Background(), user.Sub, "", 10, 0)
	if err != nil || len(events) != 1 || events[0].Metadata == nil {
		t.Fatalf("events: %v %v", events, err)
	}
	if count, _ := s.CountEvents(context.Background(), "", "login.failed"); count != 1 {
		t.Fatalf("count = %d", count)
	}
	if pruned, _ := s.PruneEventsOlderThan(context.Background(), 0, now+1); pruned != 2 {
		t.Fatalf("pruned = %d", pruned)
	}

	if err := s.SetSetting(context.Background(), "k", "1", now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting(context.Background(), "k", "2", now+1); err != nil {
		t.Fatal(err)
	}
	if value, err := s.GetSetting(context.Background(), "k"); err != nil || value == nil || *value != "2" {
		t.Fatalf("settings upsert: %v, %v", value, err)
	}
	if value, err := s.GetSetting(context.Background(), "missing"); err != nil || value != nil {
		t.Fatalf("missing setting = %v, %v", value, err)
	}
	if err := s.SetSettings(context.Background(), map[string]string{"a": "1", "b": "2"}, now+2); err != nil {
		t.Fatal(err)
	}
	if value, _ := s.GetSetting(context.Background(), "b"); value == nil || *value != "2" {
		t.Fatal("batch settings")
	}
}

func TestOpenInitializesCurrentSchemaIdempotently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.db")
	for attempt := range 2 {
		s, err := Open(path)
		if err != nil {
			t.Fatalf("open %d: %v", attempt, err)
		}
		if !s.Ping(context.Background()) {
			t.Fatalf("ping %d failed", attempt)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func ptr[T any](value T) *T {
	return &value
}
