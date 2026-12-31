package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/testdb"
)

func runKeys(t *testing.T, cfg config.Config, command, operationID, kind string) {
	t.Helper()
	if code := runKeysCLI(cfg, []string{command, "--operation-id", operationID, "--kind", kind}); code != 0 {
		t.Fatalf("keys %s (%s/%s) exit = %d, want 0", command, operationID, kind, code)
	}
}

func TestKeysCLIProvisionRotateFinalizeAndRetiringWindow(t *testing.T) {
	cfg := config.Config{
		DatabaseURL: testdb.DSN(t),
		KeyDir:      filepath.Join(t.TempDir(), "keys"),
	}
	runKeys(t, cfg, "provision", "op-provision", "provision")
	if _, err := os.Stat(filepath.Join(cfg.KeyDir, "pending-operation.json")); err != nil {
		t.Fatalf("provision did not leave the marker for finalize: %v", err)
	}
	runKeys(t, cfg, "finalize", "op-provision", "provision")
	if _, err := os.Stat(filepath.Join(cfg.KeyDir, "pending-operation.json")); !os.IsNotExist(err) {
		t.Fatalf("finalize left pending marker: %v", err)
	}
	initial, err := keys.OpenReadOnly(cfg.KeyDir)
	if err != nil {
		t.Fatalf("open provisioned keys: %v", err)
	}
	oldKID := initial.ActiveKID()

	before := time.Now().Unix()
	runKeys(t, cfg, "rotate", "op-rotate", "rotate")
	withMarker, err := keys.OpenForCLI(cfg.KeyDir, false)
	if err != nil {
		t.Fatalf("open keys during rotate marker: %v", err)
	}
	var retiring *keys.KeyMeta
	for _, entry := range withMarker.Keys() {
		if entry.KID == oldKID {
			copy := entry
			retiring = &copy
		}
	}
	if retiring == nil || retiring.Status != keys.StatusRetiring || retiring.RetiresAt == nil {
		t.Fatalf("old key metadata after rotate = %+v", retiring)
	}
	// The retirement window uses code-level maximum permitted TTL (24h max
	// capability TTL + 300s max skew + 300s grace), independent of mutable
	// settings.
	minWindow := int64(24*60*60 + 300 + 300)
	elapsed := *retiring.RetiresAt - before
	if elapsed < minWindow-5 || elapsed > minWindow+60 {
		t.Fatalf("retiresAt window = %ds from rotate start, want about %ds", elapsed, minWindow)
	}
	runKeys(t, cfg, "finalize", "op-rotate", "rotate")
	rotated, err := keys.OpenReadOnly(cfg.KeyDir)
	if err != nil {
		t.Fatalf("open rotated keys: %v", err)
	}
	if rotated.ActiveKID() == oldKID {
		t.Fatal("rotate did not activate a new key")
	}
	if len(rotated.JWKS()) != 2 {
		t.Fatalf("JWKS after rotate has %d keys, want active+retiring", len(rotated.JWKS()))
	}
}

func TestKeysCLIEmergencyRotateRevokesSessionsAndFinalizes(t *testing.T) {
	dsn := testdb.DSN(t)
	cfg := config.Config{
		DatabaseURL: dsn,
		KeyDir:      filepath.Join(t.TempDir(), "keys"),
	}
	runKeys(t, cfg, "provision", "op-provision", "provision")
	runKeys(t, cfg, "finalize", "op-provision", "provision")
	initial, err := keys.OpenReadOnly(cfg.KeyDir)
	if err != nil {
		t.Fatal(err)
	}
	oldKID := initial.ActiveKID()

	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Startup(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertUser(ctx, store.NewUser{
		Sub: "sub-1", Username: "alice", Name: "Alice", PasswordHash: "hash",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertClient(ctx, store.UpsertClient{
		ClientID: "app", Name: "app", Kind: "first_party", Enabled: true,
		Audiences: []string{"app"}, Scopes: map[string][]string{"app": {"profile:read"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateSession(ctx, store.NewSession{
		ID: "sess-1", Sub: "sub-1", TokenHash: "token-hash",
		IdleTTLSeconds: 1800, AbsoluteTTLSeconds: 43200, ClientID: "app",
	}); err != nil {
		t.Fatal(err)
	}

	runKeys(t, cfg, "emergency-rotate", "op-emergency", "emergency-rotate")
	session, err := db.GetSessionByID(ctx, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if session.RevokedAt == nil {
		t.Fatal("emergency rotate did not revoke active session")
	}
	committed, err := db.EmergencyKeyOperationCommitted(ctx, "op-emergency")
	if err != nil || !committed {
		t.Fatalf("emergency revocation marker = %v, err = %v", committed, err)
	}
	runKeys(t, cfg, "finalize", "op-emergency", "emergency-rotate")
	final, err := keys.OpenReadOnly(cfg.KeyDir)
	if err != nil {
		t.Fatal(err)
	}
	if final.ActiveKID() == oldKID {
		t.Fatal("emergency rotate did not activate a new key")
	}
	if len(final.JWKS()) != 1 {
		t.Fatalf("JWKS after emergency rotate has %d keys, want only new active key", len(final.JWKS()))
	}
	for _, entry := range final.Keys() {
		if entry.KID == oldKID && entry.Status != keys.StatusRetired {
			t.Fatalf("prior key status after emergency rotate = %s, want retired", entry.Status)
		}
	}
}
