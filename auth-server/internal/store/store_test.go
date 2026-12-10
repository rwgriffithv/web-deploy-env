package store

import (
	"path/filepath"
	"testing"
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

func seedUser(t *testing.T, s *Store, username string) *UserRecord {
	t.Helper()
	user, err := s.InsertUser(NewUser{Sub: "sub-" + username, Username: username, Name: username, PasswordHash: "salt:hash"})
	if err != nil {
		t.Fatal(err)
	}
	return user
}

func TestUsers(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	if found, _ := s.GetUserBySub(user.Sub); found == nil || found.Username != "alice" {
		t.Fatal("get by sub")
	}
	if found, _ := s.GetUserByUsername("ALICE"); found == nil || found.Sub != user.Sub {
		t.Fatal("username lookup is case-insensitive")
	}
	if found, _ := s.GetUserByUsername("nobody"); found != nil {
		t.Fatal("unknown username is nil")
	}
	shaped := seedUser(t, s, "carol@example.com")
	if found, _ := s.GetUserByUsername("CAROL@EXAMPLE.COM"); found == nil || found.Sub != shaped.Sub {
		t.Fatal("email-shaped usernames are allowed")
	}
	if _, err := s.InsertUser(NewUser{Sub: "dup", Username: "alice", Name: "A", PasswordHash: "x"}); !IsUniqueViolation(err) {
		t.Fatalf("duplicate username must be a unique violation, got %v", err)
	}

	// List filters and totals exclude soft-deleted accounts.
	seedUser(t, s, "alina")
	if items, _ := s.ListUsers(ListUsersOptions{Limit: 10}); len(items) != 3 {
		t.Fatalf("list = %d", len(items))
	}
	if items, _ := s.ListUsers(ListUsersOptions{Limit: 10, Q: "ali"}); len(items) != 2 {
		t.Fatalf("q filter = %d", len(items))
	}
	if total, _ := s.CountMatchingUsers(ListUsersOptions{Q: "ali"}); total != 2 {
		t.Fatalf("count = %d", total)
	}
	if items, _ := s.ListUsers(ListUsersOptions{Limit: 10, Username: "ALICE"}); len(items) != 1 {
		t.Fatal("exact username filter")
	}
	if _, err := s.SoftDeleteUser(user.Sub); err != nil {
		t.Fatal(err)
	}
	if items, _ := s.ListUsers(ListUsersOptions{Limit: 10, Username: "alice"}); len(items) != 0 {
		t.Fatal("soft-deleted users are hidden")
	}
}

func TestUserLifecycle(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")

	name := "Alice A."
	updated, err := s.UpdateProfile(user.Sub, ProfilePatch{Name: &name})
	if err != nil || updated == nil || updated.Name != "Alice A." {
		t.Fatalf("update profile: %v", err)
	}
	if err := s.SetPasswordAndRevoke(user.Sub, "new:hash"); err != nil {
		t.Fatal(err)
	}
	after, _ := s.GetUserBySub(user.Sub)
	if after.TokenVersion != user.TokenVersion+1 || after.PasswordHash != "new:hash" {
		t.Fatal("password change bumps token version")
	}

	banned, _ := s.BanUser(user.Sub, 100, nil)
	if !banned.IsBanned(99) || banned.IsBanned(100) {
		t.Fatal("ban is live until its timestamp")
	}
	if unbanned, _ := s.UnbanUser(user.Sub); unbanned.IsBanned(1) {
		t.Fatal("unban clears the ban")
	}

	if deleted, _ := s.SoftDeleteUser(user.Sub); !deleted {
		t.Fatal("soft delete")
	}
	if deleted, _ := s.SoftDeleteUser(user.Sub); deleted {
		t.Fatal("second soft delete is a no-op")
	}
	if restored, _ := s.RestoreUser(user.Sub); restored == nil || restored.DeletedAt != nil {
		t.Fatal("restore")
	}
	if _, err := s.RestoreUser(user.Sub); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SoftDeleteUser(user.Sub); err != nil {
		t.Fatal(err)
	}
	if purged, _ := s.PurgeUser(user.Sub); !purged {
		t.Fatal("purge after soft delete")
	}
	if found, _ := s.GetUserBySub(user.Sub); found != nil {
		t.Fatal("purged user is gone")
	}
}

func TestSetPasswordAndRevoke(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	if err := s.InsertRefresh(NewRefresh{
		Jti: "jti-1", Sub: user.Sub, FamilyID: "fam-1", TokenHash: "refresh-hash",
		TokenVersion: user.TokenVersion, ExpiresAt: 2_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.IssueAccountToken(NewAccountToken{
		Jti: "token-1", Sub: user.Sub, Purpose: "password_reset",
		TokenHash: "reset-hash", ExpiresAt: 2_000_000,
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.SetPasswordAndRevoke(user.Sub, "new:hash"); err != nil {
		t.Fatal(err)
	}
	after, err := s.GetUserBySub(user.Sub)
	if err != nil || after == nil {
		t.Fatalf("get user: %v", err)
	}
	if after.TokenVersion != user.TokenVersion+1 || after.PasswordHash != "new:hash" {
		t.Fatal("password change must bump the token version")
	}
	refresh, err := s.GetRefreshByHash("refresh-hash")
	if err != nil || refresh == nil {
		t.Fatalf("get refresh: %v", err)
	}
	if refresh.RevokedAt == nil {
		t.Fatal("password change must revoke refresh tokens")
	}
	reset, err := s.GetAccountTokenByHash("reset-hash")
	if err != nil || reset == nil {
		t.Fatalf("get reset token: %v", err)
	}
	if reset.ConsumedAt == nil {
		t.Fatal("password change must consume outstanding reset tokens")
	}
}

func TestSetPasswordWithResetToken(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	if err := s.IssueAccountToken(NewAccountToken{
		Jti: "reset-1", Sub: user.Sub, Purpose: "password_reset",
		TokenHash: "reset-hash", ExpiresAt: 2_000_000,
	}); err != nil {
		t.Fatal(err)
	}

	changed, err := s.SetPasswordWithResetToken(user.Sub, "other-token", "new:hash")
	if err != nil || changed {
		t.Fatalf("mismatched token: changed=%v err=%v", changed, err)
	}
	before, err := s.GetUserBySub(user.Sub)
	if err != nil || before == nil {
		t.Fatalf("get user: %v", err)
	}
	if before.PasswordHash != user.PasswordHash {
		t.Fatal("a rejected token must not change the password")
	}
	reset, err := s.GetAccountTokenByHash("reset-hash")
	if err != nil || reset == nil || reset.ConsumedAt != nil {
		t.Fatalf("rejected token must stay unconsumed: %+v %v", reset, err)
	}

	changed, err = s.SetPasswordWithResetToken(user.Sub, "reset-1", "new:hash")
	if err != nil || !changed {
		t.Fatalf("reset: changed=%v err=%v", changed, err)
	}
	after, err := s.GetUserBySub(user.Sub)
	if err != nil || after == nil {
		t.Fatalf("get user: %v", err)
	}
	if after.PasswordHash != "new:hash" || after.TokenVersion != user.TokenVersion+1 {
		t.Fatal("reset must update the password and bump the token version")
	}
	reset, err = s.GetAccountTokenByHash("reset-hash")
	if err != nil || reset == nil || reset.ConsumedAt == nil {
		t.Fatalf("reset token must be consumed: %+v %v", reset, err)
	}

	changed, err = s.SetPasswordWithResetToken(user.Sub, "reset-1", "third:hash")
	if err != nil || changed {
		t.Fatalf("reused token: changed=%v err=%v", changed, err)
	}
	final, err := s.GetUserBySub(user.Sub)
	if err != nil || final == nil || final.PasswordHash != "new:hash" {
		t.Fatal("a reused token must not change the password again")
	}
}

func TestRefreshTokens(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	now := int64(1_000_000)
	first := NewRefresh{Jti: "jti-1", Sub: user.Sub, FamilyID: "fam-1", TokenHash: "hash-1", TokenVersion: 1, ExpiresAt: now + 3600}
	if err := s.InsertRefresh(first); err != nil {
		t.Fatal(err)
	}
	second := NewRefresh{Jti: "jti-2", Sub: user.Sub, FamilyID: "fam-1", TokenHash: "hash-2", TokenVersion: 1, ExpiresAt: now + 3600}
	rotated, err := s.RotateRefreshToken("jti-1", second)
	if err != nil || !rotated {
		t.Fatalf("first rotation: %v %v", rotated, err)
	}
	if again, _ := s.RotateRefreshToken("jti-1", NewRefresh{Jti: "jti-3", Sub: user.Sub, FamilyID: "fam-1", TokenHash: "hash-3", TokenVersion: 1, ExpiresAt: now + 3600}); again {
		t.Fatal("a consumed token must not rotate twice")
	}
	if row, _ := s.GetRefreshByHash("hash-1"); row == nil || row.ReplacedByJti == nil || *row.ReplacedByJti != "jti-2" {
		t.Fatal("rotation records the replacement")
	}
	if active, _ := s.HasActiveRefreshFamily(user.Sub, "fam-1", now); !active {
		t.Fatal("family is live")
	}
	if sessions, _ := s.ListActiveSessions(user.Sub, now); len(sessions) != 1 || sessions[0].FamilyID != "fam-1" {
		t.Fatalf("sessions: %v", sessions)
	}
	if revoked, _ := s.RevokeRefreshFamily("fam-1"); revoked != 1 {
		t.Fatalf("revoked = %d", revoked)
	}
	if active, _ := s.HasActiveRefreshFamily(user.Sub, "fam-1", now); active {
		t.Fatal("family is revoked")
	}
	if pruned, _ := s.PruneExpiredRefreshTokens(now + 7200); pruned != 2 {
		t.Fatalf("pruned = %d", pruned)
	}
}

func TestAccountTokens(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	now := int64(1_000_000)
	if err := s.IssueAccountToken(NewAccountToken{Jti: "v1", Sub: user.Sub, Purpose: "verify", TokenHash: "vh1", ExpiresAt: now + 3600}); err != nil {
		t.Fatal(err)
	}
	if err := s.IssueAccountToken(NewAccountToken{Jti: "i1", Sub: user.Sub, Purpose: "invite", TokenHash: "ih1", ExpiresAt: now + 3600}); err != nil {
		t.Fatal(err)
	}
	// Superseding is scoped to the purpose.
	if err := s.IssueAccountToken(NewAccountToken{Jti: "v2", Sub: user.Sub, Purpose: "verify", TokenHash: "vh2", ExpiresAt: now + 7200}); err != nil {
		t.Fatal(err)
	}
	if row, _ := s.GetAccountTokenByHash("vh1"); row == nil || row.ConsumedAt == nil {
		t.Fatal("older verify token is consumed")
	}
	if row, _ := s.GetAccountTokenByHash("ih1"); row == nil || row.ConsumedAt != nil {
		t.Fatal("invite token is untouched")
	}

	items, err := s.ListAccountTokensMetadata(user.Sub, nil, 10, 0)
	if err != nil || len(items) != 3 {
		t.Fatalf("metadata list: %d %v", len(items), err)
	}
	verify := "verify"
	onlyVerify, _ := s.ListAccountTokensMetadata(user.Sub, &verify, 10, 0)
	if len(onlyVerify) != 2 || onlyVerify[0].Jti != "v2" {
		t.Fatalf("purpose filter: %v", onlyVerify)
	}
	if total, _ := s.CountAccountTokens(user.Sub, nil); total != 3 {
		t.Fatalf("total = %d", total)
	}

	if consumed, _ := s.ConsumeAccountToken("v2"); !consumed {
		t.Fatal("consume")
	}
	if consumed, _ := s.ConsumeAccountToken("v2"); consumed {
		t.Fatal("second consume fails")
	}
	if pruned, _ := s.PruneExpiredAccountTokens(now + 7200); pruned != 3 {
		t.Fatalf("pruned = %d", pruned)
	}
}

func TestEventsAndSettings(t *testing.T) {
	s := openTest(t)
	user := seedUser(t, s, "alice")
	if err := s.InsertEvent(&user.Sub, "user.created", map[string]any{"username": "alice"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertEvent(nil, "login.failed", nil, ptr("203.0.113.7")); err != nil {
		t.Fatal(err)
	}
	events, err := s.ListEvents(user.Sub, "", 10, 0)
	if err != nil || len(events) != 1 || events[0].Metadata == nil {
		t.Fatalf("events: %v %v", events, err)
	}
	if count, _ := s.CountEvents("", "login.failed"); count != 1 {
		t.Fatalf("count = %d", count)
	}
	if pruned, _ := s.PruneEventsOlderThan(0); pruned != 2 {
		t.Fatalf("pruned = %d", pruned)
	}

	if err := s.SetSetting("k", "1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("k", "2"); err != nil {
		t.Fatal(err)
	}
	if value, err := s.GetSetting("k"); err != nil || value == nil || *value != "2" {
		t.Fatalf("settings upsert: %v, %v", value, err)
	}
	if value, err := s.GetSetting("missing"); err != nil || value != nil {
		t.Fatalf("missing setting = %v, %v", value, err)
	}
}

func ptr[T any](value T) *T {
	return &value
}
