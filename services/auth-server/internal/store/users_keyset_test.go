package store

import (
	"context"
	"testing"
)

func TestListUsersKeysetPagination(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	for _, spec := range []struct{ sub, username string }{
		{"sub-a", "alice"}, {"sub-b", "bob"}, {"sub-c", "carol"},
	} {
		if _, err := s.InsertUser(ctx, NewUser{
			Sub: spec.sub, Username: spec.username, Name: spec.username, PasswordHash: "hash",
		}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.ListUsers(ctx, ListUsersOptions{Limit: 2})
	if err != nil || len(first) != 2 {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	if _, err := s.SoftDeleteUser(ctx, "sub-b"); err != nil {
		t.Fatal(err)
	}
	active, err := s.ListUsers(ctx, ListUsersOptions{Limit: 10})
	if err != nil || len(active) != 2 {
		t.Fatalf("active users = %+v, %v", active, err)
	}
	deleted, err := s.ListUsers(ctx, ListUsersOptions{Limit: 10, Deleted: true})
	if err != nil || len(deleted) != 1 || deleted[0].Sub != "sub-b" {
		t.Fatalf("deleted users = %+v, %v", deleted, err)
	}
	if restored, err := s.RestoreUser(ctx, "sub-b"); err != nil || restored == nil {
		t.Fatalf("restore = %+v, %v", restored, err)
	}
}
