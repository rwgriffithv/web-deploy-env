package store

import (
	"context"
	"testing"
)

func insertUserWithCreatedAt(t *testing.T, s *Store, sub, username string, createdAt int64) {
	t.Helper()
	if _, err := s.InsertUser(context.Background(), NewUser{
		Sub: sub, Username: username, Name: username, PasswordHash: testHashA,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(context.Background(),
		`UPDATE users SET created_at = ?, updated_at = ? WHERE sub = ?`,
		createdAt, createdAt, sub,
	); err != nil {
		t.Fatal(err)
	}
}

func userIDs(users []IdentityUser) []string {
	ids := make([]string, len(users))
	for i := range users {
		ids[i] = users[i].Sub
	}
	return ids
}

func assertUserIDs(t *testing.T, label string, users []IdentityUser, want ...string) {
	t.Helper()
	got := userIDs(users)
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", label, got, want)
		}
	}
}

func TestListUsersKeysetActiveOrderingAndTies(t *testing.T) {
	s := openTest(t)
	insertUserWithCreatedAt(t, s, "sub-a", "user-a", 100)
	insertUserWithCreatedAt(t, s, "sub-c", "user-c", 200)
	insertUserWithCreatedAt(t, s, "sub-b", "user-b", 200)
	insertUserWithCreatedAt(t, s, "sub-d", "user-d", 150)
	insertUserWithCreatedAt(t, s, "sub-e", "user-e", 100)

	// Full order is created_at DESC, sub DESC; cursor pages never skip ties.
	all, err := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "full active order", all, "sub-c", "sub-b", "sub-d", "sub-e", "sub-a")

	page1, err := s.ListUsers(context.Background(), ListUsersOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "page1", page1, "sub-c", "sub-b")

	// Offset is ignored for keyset pages; the cursor is the only position.
	page2, err := s.ListUsers(context.Background(), ListUsersOptions{
		Limit: 2, Offset: 100, Cursor: &UserCursor{At: 200, Sub: "sub-b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "page2", page2, "sub-d", "sub-e")
	page3, err := s.ListUsers(context.Background(), ListUsersOptions{
		Limit: 2, Cursor: &UserCursor{At: 100, Sub: "sub-e"},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "page3", page3, "sub-a")
	empty, err := s.ListUsers(context.Background(), ListUsersOptions{
		Limit: 2, Cursor: &UserCursor{At: 100, Sub: "sub-a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "after end", empty)

	// Totals are filter-only: supplying a cursor does not change the count.
	total, err := s.CountMatchingUsers(context.Background(), ListUsersOptions{
		Limit: 2, Cursor: &UserCursor{At: 200, Sub: "sub-b"},
	})
	if err != nil || total != 5 {
		t.Fatalf("keyset count = %d, %v", total, err)
	}
	qTotal, err := s.CountMatchingUsers(context.Background(), ListUsersOptions{
		Q: "user", Cursor: &UserCursor{At: 200, Sub: "sub-b"},
	})
	if err != nil || qTotal != 5 {
		t.Fatalf("filtered keyset count = %d, %v", qTotal, err)
	}
	qPage, err := s.ListUsers(context.Background(), ListUsersOptions{
		Limit: 10, Q: "user", Cursor: &UserCursor{At: 200, Sub: "sub-b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "filtered keyset page", qPage, "sub-d", "sub-e", "sub-a")
}

func TestListUsersKeysetDeletedOrderingAndTies(t *testing.T) {
	s := openTest(t)
	insertUserWithCreatedAt(t, s, "sub-a", "user-a", 1_000)
	insertUserWithCreatedAt(t, s, "sub-b", "user-b", 2_000)
	insertUserWithCreatedAt(t, s, "sub-c", "user-c", 3_000)
	insertUserWithCreatedAt(t, s, "sub-d", "user-d", 4_000)
	for _, deletion := range []struct {
		sub string
		at  int64
	}{
		{"sub-a", 100},
		{"sub-b", 200},
		{"sub-c", 200},
		{"sub-d", 300},
	} {
		if deleted, err := s.SoftDeleteUser(context.Background(), deletion.sub, deletion.at); err != nil || !deleted {
			t.Fatalf("soft delete %s: %v %v", deletion.sub, deleted, err)
		}
	}

	all, err := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10, Deleted: true})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "deleted order", all, "sub-d", "sub-c", "sub-b", "sub-a")
	page, err := s.ListUsers(context.Background(), ListUsersOptions{
		Limit: 2, Deleted: true, Cursor: &UserCursor{At: 300, Sub: "sub-d"},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "deleted cursor page", page, "sub-c", "sub-b")
	if total, err := s.CountMatchingUsers(context.Background(), ListUsersOptions{
		Deleted: true, Cursor: &UserCursor{At: 300, Sub: "sub-d"},
	}); err != nil || total != 4 {
		t.Fatalf("deleted keyset count = %d, %v", total, err)
	}
	active, err := s.ListUsers(context.Background(), ListUsersOptions{Limit: 10})
	if err != nil || len(active) != 0 {
		t.Fatalf("deleted rows leaked into active list: %v %v", active, err)
	}
}

func TestListUsersKeysetChurnAndSnapshotCaveats(t *testing.T) {
	s := openTest(t)
	insertUserWithCreatedAt(t, s, "sub-new", "user-new", 300)
	insertUserWithCreatedAt(t, s, "sub-b", "user-b", 200)
	insertUserWithCreatedAt(t, s, "sub-c", "user-c", 100)
	insertUserWithCreatedAt(t, s, "sub-restored", "user-restored", 250)
	if deleted, err := s.SoftDeleteUser(context.Background(), "sub-restored", 150); err != nil || !deleted {
		t.Fatalf("pre-delete restored user: %v %v", deleted, err)
	}

	page1, err := s.ListUsers(context.Background(), ListUsersOptions{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "active page1", page1, "sub-new")

	// Churn after the scan starts: a newer account sorts before the cursor, a
	// deleted account disappears, and a restored old account sorts past the
	// cursor (documented snapshot caveat) and joins a later page.
	insertUserWithCreatedAt(t, s, "sub-later", "user-later", 400)
	if deleted, err := s.SoftDeleteUser(context.Background(), "sub-b", 500); err != nil || !deleted {
		t.Fatalf("delete scanned user: %v %v", deleted, err)
	}
	if restored, err := s.RestoreUser(context.Background(), "sub-restored", 600); err != nil || restored == nil {
		t.Fatalf("restore old account: %v %v", restored, err)
	}
	page2, err := s.ListUsers(context.Background(), ListUsersOptions{
		Limit: 10, Cursor: &UserCursor{At: 300, Sub: "sub-new"},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "active churn page", page2, "sub-restored", "sub-c")

	deletedStore := openTest(t)
	for _, item := range []struct {
		sub string
		at  int64
	}{
		{"sub-d1", 300},
		{"sub-d2", 200},
		{"sub-d3", 100},
	} {
		insertUserWithCreatedAt(t, deletedStore, item.sub, "user-"+item.sub, 1_000)
		if deleted, err := deletedStore.SoftDeleteUser(context.Background(), item.sub, item.at); err != nil || !deleted {
			t.Fatalf("delete %s: %v %v", item.sub, deleted, err)
		}
	}
	deletedPage1, err := deletedStore.ListUsers(context.Background(), ListUsersOptions{Limit: 1, Deleted: true})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "deleted page1", deletedPage1, "sub-d1")

	// deleted_at is mutable: a newly deleted account with a newer timestamp
	// sorts before the cursor and is not visited, while a row whose key moves
	// from past the cursor to a newer timestamp is skipped on the next page.
	insertUserWithCreatedAt(t, deletedStore, "sub-new-deleted", "user-new-deleted", 1_500)
	if deleted, err := deletedStore.SoftDeleteUser(context.Background(), "sub-new-deleted", 400); err != nil || !deleted {
		t.Fatalf("delete new account: %v %v", deleted, err)
	}
	if _, err := deletedStore.db.ExecContext(context.Background(),
		`UPDATE users SET deleted_at = ? WHERE sub = ?`, 350, "sub-d3",
	); err != nil {
		t.Fatal(err)
	}
	deletedPage2, err := deletedStore.ListUsers(context.Background(), ListUsersOptions{
		Limit: 10, Deleted: true, Cursor: &UserCursor{At: 300, Sub: "sub-d1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertUserIDs(t, "deleted mutable-key page", deletedPage2, "sub-d2")
	if total, err := deletedStore.CountMatchingUsers(context.Background(), ListUsersOptions{
		Deleted: true, Cursor: &UserCursor{At: 300, Sub: "sub-d1"},
	}); err != nil || total != 4 {
		t.Fatalf("deleted churn total = %d, %v", total, err)
	}
}
