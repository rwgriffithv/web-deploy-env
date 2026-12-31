package httpapi

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHTTPKeyMutationEndpointsAreRetired(t *testing.T) {
	env := newTestEnv(t)
	for _, path := range []string{
		"/auth/api/v1/admin/keys/rotate",
		"/auth/api/v1/admin/keys/emergency-rotate",
	} {
		result := env.request(t, "POST", path, map[string]any{}, serviceHeaders())
		if result.status != 404 {
			t.Fatalf("POST %s = %d %s, want 404 (endpoint retired)", path, result.status, result.raw)
		}
	}
	listed := env.request(t, "GET", "/auth/api/v1/admin/keys", nil, serviceHeaders())
	if listed.status != 200 {
		t.Fatalf("GET /admin/keys = %d %s", listed.status, listed.raw)
	}
	items, ok := listed.body["keys"].([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("GET /admin/keys payload = %s", listed.raw)
	}
}

func TestMaintenanceGCDoesNotPruneKeys(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")
	_, session := env.login(t, "alice", "password123", "app")
	if session["sessionToken"] == "" {
		t.Fatalf("login session = %v", session)
	}

	keyDir := env.server.cfg.KeyDir
	entriesBefore, err := os.ReadDir(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	activeKID := env.server.keys.ActiveKID()
	activePEM := filepath.Join(keyDir, activeKID+".pem")

	gc := env.request(t, "POST", "/auth/api/v1/admin/maintenance/gc", nil, serviceHeaders())
	if gc.status != 200 {
		t.Fatalf("maintenance GC = %d %s", gc.status, gc.raw)
	}
	if _, present := gc.body["keysPruned"]; present {
		t.Fatalf("GC response still exposes removed keysPruned field: %s", gc.raw)
	}
	if _, err := os.Stat(activePEM); err != nil {
		t.Fatalf("GC removed active key file: %v", err)
	}
	entriesAfter, err := os.ReadDir(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entriesAfter) != len(entriesBefore) {
		t.Fatalf("GC changed key directory entries: before=%d after=%d", len(entriesBefore), len(entriesAfter))
	}
}
