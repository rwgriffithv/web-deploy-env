package httpapi

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
)

func TestEmergencyRotationRemovesPriorKeysAndRevokesSessions(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")
	_, session := env.login(t, "alice", "password123", "app")
	token := mustString(t, session, "sessionToken")
	oldKID := env.server.keys.ActiveKID()
	oldPath := filepath.Join(env.server.cfg.KeyDir, oldKID+".pem")

	result := env.request(t, "POST", "/auth/api/v1/admin/keys/emergency-rotate", map[string]any{}, serviceHeaders())
	if result.status != 200 {
		t.Fatalf("emergency rotate = %d %s", result.status, result.raw)
	}
	newKID, _ := result.body["key"].(map[string]any)["kid"].(string)
	if newKID == "" || newKID == oldKID {
		t.Fatalf("emergency rotate key = %v", result.body["key"])
	}
	retired, _ := result.body["retiredKeys"].([]any)
	if len(retired) != 1 || retired[0] != oldKID {
		t.Fatalf("retiredKeys = %v, want [%s]", retired, oldKID)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prior key file still exists: %v", err)
	}
	if current := env.request(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(token)); current.status != 401 {
		t.Fatalf("session after emergency rotation = %d %s", current.status, current.raw)
	}
	jwks := env.request(t, "GET", "/auth/api/v1/jwks.json", nil, nil)
	if jwks.status != 200 {
		t.Fatalf("jwks = %d %s", jwks.status, jwks.raw)
	}
	items, _ := jwks.body["keys"].([]any)
	if len(items) != 1 {
		t.Fatalf("jwks after emergency rotation = %s", jwks.raw)
	}
	reloaded, err := keys.Open(env.server.cfg.KeyDir)
	if err != nil {
		t.Fatalf("reload after emergency rotation: %v", err)
	}
	if reloaded.ActiveKID() != newKID || len(reloaded.JWKS()) != 1 {
		t.Fatalf("reloaded keys active=%s jwks=%d", reloaded.ActiveKID(), len(reloaded.JWKS()))
	}
}

func TestEmergencyRotationDatabaseFailureRetainsPriorFiles(t *testing.T) {
	env := newTestEnv(t)
	oldKID := env.server.keys.ActiveKID()
	oldPath := filepath.Join(env.server.cfg.KeyDir, oldKID+".pem")
	if err := env.server.Close(); err != nil {
		t.Fatal(err)
	}
	result := env.request(t, "POST", "/auth/api/v1/admin/keys/emergency-rotate", map[string]any{}, serviceHeaders())
	if result.status != 500 || result.body["error"] != "internal_error" {
		t.Fatalf("emergency rotate with closed DB = %d %s, want 500 internal_error", result.status, result.raw)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("prior key file was deleted before DB revocation: %v", err)
	}
	newKID := env.server.keys.ActiveKID()
	if newKID == oldKID {
		t.Fatal("emergency rotation did not activate a new key before DB revocation")
	}
	jwks := env.server.keys.JWKS()
	if len(jwks) != 1 || jwks[0].KID != newKID {
		t.Fatalf("jwks after failed DB revocation = %+v", jwks)
	}
	foundRetired := false
	for _, entry := range env.server.keys.Keys() {
		if entry.KID == oldKID && entry.Status == keys.StatusRetired {
			foundRetired = true
		}
	}
	if !foundRetired {
		t.Fatalf("prior key metadata was not retained as retired: %+v", env.server.keys.Keys())
	}
	if err := env.server.keys.CleanupRetiredKeyFiles(); err != nil {
		t.Fatalf("cleanup retry: %v", err)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prior key file after cleanup retry: %v", err)
	}
}

func TestEmergencyRotationCleanupFailureIsLoggedAndRetriedByGC(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")
	_, session := env.login(t, "alice", "password123", "app")
	token := mustString(t, session, "sessionToken")
	oldKID := env.server.keys.ActiveKID()
	oldPath := filepath.Join(env.server.cfg.KeyDir, oldKID+".pem")
	if err := os.Remove(oldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(oldPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldPath, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	env.server.SetLogger(slog.New(slog.NewJSONHandler(&logs, nil)))

	result := env.request(t, "POST", "/auth/api/v1/admin/keys/emergency-rotate", map[string]any{}, serviceHeaders())
	if result.status != 200 {
		t.Fatalf("emergency rotate with cleanup failure = %d %s, want 200", result.status, result.raw)
	}
	if !strings.Contains(logs.String(), "emergency key file cleanup failed") {
		t.Fatalf("cleanup failure was not logged: %q", logs.String())
	}
	if current := env.request(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(token)); current.status != 401 {
		t.Fatalf("session after emergency rotation = %d %s", current.status, current.raw)
	}
	gcFailed := env.request(t, "POST", "/auth/api/v1/admin/maintenance/gc", nil, serviceHeaders())
	if gcFailed.status != 500 {
		t.Fatalf("GC with blocked retired file = %d %s, want 500", gcFailed.status, gcFailed.raw)
	}
	if err := os.RemoveAll(oldPath); err != nil {
		t.Fatal(err)
	}
	gcRetry := env.request(t, "POST", "/auth/api/v1/admin/maintenance/gc", nil, serviceHeaders())
	if gcRetry.status != 200 || gcRetry.body["keysPruned"] != float64(1) {
		t.Fatalf("GC retry = %d %s, want keysPruned 1", gcRetry.status, gcRetry.raw)
	}
	listed := env.request(t, "GET", "/auth/api/v1/admin/keys", nil, serviceHeaders())
	if listed.status != 200 || strings.Contains(listed.raw, oldKID) {
		t.Fatalf("retired key metadata remained after GC: %d %s", listed.status, listed.raw)
	}
}
