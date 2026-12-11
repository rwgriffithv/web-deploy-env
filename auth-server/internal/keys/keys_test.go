package keys

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTest(t *testing.T) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	manager, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return manager, dir
}

func TestOpenSelfInitializes(t *testing.T) {
	manager, dir := openTest(t)
	if manager.ActiveKID() == "" {
		t.Fatal("a fresh key directory must have an active key")
	}
	jwks := manager.JWKS()
	if len(jwks) != 1 {
		t.Fatalf("jwks = %d", len(jwks))
	}
	if jwks[0].KID != manager.ActiveKID() || jwks[0].Kty != "OKP" || jwks[0].Crv != "Ed25519" ||
		jwks[0].Alg != "EdDSA" || jwks[0].Use != "sig" {
		t.Fatalf("jwk: %+v", jwks[0])
	}
	if _, err := base64.RawURLEncoding.DecodeString(jwks[0].X); err != nil {
		t.Fatalf("jwk x is not base64url: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("key directory mode = %o", info.Mode().Perm())
	}
	for _, name := range []string{metadataFile, manager.ActiveKID() + ".pem"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o", name, info.Mode().Perm())
		}
	}
}

func TestReloadPreservesKeys(t *testing.T) {
	manager, dir := openTest(t)
	kid := manager.ActiveKID()
	before := manager.JWKS()
	reloaded, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ActiveKID() != kid {
		t.Fatalf("active kid = %s, want %s", reloaded.ActiveKID(), kid)
	}
	after := reloaded.JWKS()
	if len(after) != 1 || after[0].X != before[0].X {
		t.Fatalf("reload changed key material: %+v", after)
	}
}

func TestThumbprintMatchesRFC7638(t *testing.T) {
	manager, _ := openTest(t)
	kid := manager.ActiveKID()
	jwk := manager.JWKS()[0]
	decoded, err := base64.RawURLEncoding.DecodeString(jwk.X)
	if err != nil {
		t.Fatal(err)
	}
	thumbprint, err := Thumbprint(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if thumbprint != kid {
		t.Fatalf("thumbprint = %s, want %s", thumbprint, kid)
	}
	if len(kid) != 43 {
		t.Fatalf("thumbprint length = %d, want 43", len(kid))
	}
}

func TestRotateKeepsOldKeyVerifiable(t *testing.T) {
	manager, _ := openTest(t)
	oldKID := manager.ActiveKID()
	oldJWK := manager.JWKS()[0]
	entry, err := manager.Rotate(2_000, 3_000)
	if err != nil {
		t.Fatal(err)
	}
	if entry.KID == oldKID || manager.ActiveKID() != entry.KID {
		t.Fatalf("rotation did not activate a new key")
	}
	jwks := manager.JWKS()
	if len(jwks) != 2 {
		t.Fatalf("jwks after rotate = %d", len(jwks))
	}
	foundOld := false
	for _, jwk := range jwks {
		if jwk.KID == oldKID && jwk.X == oldJWK.X {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatal("the retiring key must remain in JWKS")
	}
	keys := manager.Keys()
	if len(keys) != 2 {
		t.Fatalf("keys = %+v", keys)
	}
	foundEntry := false
	for _, meta := range keys {
		if meta.KID == entry.KID && meta.Status == StatusActive {
			foundEntry = true
		}
		if meta.KID == oldKID && (meta.Status != StatusRetiring || meta.RetiresAt == nil || *meta.RetiresAt != 3_000) {
			t.Fatalf("old key metadata: %+v", meta)
		}
	}
	if !foundEntry {
		t.Fatalf("new active key missing from keys: %+v", keys)
	}
	if pruned, err := manager.Prune(2_999); err != nil || pruned != 0 {
		t.Fatalf("prune before retiresAt = %d %v", pruned, err)
	}
	if pruned, err := manager.Prune(3_000); err != nil || pruned != 1 {
		t.Fatalf("prune at retiresAt = %d %v", pruned, err)
	}
	if len(manager.JWKS()) != 1 {
		t.Fatal("pruned key must leave JWKS")
	}
}

func TestEmergencyRotateRetiresEverything(t *testing.T) {
	manager, _ := openTest(t)
	first := manager.ActiveKID()
	if _, err := manager.Rotate(2_000, 3_000); err != nil {
		t.Fatal(err)
	}
	second := manager.ActiveKID()
	entry, retired, err := manager.EmergencyRotate(4_000)
	if err != nil {
		t.Fatal(err)
	}
	if entry.KID == second {
		t.Fatal("emergency rotation must activate a new key")
	}
	if len(retired) != 2 || retired[0] != first || retired[1] != second {
		t.Fatalf("retired = %v", retired)
	}
	jwks := manager.JWKS()
	if len(jwks) != 1 || jwks[0].KID != entry.KID {
		t.Fatalf("jwks after emergency rotation = %+v", jwks)
	}
	if _, ok := manager.PublicKey(second); ok {
		t.Fatal("a retired key must not verify")
	}
	if pruned, err := manager.Prune(4_000); err != nil || pruned != 2 {
		t.Fatalf("prune retired = %d %v", pruned, err)
	}
}

func TestOpenRejectsBrokenKeyDirectories(t *testing.T) {
	t.Run("key file without metadata", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "orphan.pem"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "without key metadata") {
			t.Fatalf("orphan key = %v", err)
		}
	})

	t.Run("corrupt metadata", func(t *testing.T) {
		manager, dir := openTest(t)
		_ = manager
		if err := os.WriteFile(filepath.Join(dir, metadataFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "parse key metadata") {
			t.Fatalf("corrupt metadata = %v", err)
		}
	})

	t.Run("active key missing", func(t *testing.T) {
		_, dir := openTest(t)
		raw, err := os.ReadFile(filepath.Join(dir, metadataFile))
		if err != nil {
			t.Fatal(err)
		}
		var meta metadata
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatal(err)
		}
		meta.ActiveKID = "missing"
		encoded, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, metadataFile), encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "active key is missing") {
			t.Fatalf("missing active key = %v", err)
		}
	})

	t.Run("open private key permissions", func(t *testing.T) {
		manager, dir := openTest(t)
		if err := os.Chmod(filepath.Join(dir, manager.ActiveKID()+".pem"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "permissions are too open") {
			t.Fatalf("open permissions = %v", err)
		}
	})
}
