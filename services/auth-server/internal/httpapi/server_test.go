package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/config"
)

type testEnv struct {
	server *Server
	http   *httptest.Server
	dbPath string
}

func newTestEnv(t testing.TB) *testEnv {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "auth", "db", "auth.db")
	values := map[string]string{
		"AUTH_DATA_DIR":                                    filepath.Join(dir, "auth"),
		"AUTH_DB_PATH":                                     dbPath,
		"AUTH_KEY_DIR":                                     filepath.Join(dir, "auth", "keys"),
		"AUTH_API_TOKEN":                                   "test-api-token",
		"AUTH_ISSUER":                                      "https://auth.test",
		"AUTH_LOGIN_RATE_LIMIT_PER_IP":                     "100000",
		"AUTH_LOGIN_RATE_LIMIT_PER_IDENTIFIER":             "100000",
		"AUTH_TOKEN_CONFIRM_RATE_LIMIT_PER_IP":             "100000",
		"AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IP":           "100000",
		"AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IDENTIFIER":   "100000",
		"AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IP":          "100000",
		"AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IDENTIFIER":  "100000",
		"AUTH_ACCESS_TOKEN_MINT_RATE_LIMIT_PER_SESSION":    "100000",
		"AUTH_ACCESS_INTROSPECT_RATE_LIMIT_PER_CLIENT":     "100000",
		"AUTH_CAPABILITY_MINT_RATE_LIMIT_PER_CLIENT":       "100000",
		"AUTH_CAPABILITY_INTROSPECT_RATE_LIMIT_PER_CLIENT": "100000",
		"AUTH_SESSION_IDLE_TTL_SECONDS":                    "1800",
		"AUTH_SESSION_ABSOLUTE_TTL_SECONDS":                "43200",
		"AUTH_ACCESS_TTL_SECONDS":                          "900",
	}
	cfg, err := config.Load(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = server.Close()
	})
	return &testEnv{server: server, http: ts, dbPath: dbPath}
}

func (e *testEnv) do(t testing.TB, method, path string, body any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, e.http.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed
}

func serviceHeaders() map[string]string {
	return map[string]string{"Authorization": "Bearer test-api-token"}
}

func bearer(raw string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + raw}
}

func (e *testEnv) doRaw(t testing.TB, method, path string, body io.Reader, contentType string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, e.http.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed
}

func (e *testEnv) createClient(t testing.TB, id, kind string, canIntrospect bool, audiences []string, scopes map[string][]string) {
	t.Helper()
	status, body := e.do(t, "PUT", "/auth/api/v1/admin/clients/"+id, map[string]any{
		"name": id, "kind": kind, "enabled": true,
		"canIntrospect": canIntrospect, "audiences": audiences, "scopes": scopes,
	}, serviceHeaders())
	if status != 200 {
		t.Fatalf("create client %s: %d %v", id, status, body)
	}
}

func (e *testEnv) createServiceClient(t testing.TB, id string, canIntrospect bool, audience string) string {
	t.Helper()
	e.createClient(t, id, "service", canIntrospect, []string{audience}, map[string][]string{audience: {"service:call"}})
	status, body := e.do(t, "POST", "/auth/api/v1/admin/clients/"+id+"/secrets", map[string]any{}, serviceHeaders())
	if status != 201 {
		t.Fatalf("create secret %s: %d %v", id, status, body)
	}
	secret, _ := body["secret"].(string)
	if secret == "" {
		t.Fatalf("create secret %s: no secret in %v", id, body)
	}
	return secret
}

func (e *testEnv) createUser(t testing.TB, username, password string) string {
	t.Helper()
	status, body := e.do(t, "POST", "/auth/api/v1/admin/users",
		map[string]any{"username": username, "name": username, "password": password}, serviceHeaders())
	if status != 201 {
		t.Fatalf("create user %s: %d %v", username, status, body)
	}
	sub, _ := body["sub"].(string)
	if sub == "" {
		t.Fatalf("create user %s: no sub in %v", username, body)
	}
	return sub
}

func (e *testEnv) login(t testing.TB, username, password, clientID string) (int, map[string]any) {
	t.Helper()
	return e.do(t, "POST", "/auth/api/v1/sessions",
		map[string]any{"identifier": username, "password": password, "clientId": clientID}, nil)
}

func mustString(t testing.TB, body map[string]any, key string) string {
	t.Helper()
	value, _ := body[key].(string)
	if value == "" {
		t.Fatalf("missing %s in %v", key, body)
	}
	return value
}

func TestHealthAndManagementAuth(t *testing.T) {
	env := newTestEnv(t)
	if status, _ := env.do(t, "GET", "/healthz", nil, nil); status != 200 {
		t.Fatalf("health = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/admin/users", nil, nil); status != 401 {
		t.Fatalf("management without token = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/admin/users", nil, serviceHeaders()); status != 200 {
		t.Fatalf("management with token = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/users", nil, serviceHeaders()); status != 404 {
		t.Fatalf("removed management path = %d", status)
	}
}

func TestLoginSessionAndLogout(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")

	if status, body := env.login(t, "alice", "wrong-password", "app"); status != 401 || body["error"] != "invalid_credentials" {
		t.Fatalf("wrong password: %d %v", status, body)
	}
	if status, body := env.login(t, "alice", "password123", "unknown"); status != 401 || body["error"] != "invalid_client" {
		t.Fatalf("unknown client: %d %v", status, body)
	}
	status, body := env.login(t, "alice", "password123", "app")
	if status != 200 {
		t.Fatalf("login = %d %v", status, body)
	}
	token := mustString(t, body, "sessionToken")
	status, current := env.do(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(token))
	if status != 200 || current["user"] == nil {
		t.Fatalf("current = %d %v", status, current)
	}
	status, list := env.do(t, "GET", "/auth/api/v1/sessions", nil, bearer(token))
	if status != 200 || len(list["items"].([]any)) != 1 {
		t.Fatalf("list = %d %v", status, list)
	}
	if status, _ := env.do(t, "DELETE", "/auth/api/v1/sessions/current", nil, bearer(token)); status != 200 {
		t.Fatalf("logout = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(token)); status != 401 {
		t.Fatalf("current after logout = %d", status)
	}
}

func TestAccessTokenJWKSAndIntrospection(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	verifier := env.createServiceClient(t, "verifier", true, "app")
	env.createUser(t, "alice", "password123")
	_, login := env.login(t, "alice", "password123", "app")
	token := mustString(t, login, "sessionToken")

	status, minted := env.do(t, "POST", "/auth/api/v1/sessions/current/access-tokens", map[string]any{
		"audience": "app", "scopes": []string{"profile:read"},
	}, bearer(token))
	if status != 201 {
		t.Fatalf("mint access = %d %v", status, minted)
	}
	accessToken := mustString(t, minted, "token")
	if status, _ := env.do(t, "POST", "/auth/api/v1/sessions/current/access-tokens", map[string]any{
		"audience": "app", "scopes": []string{"not-allowed"},
	}, bearer(token)); status != 403 {
		t.Fatalf("disallowed scope = %d", status)
	}

	status, jwks := env.do(t, "GET", "/auth/api/v1/jwks.json", nil, nil)
	if status != 200 || len(jwks["keys"].([]any)) == 0 {
		t.Fatalf("jwks = %d %v", status, jwks)
	}
	if status, _ := env.do(t, "GET", "/.well-known/jwks.json", nil, nil); status != 200 {
		t.Fatalf("public jwks = %d", status)
	}
	jwksRequest, err := http.NewRequest("GET", env.http.URL+"/.well-known/jwks.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	jwksResponse, err := http.DefaultClient.Do(jwksRequest)
	if err != nil {
		t.Fatal(err)
	}
	etag := jwksResponse.Header.Get("ETag")
	_ = jwksResponse.Body.Close()
	if etag == "" || jwksResponse.Header.Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("jwks headers = %q %q", etag, jwksResponse.Header.Get("Cache-Control"))
	}
	jwksRequest, err = http.NewRequest("GET", env.http.URL+"/.well-known/jwks.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	jwksRequest.Header.Set("If-None-Match", etag)
	jwksResponse, err = http.DefaultClient.Do(jwksRequest)
	if err != nil {
		t.Fatal(err)
	}
	_ = jwksResponse.Body.Close()
	if jwksResponse.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional jwks = %d", jwksResponse.StatusCode)
	}

	status, introspected := env.do(t, "POST", "/auth/api/v1/introspect", map[string]any{
		"token": accessToken, "audience": "app",
	}, bearer(verifier))
	if status != 200 || introspected["active"] != true {
		t.Fatalf("introspect = %d %v", status, introspected)
	}
}

func TestCapabilityLifecycle(t *testing.T) {
	env := newTestEnv(t)
	env.createServiceClient(t, "ingest", false, "storage")
	verifier := env.createServiceClient(t, "verifier", true, "storage")
	status, purpose := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/raw_asset_fetch", map[string]any{
		"audience": "storage-proxy", "description": "raw asset fetch",
		"defaultTtlSeconds": 300, "maxTtlSeconds": 600,
		"claimSchema": map[string]any{
			"required": []string{"bucket", "object_key"},
			"properties": map[string]any{
				"bucket":     map[string]any{"type": "string", "maxLength": 64},
				"object_key": map[string]any{"type": "string", "maxLength": 512},
				"max_bytes":  map[string]any{"type": "integer", "minimum": 1},
			},
		},
		"revocable": true, "serviceMinters": []string{"ingest"},
	}, serviceHeaders())
	if status != 200 {
		t.Fatalf("purpose = %d %v", status, purpose)
	}
	status, minted := env.do(t, "POST", "/auth/api/v1/capabilities", map[string]any{
		"purpose": "raw_asset_fetch",
		"claims":  map[string]any{"bucket": "media-raw", "object_key": "a/b.wav", "max_bytes": 100},
	}, bearer("unused"))
	if status != 401 {
		t.Fatalf("capability with session token = %d %v", status, minted)
	}
	ingest := env.createServiceClient(t, "ingest2", false, "storage")
	// ingest2 is not a minter.
	if status, _ := env.do(t, "POST", "/auth/api/v1/capabilities", map[string]any{
		"purpose": "raw_asset_fetch", "claims": map[string]any{"bucket": "b", "object_key": "k"},
	}, bearer(ingest)); status != 403 {
		t.Fatalf("unassigned minter = %d", status)
	}
	// Assign the original ingest client and mint.
	status, updated := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/raw_asset_fetch/minters", map[string]any{
		"serviceMinters": []string{"ingest"},
	}, serviceHeaders())
	if status != 200 {
		t.Fatalf("minters = %d %v", status, updated)
	}
	// Recreate a secret for ingest because createServiceClient above returned it.
	status, secretBody := env.do(t, "POST", "/auth/api/v1/admin/clients/ingest/secrets", map[string]any{}, serviceHeaders())
	if status != 201 {
		t.Fatalf("ingest secret = %d %v", status, secretBody)
	}
	ingestSecret := mustString(t, secretBody, "secret")
	status, minted = env.do(t, "POST", "/auth/api/v1/capabilities", map[string]any{
		"purpose": "raw_asset_fetch",
		"claims":  map[string]any{"bucket": "media-raw", "object_key": "a/b.wav", "max_bytes": 100},
	}, bearer(ingestSecret))
	if status != 201 {
		t.Fatalf("mint capability = %d %v", status, minted)
	}
	capabilityToken := mustString(t, minted, "token")
	status, introspected := env.do(t, "POST", "/auth/api/v1/capabilities/introspect", map[string]any{
		"token": capabilityToken, "audience": "storage-proxy", "purpose": "raw_asset_fetch",
	}, bearer(verifier))
	if status != 200 || introspected["active"] != true {
		t.Fatalf("introspect capability = %d %v", status, introspected)
	}
	if status, rejected := env.do(t, "POST", "/auth/api/v1/admin/capabilities/revoke", map[string]any{
		"token": capabilityToken, "reason": 123,
	}, serviceHeaders()); status != 400 || rejected["error"] != "invalid_reason" {
		t.Fatalf("revoke wrong-typed reason = %d %v", status, rejected)
	}
	if status, revoked := env.do(t, "POST", "/auth/api/v1/admin/capabilities/revoke", map[string]any{
		"token": capabilityToken, "reason": "test",
	}, serviceHeaders()); status != 200 {
		t.Fatalf("revoke = %d %v", status, revoked)
	}
	status, introspected = env.do(t, "POST", "/auth/api/v1/capabilities/introspect", map[string]any{
		"token": capabilityToken, "audience": "storage-proxy", "purpose": "raw_asset_fetch",
	}, bearer(verifier))
	if status != 200 || introspected["active"] != false {
		t.Fatalf("introspect revoked = %d %v", status, introspected)
	}
}

func TestCapabilityIntrospectionRequiresEnabledPurpose(t *testing.T) {
	env := newTestEnv(t)
	minter := env.createServiceClient(t, "minter", false, "storage")
	verifier := env.createServiceClient(t, "verifier", true, "storage")
	purposeBody := map[string]any{
		"audience": "storage-proxy",
		"claimSchema": map[string]any{
			"properties": map[string]any{
				"object_key": map[string]any{"type": "string"},
			},
		},
		"serviceMinters": []string{"minter"},
	}
	if status, body := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/asset_fetch",
		purposeBody, serviceHeaders()); status != 200 {
		t.Fatalf("create purpose = %d %v", status, body)
	}
	status, minted := env.do(t, "POST", "/auth/api/v1/capabilities", map[string]any{
		"purpose": "asset_fetch", "claims": map[string]any{"object_key": "a"},
	}, bearer(minter))
	if status != 201 {
		t.Fatalf("mint = %d %v", status, minted)
	}
	capabilityToken := mustString(t, minted, "token")
	introspect := func() bool {
		t.Helper()
		status, body := env.do(t, "POST", "/auth/api/v1/capabilities/introspect", map[string]any{
			"token": capabilityToken, "audience": "storage-proxy", "purpose": "asset_fetch",
		}, bearer(verifier))
		if status != 200 {
			t.Fatalf("introspect = %d %v", status, body)
		}
		return body["active"] == true
	}
	if !introspect() {
		t.Fatal("enabled purpose should introspect active")
	}

	disabled := map[string]any{}
	for key, value := range purposeBody {
		disabled[key] = value
	}
	disabled["enabled"] = false
	if status, body := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/asset_fetch",
		disabled, serviceHeaders()); status != 200 {
		t.Fatalf("disable purpose = %d %v", status, body)
	}
	if introspect() {
		t.Fatal("disabled purpose must introspect inactive")
	}

	delete(disabled, "enabled")
	if status, body := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/asset_fetch",
		disabled, serviceHeaders()); status != 200 {
		t.Fatalf("re-enable purpose = %d %v", status, body)
	}
	if !introspect() {
		t.Fatal("re-enabled purpose should introspect active")
	}
	if status, body := env.do(t, "DELETE", "/auth/api/v1/admin/capability-purposes/asset_fetch",
		nil, serviceHeaders()); status != 200 {
		t.Fatalf("delete purpose = %d %v", status, body)
	}
	if introspect() {
		t.Fatal("deleted purpose must introspect inactive")
	}
}

func TestDeactivationRevokesSessions(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	sub := env.createUser(t, "alice", "password123")
	_, body := env.login(t, "alice", "password123", "app")
	token := mustString(t, body, "sessionToken")
	if status, _ := env.do(t, "PATCH", "/auth/api/v1/admin/users/"+sub,
		map[string]any{"isActive": false}, serviceHeaders()); status != 200 {
		t.Fatalf("deactivate = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(token)); status != 401 {
		t.Fatalf("session after deactivation = %d", status)
	}
}

func TestPasswordChangeIssuesFreshSession(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")
	_, body := env.login(t, "alice", "password123", "app")
	oldToken := mustString(t, body, "sessionToken")
	status, changed := env.do(t, "POST", "/auth/api/v1/change-password", map[string]any{
		"currentPassword": "password123", "newPassword": "password456",
	}, bearer(oldToken))
	if status != 200 {
		t.Fatalf("change password = %d %v", status, changed)
	}
	fresh := mustString(t, changed, "sessionToken")
	if fresh == oldToken {
		t.Fatal("password change returned the old session token")
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(oldToken)); status != 401 {
		t.Fatalf("old session after password change = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(fresh)); status != 200 {
		t.Fatalf("fresh session after password change = %d", status)
	}
}

func TestBannedLoginAndConfig(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	sub := env.createUser(t, "alice", "password123")
	if status, _ := env.do(t, "POST", "/auth/api/v1/admin/users/"+sub+"/ban",
		map[string]any{"durationSeconds": 3600, "reason": "test"}, serviceHeaders()); status != 200 {
		t.Fatalf("ban = %d", status)
	}
	status, body := env.login(t, "alice", "password123", "app")
	if status != 403 || body["error"] != "account_banned" || body["bannedUntil"] == nil {
		t.Fatalf("banned login = %d %v", status, body)
	}
	status, cfg := env.do(t, "GET", "/config", nil, nil)
	if status != 200 || cfg["issuer"] != "https://auth.test" || cfg["jwksUrl"] == "" {
		t.Fatalf("config = %d %v", status, cfg)
	}
}

func TestKeyRotationUsesConservativeRetirementWindow(t *testing.T) {
	env := newTestEnv(t)
	status, rotated := env.do(t, "POST", "/auth/api/v1/admin/keys/rotate", map[string]any{}, serviceHeaders())
	if status != 200 {
		t.Fatalf("rotate = %d %v", status, rotated)
	}
	status, listed := env.do(t, "GET", "/auth/api/v1/admin/keys", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("list keys = %d %v", status, listed)
	}
	items, ok := listed["keys"].([]any)
	if !ok {
		t.Fatalf("keys payload = %v", listed)
	}
	var raw string
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok || entry["status"] != "retiring" {
			continue
		}
		raw, _ = entry["retiresAt"].(string)
	}
	if raw == "" {
		t.Fatalf("no retiring key with retiresAt in %v", listed)
	}
	retiresAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("retiresAt %q: %v", raw, err)
	}
	// Larger than the default capability max (1 h): the window uses the
	// maximum permitted settings so a later TTL reduction cannot cut it short.
	if !retiresAt.After(time.Now().Add(24 * time.Hour)) {
		t.Fatalf("retiresAt = %s, want beyond 24h", retiresAt)
	}
}

func TestWriteJSONDefaultsToNoStore(t *testing.T) {
	env := newTestEnv(t)
	recorder := httptest.NewRecorder()
	env.server.writeJSON(recorder, 200, map[string]string{"ok": "yes"})
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func TestClientIP(t *testing.T) {
	request := func(remote string, headers map[string]string) *http.Request {
		r := httptest.NewRequest("GET", "http://auth.local/healthz", nil)
		r.RemoteAddr = remote
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		return r
	}
	if got := clientIP(request("172.18.0.4:5000", map[string]string{"X-Client-IP": "203.0.113.7"})); got != "203.0.113.7" {
		t.Fatalf("X-Client-IP from private peer = %q", got)
	}
	if got := clientIP(request("203.0.113.1:5000", map[string]string{"X-Client-IP": "203.0.113.7"})); got != "203.0.113.1" {
		t.Fatalf("public peer header trust = %q", got)
	}
	if got := clientIP(request("172.18.0.4:5000", map[string]string{"X-Forwarded-For": "203.0.113.7"})); got != "172.18.0.4" {
		t.Fatalf("X-Forwarded-For trust = %q", got)
	}
}
