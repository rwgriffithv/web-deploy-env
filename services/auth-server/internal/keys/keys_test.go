package keys

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func keyTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openTest(t *testing.T) (*Manager, string) {
	t.Helper()
	dir := keyTestDir(t)
	manager, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return manager, dir
}

func int64Ptr(value int64) *int64 { return &value }

func testKID(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	kid, key, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	return kid, key
}

func writeTestKey(t *testing.T, dir, kid string, key ed25519.PrivateKey) {
	t.Helper()
	manager := &Manager{dir: dir}
	if err := manager.writePrivateKey(kid, key); err != nil {
		t.Fatal(err)
	}
}

func writeTestMetadata(t *testing.T, dir string, meta metadata) {
	t.Helper()
	raw, err := encodeMetadata(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, metadataFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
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
	manager, dir := openTest(t)
	oldKID := manager.ActiveKID()
	oldJWK := manager.JWKS()[0]
	base := time.Now().Unix()
	if initial := manager.Keys()[0].ActivatedAt; base < initial {
		base = initial
	}
	retiresAt := base + 3600
	entry, err := manager.Rotate(base, retiresAt)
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
		if meta.KID == oldKID && (meta.Status != StatusRetiring || meta.RetiresAt == nil || *meta.RetiresAt != retiresAt) {
			t.Fatalf("old key metadata: %+v", meta)
		}
	}
	if !foundEntry {
		t.Fatalf("new active key missing from keys: %+v", keys)
	}
	reloaded, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.JWKS()) != 2 {
		t.Fatalf("unexpired retiring key must reload into JWKS: %+v", reloaded.JWKS())
	}
	if pruned, err := manager.Prune(retiresAt - 1); err != nil || pruned != 0 {
		t.Fatalf("prune before retiresAt = %d %v", pruned, err)
	}
	if pruned, err := manager.Prune(retiresAt); err != nil || pruned != 1 {
		t.Fatalf("prune at retiresAt = %d %v", pruned, err)
	}
	if len(manager.JWKS()) != 1 {
		t.Fatal("pruned key must leave JWKS")
	}
}

func TestOpenAcceptsFileStateMatrix(t *testing.T) {
	t.Run("retired and expired retiring files are optional", func(t *testing.T) {
		dir := keyTestDir(t)
		now := time.Now().Unix()
		kidActive, keyActive := testKID(t)
		kidRetiring, keyRetiring := testKID(t)
		kidExpired, _ := testKID(t)
		kidRetired, _ := testKID(t)
		writeTestKey(t, dir, kidActive, keyActive)
		writeTestKey(t, dir, kidRetiring, keyRetiring)
		meta := metadata{
			Version:   1,
			ActiveKID: kidActive,
			Keys: []KeyMeta{
				{KID: kidActive, Status: StatusActive, CreatedAt: now - 100, ActivatedAt: now - 100},
				{KID: kidRetiring, Status: StatusRetiring, CreatedAt: now - 200, ActivatedAt: now - 200, RetiresAt: int64Ptr(now + 3600)},
				{KID: kidExpired, Status: StatusRetiring, CreatedAt: now - 300, ActivatedAt: now - 300, RetiresAt: int64Ptr(now - 1)},
				{KID: kidRetired, Status: StatusRetired, CreatedAt: now - 400, ActivatedAt: now - 400, RetiresAt: int64Ptr(now - 400)},
			},
		}
		writeTestMetadata(t, dir, meta)
		manager, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		jwks := manager.JWKS()
		if len(jwks) != 2 {
			t.Fatalf("jwks = %+v, want active and unexpired retiring", jwks)
		}
		if _, ok := manager.PublicKey(kidActive); !ok {
			t.Fatal("active key missing")
		}
		if _, ok := manager.PublicKey(kidRetiring); !ok {
			t.Fatal("unexpired retiring key missing")
		}
		if _, ok := manager.PublicKey(kidExpired); ok {
			t.Fatal("expired retiring key must not load")
		}
		if _, ok := manager.PublicKey(kidRetired); ok {
			t.Fatal("retired key must not load")
		}
		if len(manager.privs) != 2 {
			t.Fatalf("loaded private keys = %d, want 2", len(manager.privs))
		}
		if len(manager.Keys()) != 4 {
			t.Fatalf("metadata entries = %d, want 4", len(manager.Keys()))
		}
	})

	t.Run("optional files present are mode-checked but not trusted", func(t *testing.T) {
		dir := keyTestDir(t)
		now := time.Now().Unix()
		kidActive, keyActive := testKID(t)
		kidExpired, _ := testKID(t)
		kidRetired, _ := testKID(t)
		writeTestKey(t, dir, kidActive, keyActive)
		for _, kid := range []string{kidExpired, kidRetired} {
			if err := os.WriteFile(filepath.Join(dir, kid+".pem"), []byte("not trusted"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		meta := metadata{
			Version:   1,
			ActiveKID: kidActive,
			Keys: []KeyMeta{
				{KID: kidActive, Status: StatusActive, CreatedAt: now, ActivatedAt: now},
				{KID: kidExpired, Status: StatusRetiring, CreatedAt: now - 10, ActivatedAt: now - 10, RetiresAt: int64Ptr(now - 1)},
				{KID: kidRetired, Status: StatusRetired, CreatedAt: now - 20, ActivatedAt: now - 20, RetiresAt: int64Ptr(now - 10)},
			},
		}
		writeTestMetadata(t, dir, meta)
		manager, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(manager.JWKS()) != 1 || len(manager.privs) != 1 {
			t.Fatalf("optional files leaked into JWKS or memory: jwks=%d privs=%d", len(manager.JWKS()), len(manager.privs))
		}
	})
}

func TestOpenRejectsMetadataMatrix(t *testing.T) {
	kidA, keyA := testKID(t)
	kidB, _ := testKID(t)
	base := func() metadata {
		return metadata{
			Version:   1,
			ActiveKID: kidA,
			Keys: []KeyMeta{{
				KID: kidA, Status: StatusActive, CreatedAt: 100, ActivatedAt: 100,
			}},
		}
	}
	cases := []struct {
		name   string
		mutate func(*metadata)
		want   string
	}{
		{
			name:   "version",
			mutate: func(m *metadata) { m.Version = 2 },
			want:   "unsupported key metadata version",
		},
		{
			name:   "empty activeKid",
			mutate: func(m *metadata) { m.ActiveKID = "" },
			want:   "no active key",
		},
		{
			name:   "empty entries",
			mutate: func(m *metadata) { m.Keys = nil },
			want:   "active key is missing",
		},
		{
			name:   "activeKid mismatch",
			mutate: func(m *metadata) { m.ActiveKID = kidB },
			want:   "active key is missing",
		},
		{
			name: "multiple active",
			mutate: func(m *metadata) {
				m.Keys = append(m.Keys, KeyMeta{KID: kidB, Status: StatusActive, CreatedAt: 1, ActivatedAt: 1})
			},
			want: "multiple active",
		},
		{
			name: "duplicate kid",
			mutate: func(m *metadata) {
				m.Keys = append(m.Keys, KeyMeta{KID: kidA, Status: StatusRetired, CreatedAt: 1, ActivatedAt: 1, RetiresAt: int64Ptr(1)})
			},
			want: "duplicate kid",
		},
		{
			name:   "invalid status",
			mutate: func(m *metadata) { m.Keys[0].Status = Status("rotating") },
			want:   "invalid status",
		},
		{
			name:   "active with retiresAt",
			mutate: func(m *metadata) { m.Keys[0].RetiresAt = int64Ptr(100) },
			want:   "must not have retiresAt",
		},
		{
			name: "retiring missing retiresAt",
			mutate: func(m *metadata) {
				m.Keys = append(m.Keys, KeyMeta{KID: kidB, Status: StatusRetiring, CreatedAt: 1, ActivatedAt: 1})
			},
			want: "without retiresAt",
		},
		{
			name: "retired missing retiresAt",
			mutate: func(m *metadata) {
				m.Keys = append(m.Keys, KeyMeta{KID: kidB, Status: StatusRetired, CreatedAt: 1, ActivatedAt: 1})
			},
			want: "without retiresAt",
		},
		{
			name:   "negative createdAt",
			mutate: func(m *metadata) { m.Keys[0].CreatedAt = -1; m.Keys[0].ActivatedAt = -1 },
			want:   "invalid createdAt",
		},
		{
			name:   "activated before createdAt",
			mutate: func(m *metadata) { m.Keys[0].ActivatedAt = 99 },
			want:   "activatedAt before createdAt",
		},
		{
			name: "retiresAt before activatedAt",
			mutate: func(m *metadata) {
				m.Keys = append(m.Keys, KeyMeta{KID: kidB, Status: StatusRetired, CreatedAt: 100, ActivatedAt: 100, RetiresAt: int64Ptr(99)})
			},
			want: "retiresAt before activatedAt",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := keyTestDir(t)
			writeTestKey(t, dir, kidA, keyA)
			meta := base()
			tc.mutate(&meta)
			writeTestMetadata(t, dir, meta)
			if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Open error = %v, want substring %q", err, tc.want)
			}
		})
	}

	t.Run("invalid kid matrix", func(t *testing.T) {
		alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		last := strings.IndexByte(alphabet, kidA[len(kidA)-1])
		badLast := string(alphabet[last^1])
		badKIDs := map[string]string{
			"short":          kidA[:len(kidA)-1],
			"long":           kidA + "A",
			"padding":        kidA + "=",
			"invalid char":   kidA[:len(kidA)-1] + "!",
			"traversal":      "../" + kidA,
			"path separator": kidA[:len(kidA)-1] + "/",
			"trailing bits":  kidA[:len(kidA)-1] + badLast,
		}
		for name, bad := range badKIDs {
			t.Run(name, func(t *testing.T) {
				dir := keyTestDir(t)
				writeTestKey(t, dir, kidA, keyA)
				meta := base()
				meta.ActiveKID = bad
				meta.Keys = []KeyMeta{{KID: bad, Status: StatusActive, CreatedAt: 100, ActivatedAt: 100}}
				writeTestMetadata(t, dir, meta)
				if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "invalid kid") {
					t.Fatalf("Open error = %v, want invalid kid", err)
				}
			})
		}
	})
}

func TestOpenRejectsNonCanonicalMetadataJSON(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, raw string, meta metadata) string
	}{
		{
			name: "unknown field",
			mutate: func(t *testing.T, raw string, _ metadata) string {
				return strings.Replace(raw, `"version": 1,`, `"version": 1,`+"\n  \"unknown\": true,", 1)
			},
		},
		{
			name: "trailing data",
			mutate: func(_ *testing.T, raw string, _ metadata) string {
				return raw + "{}"
			},
		},
		{
			name: "trailing newline tokens",
			mutate: func(_ *testing.T, raw string, _ metadata) string {
				return raw + "\n\n"
			},
		},
		{
			name: "duplicate key",
			mutate: func(t *testing.T, raw string, _ metadata) string {
				return strings.Replace(raw, `"version": 1,`, `"version": 1,`+"\n  \"version\": 1,", 1)
			},
		},
		{
			name: "case variant key",
			mutate: func(t *testing.T, raw string, _ metadata) string {
				return strings.Replace(raw, `"activeKid"`, `"ActiveKid"`, 1)
			},
		},
		{
			name: "compact JSON",
			mutate: func(t *testing.T, raw string, _ metadata) string {
				var out bytes.Buffer
				if err := json.Compact(&out, []byte(raw)); err != nil {
					t.Fatal(err)
				}
				return out.String() + "\n"
			},
		},
		{
			name: "null retiresAt on active",
			mutate: func(t *testing.T, raw string, meta metadata) string {
				needle := `"activatedAt": ` + strconv.FormatInt(meta.Keys[0].ActivatedAt, 10)
				if !strings.Contains(raw, needle) {
					t.Fatalf("metadata missing %q: %s", needle, raw)
				}
				return strings.Replace(raw, needle, needle+","+"\n      \"retiresAt\": null", 1)
			},
		},
		{
			name: "missing canonical indentation",
			mutate: func(t *testing.T, raw string, _ metadata) string {
				return strings.Replace(raw, "  ", " ", 1)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager, dir := openTest(t)
			raw, err := os.ReadFile(filepath.Join(dir, metadataFile))
			if err != nil {
				t.Fatal(err)
			}
			var meta metadata
			if err := json.Unmarshal(raw, &meta); err != nil {
				t.Fatal(err)
			}
			mutated := tc.mutate(t, string(raw), meta)
			if mutated == string(raw) {
				t.Fatal("mutation did not change metadata")
			}
			if err := os.WriteFile(filepath.Join(dir, metadataFile), []byte(mutated), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "parse key metadata") {
				t.Fatalf("Open error = %v, want parse key metadata failure (manager=%v)", err, manager != nil)
			}
		})
	}
}

func TestOpenRejectsFileStateMatrix(t *testing.T) {
	t.Run("broad metadata permissions", func(t *testing.T) {
		_, dir := openTest(t)
		if err := os.Chmod(filepath.Join(dir, metadataFile), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "permissions are too open") {
			t.Fatalf("Open error = %v, want permissions error", err)
		}
	})

	t.Run("symlink metadata", func(t *testing.T) {
		_, dir := openTest(t)
		metaPath := filepath.Join(dir, metadataFile)
		target := filepath.Join(t.TempDir(), "keys.json")
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(metaPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, metaPath); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "regular non-symlink") {
			t.Fatalf("Open error = %v, want symlink rejection", err)
		}
	})

	t.Run("non-regular metadata", func(t *testing.T) {
		_, dir := openTest(t)
		metaPath := filepath.Join(dir, metadataFile)
		if err := os.Remove(metaPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(metaPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "regular non-symlink") {
			t.Fatalf("Open error = %v, want non-regular rejection", err)
		}
	})

	t.Run("broad key permissions", func(t *testing.T) {
		manager, dir := openTest(t)
		if err := os.Chmod(filepath.Join(dir, manager.ActiveKID()+".pem"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "permissions are too open") {
			t.Fatalf("Open error = %v, want permissions error", err)
		}
	})

	t.Run("symlink key file", func(t *testing.T) {
		manager, dir := openTest(t)
		keyPath := filepath.Join(dir, manager.ActiveKID()+".pem")
		target := filepath.Join(t.TempDir(), "key.pem")
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(keyPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, keyPath); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "regular non-symlink") {
			t.Fatalf("Open error = %v, want symlink rejection", err)
		}
	})

	t.Run("non-regular key file", func(t *testing.T) {
		manager, dir := openTest(t)
		keyPath := filepath.Join(dir, manager.ActiveKID()+".pem")
		if err := os.Remove(keyPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(keyPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "regular non-symlink") {
			t.Fatalf("Open error = %v, want non-regular rejection", err)
		}
	})

	t.Run("missing active key", func(t *testing.T) {
		manager, dir := openTest(t)
		if err := os.Remove(filepath.Join(dir, manager.ActiveKID()+".pem")); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil {
			t.Fatal("missing active key must fail startup")
		}
	})

	t.Run("invalid active key PEM", func(t *testing.T) {
		manager, dir := openTest(t)
		keyPath := filepath.Join(dir, manager.ActiveKID()+".pem")
		if err := os.WriteFile(keyPath, []byte("not a private key"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "invalid private key PEM") {
			t.Fatalf("Open error = %v, want invalid PEM", err)
		}
	})

	t.Run("thumbprint mismatch", func(t *testing.T) {
		manager, dir := openTest(t)
		_, otherKey := testKID(t)
		writeTestKey(t, dir, manager.ActiveKID(), otherKey)
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "thumbprint") {
			t.Fatalf("Open error = %v, want thumbprint mismatch", err)
		}
	})

	t.Run("unexpired retiring key required", func(t *testing.T) {
		dir := keyTestDir(t)
		now := time.Now().Unix()
		kidActive, keyActive := testKID(t)
		kidRetiring, _ := testKID(t)
		writeTestKey(t, dir, kidActive, keyActive)
		meta := metadata{
			Version:   1,
			ActiveKID: kidActive,
			Keys: []KeyMeta{
				{KID: kidActive, Status: StatusActive, CreatedAt: now, ActivatedAt: now},
				{KID: kidRetiring, Status: StatusRetiring, CreatedAt: now - 10, ActivatedAt: now - 10, RetiresAt: int64Ptr(now + 3600)},
			},
		}
		writeTestMetadata(t, dir, meta)
		if _, err := Open(dir); err == nil {
			t.Fatal("missing unexpired retiring key must fail startup")
		}
		corruptPath := filepath.Join(dir, kidRetiring+".pem")
		if err := os.WriteFile(corruptPath, []byte("corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "invalid private key PEM") {
			t.Fatalf("Open error = %v, want invalid PEM", err)
		}
	})

	t.Run("optional retired file still validates permissions", func(t *testing.T) {
		dir := keyTestDir(t)
		now := time.Now().Unix()
		kidActive, keyActive := testKID(t)
		kidRetired, _ := testKID(t)
		writeTestKey(t, dir, kidActive, keyActive)
		retiredPath := filepath.Join(dir, kidRetired+".pem")
		if err := os.WriteFile(retiredPath, []byte("ignored"), 0o644); err != nil {
			t.Fatal(err)
		}
		meta := metadata{
			Version:   1,
			ActiveKID: kidActive,
			Keys: []KeyMeta{
				{KID: kidActive, Status: StatusActive, CreatedAt: now, ActivatedAt: now},
				{KID: kidRetired, Status: StatusRetired, CreatedAt: now - 10, ActivatedAt: now - 10, RetiresAt: int64Ptr(now - 5)},
			},
		}
		writeTestMetadata(t, dir, meta)
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "permissions are too open") {
			t.Fatalf("Open error = %v, want permissions error", err)
		}
	})

	t.Run("unreferenced pem", func(t *testing.T) {
		_, dir := openTest(t)
		if err := os.WriteFile(filepath.Join(dir, "orphan.pem"), []byte("orphan"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "unreferenced key file") {
			t.Fatalf("Open error = %v, want unreferenced key rejection", err)
		}
	})

	t.Run("temporary file", func(t *testing.T) {
		_, dir := openTest(t)
		if err := os.WriteFile(filepath.Join(dir, metadataFile+".tmp"), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "temporary file") {
			t.Fatalf("Open error = %v, want temporary file rejection", err)
		}
	})

	t.Run("key file without metadata", func(t *testing.T) {
		dir := keyTestDir(t)
		if err := os.WriteFile(filepath.Join(dir, "orphan.pem"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "without key metadata") {
			t.Fatalf("orphan key = %v", err)
		}
	})

	t.Run("temp file without metadata", func(t *testing.T) {
		dir := keyTestDir(t)
		if err := os.WriteFile(filepath.Join(dir, "partial.tmp"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "without key metadata") {
			t.Fatalf("orphan temp = %v", err)
		}
	})
}

func TestOpenRejectsBrokenKeyDirectories(t *testing.T) {
	t.Run("corrupt metadata", func(t *testing.T) {
		_, dir := openTest(t)
		if err := os.WriteFile(filepath.Join(dir, metadataFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "parse key metadata") {
			t.Fatalf("corrupt metadata = %v", err)
		}
	})

	t.Run("active key missing", func(t *testing.T) {
		manager, dir := openTest(t)
		raw, err := os.ReadFile(filepath.Join(dir, metadataFile))
		if err != nil {
			t.Fatal(err)
		}
		var meta metadata
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatal(err)
		}
		otherKID, _ := testKID(t)
		meta.ActiveKID = otherKID
		writeTestMetadata(t, dir, meta)
		if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "active key is missing") {
			t.Fatalf("missing active key = %v (existing active %s)", err, manager.ActiveKID())
		}
	})
}

func TestEmergencyRotationEvictsAndCleansFiles(t *testing.T) {
	manager, dir := openTest(t)
	first := manager.ActiveKID()
	base := time.Now().Unix()
	if initial := manager.Keys()[0].ActivatedAt; base < initial {
		base = initial
	}
	if _, err := manager.Rotate(base, base+3600); err != nil {
		t.Fatal(err)
	}
	second := manager.ActiveKID()
	entry, retired, err := manager.EmergencyRotate(base + 10)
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
	if len(manager.privs) != 1 {
		t.Fatalf("prior keys remained in memory: %d loaded", len(manager.privs))
	}
	if _, ok := manager.PublicKey(first); ok {
		t.Fatal("first prior key must not verify")
	}
	if _, ok := manager.PublicKey(second); ok {
		t.Fatal("second prior key must not verify")
	}
	for _, kid := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(dir, kid+".pem")); err != nil {
			t.Fatalf("prior key file %s missing before cleanup: %v", kid, err)
		}
	}
	if err := manager.CleanupRetiredKeyFiles(); err != nil {
		t.Fatal(err)
	}
	for _, kid := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(dir, kid+".pem")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("prior key file %s still present after cleanup: %v", kid, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, entry.KID+".pem")); err != nil {
		t.Fatalf("new active key file missing: %v", err)
	}
	reloaded, err := Open(dir)
	if err != nil {
		t.Fatalf("reload after emergency rotation: %v", err)
	}
	if reloaded.ActiveKID() != entry.KID || len(reloaded.JWKS()) != 1 || len(reloaded.privs) != 1 {
		t.Fatalf("reloaded state active=%s jwks=%d privs=%d", reloaded.ActiveKID(), len(reloaded.JWKS()), len(reloaded.privs))
	}
	if pruned, err := reloaded.Prune(base + 20); err != nil || pruned != 2 {
		t.Fatalf("prune retired = %d %v", pruned, err)
	}
	if len(reloaded.Keys()) != 1 {
		t.Fatalf("metadata after prune = %+v", reloaded.Keys())
	}
}

func TestEmergencyCleanupIncludesPreviouslyRetiredLeftovers(t *testing.T) {
	dir := keyTestDir(t)
	now := time.Now().Unix()
	kidActive, keyActive := testKID(t)
	kidRetired, keyRetired := testKID(t)
	writeTestKey(t, dir, kidActive, keyActive)
	writeTestKey(t, dir, kidRetired, keyRetired)
	meta := metadata{
		Version:   1,
		ActiveKID: kidActive,
		Keys: []KeyMeta{
			{KID: kidRetired, Status: StatusRetired, CreatedAt: now - 100, ActivatedAt: now - 100, RetiresAt: int64Ptr(now - 50)},
			{KID: kidActive, Status: StatusActive, CreatedAt: now - 10, ActivatedAt: now - 10},
		},
	}
	writeTestMetadata(t, dir, meta)
	manager, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	entry, retired, err := manager.EmergencyRotate(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(retired) != 1 || retired[0] != kidActive {
		t.Fatalf("newly retired = %v, want only active key", retired)
	}
	if err := manager.CleanupRetiredKeyFiles(); err != nil {
		t.Fatal(err)
	}
	for _, kid := range []string{kidActive, kidRetired} {
		if _, err := os.Stat(filepath.Join(dir, kid+".pem")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired file %s still present: %v", kid, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, entry.KID+".pem")); err != nil {
		t.Fatalf("new active key file missing: %v", err)
	}
}

func rotateForPrune(t *testing.T) (*Manager, string, string, int64) {
	t.Helper()
	manager, dir := openTest(t)
	oldKID := manager.ActiveKID()
	base := time.Now().Unix()
	if initial := manager.Keys()[0].ActivatedAt; base < initial {
		base = initial
	}
	retiresAt := base + 3600
	if _, err := manager.Rotate(base, retiresAt); err != nil {
		t.Fatal(err)
	}
	return manager, dir, oldKID, retiresAt
}

func TestPruneDeletionFailureRetainsMetadataForRetry(t *testing.T) {
	manager, dir, oldKID, retiresAt := rotateForPrune(t)
	oldPath := filepath.Join(dir, oldKID+".pem")
	if err := os.Remove(oldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(oldPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldPath, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pruned, err := manager.Prune(retiresAt)
	if err == nil || pruned != 0 {
		t.Fatalf("Prune with deletion failure = %d %v, want error and 0", pruned, err)
	}
	if len(manager.Keys()) != 2 {
		t.Fatalf("metadata changed after failed file deletion: %+v", manager.Keys())
	}
	if err := os.RemoveAll(oldPath); err != nil {
		t.Fatal(err)
	}
	pruned, err = manager.Prune(retiresAt)
	if err != nil || pruned != 1 {
		t.Fatalf("Prune retry = %d %v, want 1", pruned, err)
	}
	if len(manager.Keys()) != 1 {
		t.Fatalf("metadata after retry = %+v", manager.Keys())
	}
}

func TestPruneMetadataFailureLeavesFilesDeletedAndRetries(t *testing.T) {
	manager, dir, oldKID, retiresAt := rotateForPrune(t)
	oldPath := filepath.Join(dir, oldKID+".pem")
	tmpDir := filepath.Join(dir, metadataFile+".tmp")
	if err := os.Mkdir(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pruned, err := manager.Prune(retiresAt)
	if err == nil || pruned != 0 {
		t.Fatalf("Prune with metadata failure = %d %v, want error and 0", pruned, err)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("key file must be removed before metadata commit, stat err = %v", err)
	}
	if len(manager.Keys()) != 2 {
		t.Fatalf("metadata must be restored after write failure: %+v", manager.Keys())
	}
	if err := os.Remove(tmpDir); err != nil {
		t.Fatal(err)
	}
	pruned, err = manager.Prune(retiresAt)
	if err != nil || pruned != 1 {
		t.Fatalf("Prune retry with missing file = %d %v, want 1", pruned, err)
	}
	if len(manager.Keys()) != 1 {
		t.Fatalf("metadata after retry = %+v", manager.Keys())
	}
}

func TestPruneToleratesAlreadyMissingFile(t *testing.T) {
	manager, dir, oldKID, retiresAt := rotateForPrune(t)
	if err := os.Remove(filepath.Join(dir, oldKID+".pem")); err != nil {
		t.Fatal(err)
	}
	pruned, err := manager.Prune(retiresAt)
	if err != nil || pruned != 1 {
		t.Fatalf("Prune with missing file = %d %v, want 1", pruned, err)
	}
}

func TestCleanupRetiredFilesReportsFailureAndRetries(t *testing.T) {
	manager, dir, oldKID, _ := rotateForPrune(t)
	if _, _, err := manager.EmergencyRotate(time.Now().Unix() + 10); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(dir, oldKID+".pem")
	if err := os.Remove(oldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(oldPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldPath, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.CleanupRetiredKeyFiles(); err == nil {
		t.Fatal("cleanup must report deletion failure")
	}
	if err := os.RemoveAll(oldPath); err != nil {
		t.Fatal(err)
	}
	if err := manager.CleanupRetiredKeyFiles(); err != nil {
		t.Fatalf("cleanup retry: %v", err)
	}
}
