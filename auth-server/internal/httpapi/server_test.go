package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
)

type testEnv struct {
	server *Server
	http   *httptest.Server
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
		t.Fatalf("X-Client-IP from a private peer must be honored, got %q", got)
	}
	if got := clientIP(request("172.18.0.4:5000", map[string]string{"CF-Connecting-IP": "198.51.100.9"})); got != "198.51.100.9" {
		t.Fatalf("CF-Connecting-IP from a private peer must be honored, got %q", got)
	}
	if got := clientIP(request("172.18.0.4:5000", map[string]string{"X-Client-IP": "not-an-ip", "CF-Connecting-IP": "198.51.100.9"})); got != "198.51.100.9" {
		t.Fatalf("invalid X-Client-IP must fall through to CF-Connecting-IP, got %q", got)
	}
	if got := clientIP(request("203.0.113.1:5000", map[string]string{"X-Client-IP": "203.0.113.7", "CF-Connecting-IP": "198.51.100.9"})); got != "203.0.113.1" {
		t.Fatalf("headers from a public peer must be ignored, got %q", got)
	}
	if got := clientIP(request("172.18.0.4:5000", map[string]string{"X-Forwarded-For": "203.0.113.7"})); got != "172.18.0.4" {
		t.Fatalf("X-Forwarded-For must never be trusted, got %q", got)
	}
}

func newTestEnv(t testing.TB) *testEnv {
	t.Helper()
	dir := t.TempDir()
	values := map[string]string{
		"AUTH_DATA_DIR":                                   filepath.Join(dir, "auth"),
		"AUTH_DB_PATH":                                    filepath.Join(dir, "auth", "db", "auth.db"),
		"AUTH_API_TOKEN":                                  "test-api-token",
		"AUTH_SIGNING_SECRET":                             "test-signing-secret",
		"AUTH_LOGIN_RATE_LIMIT_PER_IP":                    "1000",
		"AUTH_LOGIN_RATE_LIMIT_PER_IDENTIFIER":            "1000",
		"AUTH_REFRESH_RATE_LIMIT_PER_IP":                  "1000",
		"AUTH_TOKEN_CONFIRM_RATE_LIMIT_PER_IP":            "1000",
		"AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IP":          "1000",
		"AUTH_CHANGE_PASSWORD_RATE_LIMIT_PER_IDENTIFIER":  "1000",
		"AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IP":         "1000",
		"AUTH_ACCOUNT_MUTATION_RATE_LIMIT_PER_IDENTIFIER": "1000",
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
	return &testEnv{server: server, http: ts}
}

func (e *testEnv) do(
	t testing.TB,
	method, path string,
	body any,
	headers map[string]string,
) (int, map[string]any) {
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

func (e *testEnv) createUser(t testing.TB, username, password string) string {
	t.Helper()
	status, body := e.do(t, "POST", "/auth/api/v1/users",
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

func (e *testEnv) login(t testing.TB, username, password string) (int, map[string]any) {
	t.Helper()
	return e.do(t, "POST", "/auth/api/v1/login",
		map[string]any{"identifier": username, "password": password}, nil)
}

func TestHealthAndServiceToken(t *testing.T) {
	env := newTestEnv(t)
	if status, _ := env.do(t, "GET", "/healthz", nil, nil); status != 200 {
		t.Fatalf("health = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/users", nil, nil); status != 401 {
		t.Fatalf("management without token = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/users", nil, serviceHeaders()); status != 200 {
		t.Fatalf("management with token = %d", status)
	}
}

func TestLoginMeAndErrors(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "alice", "password123")

	status, body := env.login(t, "alice", "wrong-password")
	if status != 401 || body["error"] != "invalid_credentials" {
		t.Fatalf("wrong password: %d %v", status, body)
	}
	if status, _ := env.login(t, "nobody", "password123"); status != 401 {
		t.Fatalf("unknown user = %d", status)
	}

	status, body = env.login(t, "alice", "password123")
	if status != 200 {
		t.Fatalf("login = %d %v", status, body)
	}
	access, _ := body["accessToken"].(string)
	refresh, _ := body["refreshToken"].(string)
	if access == "" || refresh == "" {
		t.Fatalf("login must return both tokens: %v", body)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/me", nil, bearer(access)); status != 200 {
		t.Fatalf("me = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/me", nil, bearer("bogus")); status != 401 {
		t.Fatalf("me with bogus token = %d", status)
	}
}

func TestFailedLoginAuditDoesNotStoreIdentifier(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "alice", "password123")

	const mistyped = "mistyped-password-value"
	if status, _ := env.login(t, "alice", mistyped); status != 401 {
		t.Fatalf("known-user failure = %d", status)
	}
	if status, _ := env.login(t, mistyped, "password123"); status != 401 {
		t.Fatalf("unknown-user failure = %d", status)
	}

	status, body := env.do(t, "GET", "/auth/api/v1/events?type=login.failed&limit=10", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("events = %d %v", status, body)
	}
	items, ok := body["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("events = %v", body)
	}
	known := false
	for _, raw := range items {
		event, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("event = %v", raw)
		}
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(encoded, []byte(mistyped)) {
			t.Fatalf("failed-login audit must not store the submitted identifier: %s", encoded)
		}
		if event["sub"] == sub {
			known = true
		}
	}
	if !known {
		t.Fatal("known-account failure must be attributable by sub")
	}
}

func TestRefreshRotationAndReuseDetection(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "bob", "password123")
	_, body := env.login(t, "bob", "password123")
	firstRefresh, _ := body["refreshToken"].(string)

	status, rotated := env.do(t, "POST", "/auth/api/v1/refresh", map[string]any{"refreshToken": firstRefresh}, nil)
	if status != 200 {
		t.Fatalf("refresh = %d %v", status, rotated)
	}
	secondRefresh, _ := rotated["refreshToken"].(string)

	// Reusing the rotated-away token kills the whole family.
	status, reuse := env.do(t, "POST", "/auth/api/v1/refresh", map[string]any{"refreshToken": firstRefresh}, nil)
	if status != 401 || reuse["error"] != "refresh_reuse_detected" {
		t.Fatalf("reuse = %d %v", status, reuse)
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/refresh", map[string]any{"refreshToken": secondRefresh}, nil); status != 401 {
		t.Fatalf("family must be revoked, got %d", status)
	}
}

func TestLogoutRevokesFamily(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "carol", "password123")
	_, body := env.login(t, "carol", "password123")
	refresh, _ := body["refreshToken"].(string)
	access, _ := body["accessToken"].(string)

	if status, _ := env.do(t, "POST", "/auth/api/v1/logout", map[string]any{"refreshToken": refresh}, nil); status != 200 {
		t.Fatalf("logout = %d", status)
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/refresh", map[string]any{"refreshToken": refresh}, nil); status != 401 {
		t.Fatalf("refresh after logout = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/me", nil, bearer(access)); status != 401 {
		t.Fatalf("access token after logout = %d", status)
	}
}

func TestBanBlocksLoginUntilUnbanned(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "dave", "password123")

	status, banned := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/ban",
		map[string]any{"durationSeconds": 3600, "reason": "spam"}, serviceHeaders())
	if status != 200 || banned["bannedUntil"] == nil {
		t.Fatalf("ban = %d %v", status, banned)
	}
	status, body := env.login(t, "dave", "password123")
	if status != 403 || body["error"] != "account_banned" || body["bannedUntil"] == nil {
		t.Fatalf("banned login = %d %v", status, body)
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/ban", map[string]any{}, serviceHeaders()); status != 400 {
		t.Fatalf("ban without duration = %d", status)
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/unban", nil, serviceHeaders()); status != 200 {
		t.Fatal("unban")
	}
	if status, _ := env.login(t, "dave", "password123"); status != 200 {
		t.Fatalf("login after unban = %d", status)
	}
}

func TestAdminPasswordResetIsIdempotent(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "erin", "password123")
	_, body := env.login(t, "erin", "password123")
	access, _ := body["accessToken"].(string)

	status, same := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/password",
		map[string]any{"password": "password123"}, serviceHeaders())
	if status != 200 || same["changed"] != false {
		t.Fatalf("matching reset = %d %v", status, same)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/me", nil, bearer(access)); status != 200 {
		t.Fatalf("matching reset must not revoke sessions, got %d", status)
	}

	status, changed := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/password",
		map[string]any{"password": "erin-new-password"}, serviceHeaders())
	if status != 200 || changed["changed"] != true {
		t.Fatalf("changed reset = %d %v", status, changed)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/me", nil, bearer(access)); status != 401 {
		t.Fatalf("changed reset must revoke sessions, got %d", status)
	}
}

func TestChangePasswordRateLimit(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "gina", "password123")
	_, body := env.login(t, "gina", "password123")
	access, _ := body["accessToken"].(string)
	if _, err := env.server.settings.Update(context.Background(), settings.Patch{
		"change_password_rate_limit_per_identifier": json.RawMessage("2"),
	}); err != nil {
		t.Fatal(err)
	}

	wrong := map[string]any{"currentPassword": "wrong-password", "newPassword": "newpassword123"}
	for attempt := 0; attempt < 2; attempt++ {
		if status, payload := env.do(t, "POST", "/auth/api/v1/change-password", wrong, bearer(access)); status != 401 {
			t.Fatalf("wrong password attempt %d = %d %v", attempt, status, payload)
		}
	}
	if status, payload := env.do(t, "POST", "/auth/api/v1/change-password", wrong, bearer(access)); status != 429 {
		t.Fatalf("exhausted per-account bucket = %d %v", status, payload)
	}

	// A correct current password is not blocked by the failure bucket, matching
	// login's per-identifier semantics.
	status, payload := env.do(t, "POST", "/auth/api/v1/change-password",
		map[string]any{"currentPassword": "password123", "newPassword": "newpassword123"}, bearer(access))
	if status != 200 {
		t.Fatalf("correct password after failures = %d %v", status, payload)
	}

	status, events := env.do(t, "GET", "/auth/api/v1/events?type=password.change_failed", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("events = %d %v", status, events)
	}
	if total, _ := events["total"].(float64); total < 2 {
		t.Fatalf("failed password proofs must be audited, total = %v", events["total"])
	}
}

func TestAccountMutationRateLimit(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "hank", "password123")
	_, body := env.login(t, "hank", "password123")
	access, _ := body["accessToken"].(string)
	if _, err := env.server.settings.Update(context.Background(), settings.Patch{
		"account_mutation_rate_limit_per_identifier": json.RawMessage("2"),
	}); err != nil {
		t.Fatal(err)
	}

	change := map[string]any{"name": "Hank"}
	for attempt := 0; attempt < 2; attempt++ {
		if status, payload := env.do(t, "PATCH", "/auth/api/v1/me", change, bearer(access)); status != 200 {
			t.Fatalf("patch attempt %d = %d %v", attempt, status, payload)
		}
	}
	if status, payload := env.do(t, "PATCH", "/auth/api/v1/me", change, bearer(access)); status != 429 {
		t.Fatalf("patch over limit = %d %v", status, payload)
	}

	// The per-account bucket survives a fresh login token.
	_, body = env.login(t, "hank", "password123")
	access, _ = body["accessToken"].(string)
	if status, payload := env.do(t, "PATCH", "/auth/api/v1/me", change, bearer(access)); status != 429 {
		t.Fatalf("fresh token must share the account bucket = %d %v", status, payload)
	}
}

func TestRevokeRateLimit(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "ivy", "password123")
	if _, err := env.server.settings.Update(context.Background(), settings.Patch{
		"account_mutation_rate_limit_per_identifier": json.RawMessage("1"),
	}); err != nil {
		t.Fatal(err)
	}

	_, body := env.login(t, "ivy", "password123")
	access, _ := body["accessToken"].(string)
	if status, payload := env.do(t, "POST", "/auth/api/v1/revoke", nil, bearer(access)); status != 200 {
		t.Fatalf("first revoke = %d %v", status, payload)
	}

	_, body = env.login(t, "ivy", "password123")
	access, _ = body["accessToken"].(string)
	if status, payload := env.do(t, "POST", "/auth/api/v1/revoke", nil, bearer(access)); status != 429 {
		t.Fatalf("revoke over limit = %d %v", status, payload)
	}
}

func TestAccountTokens(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "frank", "password123")

	status, minted := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/tokens",
		map[string]any{"purpose": "verify", "ttlSeconds": 600}, serviceHeaders())
	if status != 201 {
		t.Fatalf("mint = %d %v", status, minted)
	}
	raw, _ := minted["token"].(string)

	status, listed := env.do(t, "GET", "/auth/api/v1/users/"+sub+"/tokens?purpose=verify", nil, serviceHeaders())
	if status != 200 || listed["total"] != float64(1) {
		t.Fatalf("list = %d %v", status, listed)
	}
	if _, hasToken := listed["items"]; !hasToken {
		t.Fatal("metadata list must have items")
	}

	if status, _ := env.do(t, "POST", "/auth/api/v1/tokens/confirm", map[string]any{"token": raw, "purpose": "verify"}, nil); status != 401 {
		t.Fatal("confirm requires the service token")
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/tokens/confirm", map[string]any{"token": raw, "purpose": "invite"}, serviceHeaders()); status != 401 {
		t.Fatal("purpose must match exactly")
	}
	status, confirmed := env.do(t, "POST", "/auth/api/v1/tokens/confirm", map[string]any{"token": raw, "purpose": "verify"}, serviceHeaders())
	if status != 200 || confirmed["sub"] != sub || confirmed["username"] != "frank" {
		t.Fatalf("confirm = %d %v", status, confirmed)
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/tokens/confirm", map[string]any{"token": raw, "purpose": "verify"}, serviceHeaders()); status != 401 {
		t.Fatal("token is single use")
	}

	events, err := env.server.db.ListEvents(context.Background(), sub, "token.consumed", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].IP == nil || *events[0].IP != "127.0.0.1" {
		t.Fatalf("token.consumed audit must record the resolved client IP: %+v", events)
	}
}

func TestDeletedUsernameStaysReservedUntilPermanentDelete(t *testing.T) {
	env := newTestEnv(t)
	oldSub := env.createUser(t, "reuse-me", "password123")

	if status, _ := env.do(t, "DELETE", "/auth/api/v1/users/"+oldSub, nil, serviceHeaders()); status != 200 {
		t.Fatalf("delete = %d", status)
	}
	if status, _ := env.login(t, "reuse-me", "password123"); status == 200 {
		t.Fatalf("deleted account must not log in: %d", status)
	}

	// Tombstones reserve the username: creation must not purge a record.
	status, body := env.do(t, "POST", "/auth/api/v1/users",
		map[string]any{"username": "REUSE-ME", "name": "Reuse", "password": "password456"}, serviceHeaders())
	if status != 409 || body["error"] != "username_reserved" {
		t.Fatalf("reserved username = %d %v", status, body)
	}

	// Live listing hides tombstones; the deleted filter exposes them with the
	// deletion timestamp so an admin can choose to purge.
	status, live := env.do(t, "GET", "/auth/api/v1/users?username=reuse-me", nil, serviceHeaders())
	if status != 200 || live["total"] != float64(0) {
		t.Fatalf("live list = %d %v", status, live)
	}
	status, deleted := env.do(t, "GET", "/auth/api/v1/users?deleted=true&username=reuse-me", nil, serviceHeaders())
	items, _ := deleted["items"].([]any)
	if status != 200 || len(items) != 1 {
		t.Fatalf("deleted list = %d %v", status, deleted)
	}
	item, _ := items[0].(map[string]any)
	if item["sub"] != oldSub || item["deletedAt"] == nil {
		t.Fatalf("deleted list item = %v", item)
	}

	// Purging is an explicit second step and only applies to tombstones.
	liveSub := env.createUser(t, "still-here", "password123")
	status, body = env.do(t, "DELETE", "/auth/api/v1/users/"+liveSub+"?purge=true", nil, serviceHeaders())
	if status != 409 || body["error"] != "user_not_deleted" {
		t.Fatalf("purge live account = %d %v", status, body)
	}
	if status, _ := env.do(t, "DELETE", "/auth/api/v1/users/"+oldSub+"?purge=true", nil, serviceHeaders()); status != 200 {
		t.Fatalf("purge = %d", status)
	}

	// Only now is the username reusable, and it creates a new identity.
	newSub := env.createUser(t, "REUSE-ME", "password456")
	if newSub == oldSub {
		t.Fatal("recreation must create a new identity")
	}
	if status, _ := env.login(t, "reuse-me", "password456"); status != 200 {
		t.Fatalf("new account must log in: %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/users/"+oldSub, nil, serviceHeaders()); status != 404 {
		t.Fatalf("purged tombstone should be gone: %d", status)
	}
}

func TestSettingsIntrospectionAndGC(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "gina", "password123")
	_, body := env.login(t, "gina", "password123")
	access, _ := body["accessToken"].(string)

	status, settings := env.do(t, "GET", "/auth/api/v1/settings", nil, serviceHeaders())
	if status != 200 || settings["definitions"] == nil {
		t.Fatalf("settings = %d %v", status, settings)
	}
	status, _ = env.do(t, "PATCH", "/auth/api/v1/settings", map[string]any{"access_ttl_seconds": 120}, serviceHeaders())
	if status != 200 {
		t.Fatalf("patch = %d", status)
	}
	if status, _ := env.do(t, "PATCH", "/auth/api/v1/settings", map[string]any{"access_ttl_seconds": 1}, serviceHeaders()); status != 400 {
		t.Fatal("out-of-range patch must fail")
	}

	status, active := env.do(t, "POST", "/auth/api/v1/introspect", map[string]any{"accessToken": access}, serviceHeaders())
	if status != 200 || active["active"] != true || active["sub"] != sub {
		t.Fatalf("introspect = %d %v", status, active)
	}
	if _, inactive := env.do(t, "POST", "/auth/api/v1/introspect", map[string]any{"accessToken": "bogus"}, serviceHeaders()); inactive["active"] != false {
		t.Fatal("bogus introspection is inactive")
	}

	status, gc := env.do(t, "POST", "/auth/api/v1/maintenance/gc", nil, serviceHeaders())
	if status != 200 || gc["pruned"] == nil {
		t.Fatalf("gc = %d %v", status, gc)
	}
	status, stats := env.do(t, "GET", "/auth/api/v1/stats", nil, serviceHeaders())
	if status != 200 || stats["users"] == nil || stats["counters"] == nil {
		t.Fatalf("stats = %d %v", status, stats)
	}
}

func TestPasswordResetFlow(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "hank", "password123")

	status, requested := env.do(t, "POST", "/auth/api/v1/password-reset/request",
		map[string]any{"identifier": "hank"}, serviceHeaders())
	if status != 200 || requested["found"] != true {
		t.Fatalf("request = %d %v", status, requested)
	}
	raw, _ := requested["token"].(string)

	status, events := env.do(t, "GET", "/auth/api/v1/events?type=password.reset_requested&limit=1", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("reset audit events = %d %v", status, events)
	}
	resetItems, ok := events["items"].([]any)
	if !ok || len(resetItems) != 1 {
		t.Fatalf("reset audit events = %v", events)
	}
	resetEvent, ok := resetItems[0].(map[string]any)
	if !ok || resetEvent["metadata"] != nil {
		t.Fatalf("reset audit must rely on sub, not the submitted identifier: %v", resetEvent)
	}

	status, _ = env.do(t, "POST", "/auth/api/v1/password-reset/confirm",
		map[string]any{"token": raw, "newPassword": "reset-password-9"}, nil)
	if status != 200 {
		t.Fatalf("confirm = %d", status)
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/password-reset/confirm",
		map[string]any{"token": raw, "newPassword": "reset-password-9"}, nil); status != 401 {
		t.Fatal("reset token is single use")
	}
	if status, _ := env.login(t, "hank", "password123"); status != 401 {
		t.Fatal("old password must fail")
	}
	if status, _ := env.login(t, "hank", "reset-password-9"); status != 200 {
		t.Fatal("new password must work")
	}
}
