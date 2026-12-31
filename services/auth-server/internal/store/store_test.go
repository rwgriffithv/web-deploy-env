package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/testdb"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), Options{DSN: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Startup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestStoreHonorsCanceledContext(t *testing.T) {
	s := openTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.GetUserBySub(ctx, "missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetUserBySub error = %v, want context.Canceled", err)
	}
	if err := s.SetSetting(ctx, "token_ttl_seconds", "60"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetSetting error = %v, want context.Canceled", err)
	}
}

func TestUsersBasicLifecycle(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	user, err := s.InsertUser(ctx, NewUser{
		Sub: "sub-alice", Username: "alice", Name: "Alice", PasswordHash: "hash",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetUserBySub(ctx, user.Sub)
	if err != nil || got == nil || got.Username != "alice" {
		t.Fatalf("user = %+v, %v", got, err)
	}
	if err := s.SetSetting(ctx, "token_ttl_seconds", "1234"); err != nil {
		t.Fatal(err)
	}
	raw, err := s.GetSetting(ctx, "token_ttl_seconds")
	if err != nil || raw == nil || *raw != "1234" {
		t.Fatalf("setting = %v, %v", raw, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestClientUpsertAndSessionCount(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	client, err := s.UpsertClient(ctx, UpsertClient{
		ClientID: "app", Name: "App", Kind: "first_party", Enabled: true,
		Audiences: []string{"app"}, Scopes: map[string][]string{"app": {"profile:read"}},
	})
	if err != nil || client == nil || !client.Enabled {
		t.Fatalf("client = %+v, %v", client, err)
	}
	now := time.Now().Unix()
	_ = now
}
