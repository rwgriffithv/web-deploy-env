package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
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

// --- Response-contract characterization -------------------------------------
//
// These tests freeze the wire contract of every auth response envelope. They
// are written against the current implementation and must stay green through
// the typed-response refactor. They assert key presence, JSON kinds, and the
// presence/absence branches, not map iteration order.

// doRaw returns the decoded top-level object with raw values so a test can
// observe key presence, omission, and JSON kinds without map[string]any
// coercing every number to float64.
func (e *testEnv) doRaw(
	t testing.TB,
	method, path string,
	body any,
	headers map[string]string,
) (int, map[string]json.RawMessage) {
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
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("%s %s: decode body: %v (%s)", method, path, err, raw)
		}
	}
	return resp.StatusCode, parsed
}

func rawKind(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "empty"
	}
	switch trimmed[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

func assertKeys(t testing.TB, label string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	got := make([]string, 0, len(object))
	for key := range object {
		got = append(got, key)
	}
	sort.Strings(got)
	expected := append([]string(nil), want...)
	sort.Strings(expected)
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s keys = [%s], want [%s]", label, strings.Join(got, " "), strings.Join(expected, " "))
	}
}

func assertKind(t testing.TB, label string, raw json.RawMessage, want string) {
	t.Helper()
	if got := rawKind(raw); got != want {
		t.Fatalf("%s kind = %s, want %s (%s)", label, got, want, raw)
	}
}

func assertBoolean(t testing.TB, label string, raw json.RawMessage, want bool) {
	t.Helper()
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("%s: decode boolean: %v", label, err)
	}
	if value != want {
		t.Fatalf("%s = %v, want %v", label, value, want)
	}
}

func jsonString(t testing.TB, raw json.RawMessage) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode string: %v", err)
	}
	return value
}

func rawObject(t testing.TB, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	assertKind(t, label, raw, "object")
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("%s: decode object: %v", label, err)
	}
	return object
}

func firstArrayObject(t testing.TB, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	assertKind(t, label, raw, "array")
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("%s: decode array: %v", label, err)
	}
	if len(items) == 0 {
		t.Fatalf("%s: array is empty", label)
	}
	return rawObject(t, label+"[0]", items[0])
}

func assertNumberFields(t testing.TB, label string, object map[string]json.RawMessage) {
	t.Helper()
	for key, value := range object {
		assertKind(t, label+"."+key, value, "number")
	}
}

func assertHasKeys(t testing.TB, label string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	for _, key := range want {
		if _, ok := object[key]; !ok {
			t.Fatalf("%s missing key %q (have %v)", label, key, object)
		}
	}
}

func assertOnlyKeys(t testing.TB, label string, object map[string]json.RawMessage, allowed ...string) {
	t.Helper()
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	for key := range object {
		if _, ok := set[key]; !ok {
			t.Fatalf("%s has unexpected key %q", label, key)
		}
	}
}

var identityUserKeys = []string{
	"sub", "username", "bannedUntil", "banReason", "name",
	"isActive", "createdAt", "updatedAt", "deletedAt",
}

func assertIdentityUserObject(t testing.TB, label string, object map[string]json.RawMessage) {
	t.Helper()
	assertKeys(t, label, object, identityUserKeys...)
	assertKind(t, label+".sub", object["sub"], "string")
	assertKind(t, label+".username", object["username"], "string")
	assertKind(t, label+".name", object["name"], "string")
	assertKind(t, label+".isActive", object["isActive"], "boolean")
}

func assertIdentityUser(t testing.TB, label string, raw json.RawMessage) {
	t.Helper()
	assertIdentityUserObject(t, label, rawObject(t, label, raw))
}

func assertTokenPairObject(t testing.TB, label string, object map[string]json.RawMessage) {
	t.Helper()
	assertKeys(t, label, object,
		"accessToken", "accessExpiresAt", "refreshToken", "refreshExpiresAt", "user")
	assertKind(t, label+".accessToken", object["accessToken"], "string")
	assertKind(t, label+".accessExpiresAt", object["accessExpiresAt"], "number")
	assertKind(t, label+".refreshToken", object["refreshToken"], "string")
	assertKind(t, label+".refreshExpiresAt", object["refreshExpiresAt"], "number")
	assertIdentityUser(t, label+".user", object["user"])
}

func assertSuccessResponse(t testing.TB, label string, raw json.RawMessage) {
	t.Helper()
	object := rawObject(t, label, raw)
	assertKeys(t, label, object, "success")
	assertBoolean(t, label+".success", object["success"], true)
}

// TestContractAuthCoreEnvelopes pins health, error, login, me, config,
// sessions, and logout.
func TestContractAuthCoreEnvelopes(t *testing.T) {
	env := newTestEnv(t)

	status, health := env.doRaw(t, "GET", "/healthz", nil, nil)
	if status != 200 {
		t.Fatalf("health status = %d", status)
	}
	assertKeys(t, "health", health, "status")
	assertKind(t, "health.status", health["status"], "string")

	status, failure := env.doRaw(t, "GET", "/auth/api/v1/users", nil, nil)
	if status != 401 {
		t.Fatalf("unauthorized status = %d", status)
	}
	assertKeys(t, "error", failure, "error")
	assertKind(t, "error.error", failure["error"], "string")

	sub := env.createUser(t, "contract-core", "password123")

	status, login := env.doRaw(t, "POST", "/auth/api/v1/login",
		map[string]any{"identifier": "contract-core", "password": "password123"}, nil)
	if status != 200 {
		t.Fatalf("login = %d %v", status, login)
	}
	assertTokenPairObject(t, "login", login)
	access := jsonString(t, login["accessToken"])
	refresh := jsonString(t, login["refreshToken"])

	status, me := env.doRaw(t, "GET", "/auth/api/v1/me", nil, bearer(access))
	if status != 200 {
		t.Fatalf("me = %d %v", status, me)
	}
	assertKeys(t, "me", me, "user", "expiresAt")
	assertIdentityUser(t, "me.user", me["user"])
	assertKind(t, "me.expiresAt", me["expiresAt"], "number")
	if got := jsonString(t, rawObject(t, "me.user", me["user"])["sub"]); got != sub {
		t.Fatalf("me.user.sub = %q, want %q", got, sub)
	}

	status, cfg := env.doRaw(t, "GET", "/auth/api/v1/config", nil, nil)
	if status != 200 {
		t.Fatalf("config = %d %v", status, cfg)
	}
	assertKeys(t, "config", cfg,
		"passwordMinLength", "accessTtlSeconds", "refreshTtlSeconds", "tokenTtlSeconds")
	assertNumberFields(t, "config", cfg)

	status, sessions := env.doRaw(t, "GET", "/auth/api/v1/sessions", nil, bearer(access))
	if status != 200 {
		t.Fatalf("sessions = %d %v", status, sessions)
	}
	assertKeys(t, "sessions", sessions, "items")
	session := firstArrayObject(t, "sessions.items", sessions["items"])
	assertKeys(t, "sessions.items[0]", session,
		"familyId", "jti", "createdAt", "expiresAt", "tokenVersion")
	assertKind(t, "sessions.items[0].expiresAt", session["expiresAt"], "number")
	assertKind(t, "sessions.items[0].tokenVersion", session["tokenVersion"], "number")

	status, logout := env.doRaw(t, "POST", "/auth/api/v1/logout",
		map[string]any{"refreshToken": refresh}, nil)
	if status != 200 {
		t.Fatalf("logout = %d %v", status, logout)
	}
	assertSuccessResponse(t, "logout", mustRaw(t, logout))
}

func mustRaw(t testing.TB, object map[string]json.RawMessage) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// TestContractAuthUserEnvelopes pins user management, both delete branches,
// password reset branches, ban/unban, and restore.
func TestContractAuthUserEnvelopes(t *testing.T) {
	env := newTestEnv(t)

	status, created := env.doRaw(t, "POST", "/auth/api/v1/users",
		map[string]any{"username": "contract-user", "name": "Contract", "password": "password123"},
		serviceHeaders())
	if status != 201 {
		t.Fatalf("createUser = %d %v", status, created)
	}
	assertIdentityUser(t, "createUser", mustRaw(t, created))
	sub := jsonString(t, created["sub"])

	status, fetched := env.doRaw(t, "GET", "/auth/api/v1/users/"+sub, nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("getUser = %d %v", status, fetched)
	}
	assertIdentityUser(t, "getUser", mustRaw(t, fetched))

	status, patched := env.doRaw(t, "PATCH", "/auth/api/v1/users/"+sub,
		map[string]any{"name": "Renamed"}, serviceHeaders())
	if status != 200 {
		t.Fatalf("patchUser = %d %v", status, patched)
	}
	assertIdentityUser(t, "patchUser", mustRaw(t, patched))

	status, list := env.doRaw(t, "GET", "/auth/api/v1/users", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("listUsers = %d %v", status, list)
	}
	assertKeys(t, "listUsers", list, "items", "total", "limit", "offset")
	assertKind(t, "listUsers.items", list["items"], "array")
	for _, key := range []string{"total", "limit", "offset"} {
		assertKind(t, "listUsers."+key, list[key], "number")
	}
	assertIdentityUserObject(t, "listUsers.items[0]",
		firstArrayObject(t, "listUsers.items", list["items"]))

	status, banned := env.doRaw(t, "POST", "/auth/api/v1/users/"+sub+"/ban",
		map[string]any{"durationSeconds": 3600}, serviceHeaders())
	if status != 200 {
		t.Fatalf("banUser = %d %v", status, banned)
	}
	assertIdentityUser(t, "banUser", mustRaw(t, banned))
	assertKind(t, "banUser.bannedUntil", banned["bannedUntil"], "number")

	status, unbanned := env.doRaw(t, "POST", "/auth/api/v1/users/"+sub+"/unban", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("unbanUser = %d %v", status, unbanned)
	}
	assertIdentityUser(t, "unbanUser", mustRaw(t, unbanned))
	assertKind(t, "unbanUser.bannedUntil", unbanned["bannedUntil"], "null")

	status, deleted := env.doRaw(t, "DELETE", "/auth/api/v1/users/"+sub, nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("deleteUser = %d %v", status, deleted)
	}
	assertSuccessResponse(t, "deleteUser", mustRaw(t, deleted))

	status, restored := env.doRaw(t, "POST", "/auth/api/v1/users/"+sub+"/restore", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("restoreUser = %d %v", status, restored)
	}
	assertIdentityUser(t, "restoreUser", mustRaw(t, restored))

	if status, _ := env.doRaw(t, "DELETE", "/auth/api/v1/users/"+sub, nil, serviceHeaders()); status != 200 {
		t.Fatalf("second delete = %d", status)
	}
	status, purged := env.doRaw(t, "DELETE", "/auth/api/v1/users/"+sub+"?purge=true", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("purgeUser = %d %v", status, purged)
	}
	assertKeys(t, "purgeUser", purged, "success", "purged")
	assertBoolean(t, "purgeUser.success", purged["success"], true)
	assertBoolean(t, "purgeUser.purged", purged["purged"], true)

	resetSub := env.createUser(t, "contract-reset", "password123")
	status, unchanged := env.doRaw(t, "POST", "/auth/api/v1/users/"+resetSub+"/password",
		map[string]any{"password": "password123"}, serviceHeaders())
	if status != 200 {
		t.Fatalf("matching password reset = %d %v", status, unchanged)
	}
	assertKeys(t, "passwordReset.matching", unchanged, "success", "changed")
	assertBoolean(t, "passwordReset.matching.success", unchanged["success"], true)
	assertBoolean(t, "passwordReset.matching.changed", unchanged["changed"], false)

	status, changed := env.doRaw(t, "POST", "/auth/api/v1/users/"+resetSub+"/password",
		map[string]any{"password": "contract-new-password"}, serviceHeaders())
	if status != 200 {
		t.Fatalf("changed password reset = %d %v", status, changed)
	}
	assertKeys(t, "passwordReset.changed", changed, "success", "changed")
	assertBoolean(t, "passwordReset.changed.changed", changed["changed"], true)

	status, revoked := env.doRaw(t, "POST", "/auth/api/v1/users/"+resetSub+"/revoke-tokens", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("revokeTokens = %d %v", status, revoked)
	}
	assertSuccessResponse(t, "revokeTokens", mustRaw(t, revoked))
}

// TestContractAuthTokenAndEventEnvelopes pins account-token issuance,
// listing, confirmation, and the audit-event list.
func TestContractAuthTokenAndEventEnvelopes(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "contract-tokens", "password123")

	status, minted := env.doRaw(t, "POST", "/auth/api/v1/users/"+sub+"/tokens",
		map[string]any{"purpose": "verify", "ttlSeconds": 600}, serviceHeaders())
	if status != 201 {
		t.Fatalf("mint = %d %v", status, minted)
	}
	assertKeys(t, "mintAccountToken", minted, "token", "expiresAt", "purpose")
	assertKind(t, "mintAccountToken.token", minted["token"], "string")
	assertKind(t, "mintAccountToken.expiresAt", minted["expiresAt"], "number")
	assertKind(t, "mintAccountToken.purpose", minted["purpose"], "string")
	rawToken := jsonString(t, minted["token"])

	status, listed := env.doRaw(t, "GET", "/auth/api/v1/users/"+sub+"/tokens", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("listAccountTokens = %d %v", status, listed)
	}
	assertKeys(t, "listAccountTokens", listed, "items", "total", "limit", "offset")
	assertKind(t, "listAccountTokens.items", listed["items"], "array")
	for _, key := range []string{"total", "limit", "offset"} {
		assertKind(t, "listAccountTokens."+key, listed[key], "number")
	}
	summary := firstArrayObject(t, "listAccountTokens.items", listed["items"])
	assertKeys(t, "listAccountTokens.items[0]", summary,
		"jti", "purpose", "expiresAt", "consumedAt", "createdAt")
	assertKind(t, "listAccountTokens.items[0].expiresAt", summary["expiresAt"], "number")

	status, confirmed := env.doRaw(t, "POST", "/auth/api/v1/tokens/confirm",
		map[string]any{"token": rawToken, "purpose": "verify"}, serviceHeaders())
	if status != 200 {
		t.Fatalf("confirmAccountToken = %d %v", status, confirmed)
	}
	assertKeys(t, "confirmAccountToken", confirmed, "sub", "username", "purpose")
	for _, key := range []string{"sub", "username", "purpose"} {
		assertKind(t, "confirmAccountToken."+key, confirmed[key], "string")
	}

	status, events := env.doRaw(t, "GET", "/auth/api/v1/events", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("listEvents = %d %v", status, events)
	}
	assertKeys(t, "listEvents", events, "items", "total", "limit", "offset")
	assertKind(t, "listEvents.items", events["items"], "array")
	for _, key := range []string{"total", "limit", "offset"} {
		assertKind(t, "listEvents."+key, events[key], "number")
	}
	event := firstArrayObject(t, "listEvents.items", events["items"])
	assertKeys(t, "listEvents.items[0]", event,
		"id", "sub", "type", "metadata", "ip", "createdAt")
	assertKind(t, "listEvents.items[0].id", event["id"], "number")
	assertKind(t, "listEvents.items[0].type", event["type"], "string")

	// Empty lists must be [] rather than null at the HTTP boundary.
	emptySub := env.createUser(t, "contract-empty-tokens", "password123")
	status, emptyTokens := env.doRaw(t, "GET", "/auth/api/v1/users/"+emptySub+"/tokens", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("empty token list = %d %v", status, emptyTokens)
	}
	assertKind(t, "emptyTokens.items", emptyTokens["items"], "array")
	status, emptyEvents := env.doRaw(t, "GET", "/auth/api/v1/events?type=never.happened", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("empty event list = %d %v", status, emptyEvents)
	}
	assertKind(t, "emptyEvents.items", emptyEvents["items"], "array")
}

// TestContractAuthSettingsStatsAndReset pins settings, stats, GC,
// introspection branches, and password-reset-request branches.
func TestContractAuthSettingsStatsAndReset(t *testing.T) {
	env := newTestEnv(t)
	env.createUser(t, "contract-settings", "password123")
	// A second user keeps the password-reset request path meaningful after the
	// first user changes its own password elsewhere.
	_, login := env.doRaw(t, "POST", "/auth/api/v1/login",
		map[string]any{"identifier": "contract-settings", "password": "password123"}, nil)
	access := jsonString(t, login["accessToken"])

	status, settingsBody := env.doRaw(t, "GET", "/auth/api/v1/settings", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("getSettings = %d %v", status, settingsBody)
	}
	assertKeys(t, "getSettings", settingsBody, "settings", "definitions")
	settingsObject := rawObject(t, "getSettings.settings", settingsBody["settings"])
	if len(settingsObject) == 0 {
		t.Fatal("getSettings.settings is empty")
	}
	assertNumberFields(t, "getSettings.settings", settingsObject)
	assertKind(t, "getSettings.definitions", settingsBody["definitions"], "array")
	definition := firstArrayObject(t, "getSettings.definitions", settingsBody["definitions"])
	assertHasKeys(t, "getSettings.definitions[0]", definition, "key", "label", "default", "min", "max")
	assertOnlyKeys(t, "getSettings.definitions[0]", definition,
		"key", "label", "default", "min", "max", "unit")
	assertKind(t, "getSettings.definitions[0].key", definition["key"], "string")
	for _, key := range []string{"default", "min", "max"} {
		assertKind(t, "getSettings.definitions[0]."+key, definition[key], "number")
	}

	status, patchedSettings := env.doRaw(t, "PATCH", "/auth/api/v1/settings",
		map[string]any{"access_ttl_seconds": 120}, serviceHeaders())
	if status != 200 {
		t.Fatalf("patchSettings = %d %v", status, patchedSettings)
	}
	assertKeys(t, "patchSettings", patchedSettings, "settings")
	assertNumberFields(t, "patchSettings.settings",
		rawObject(t, "patchSettings.settings", patchedSettings["settings"]))

	status, active := env.doRaw(t, "POST", "/auth/api/v1/introspect",
		map[string]any{"accessToken": access}, serviceHeaders())
	if status != 200 {
		t.Fatalf("introspect active = %d %v", status, active)
	}
	assertKeys(t, "introspect.active", active, "active", "sub", "username", "name", "expiresAt")
	assertBoolean(t, "introspect.active.active", active["active"], true)
	for _, key := range []string{"sub", "username", "name"} {
		assertKind(t, "introspect.active."+key, active[key], "string")
	}
	assertKind(t, "introspect.active.expiresAt", active["expiresAt"], "number")

	status, inactive := env.doRaw(t, "POST", "/auth/api/v1/introspect",
		map[string]any{"accessToken": "bogus"}, serviceHeaders())
	if status != 200 {
		t.Fatalf("introspect inactive = %d %v", status, inactive)
	}
	assertKeys(t, "introspect.inactive", inactive, "active")
	assertBoolean(t, "introspect.inactive.active", inactive["active"], false)

	status, stats := env.doRaw(t, "GET", "/auth/api/v1/stats", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("stats = %d %v", status, stats)
	}
	assertKeys(t, "stats", stats,
		"uptimeSeconds", "counters", "users", "refreshTokens", "settings")
	assertKind(t, "stats.uptimeSeconds", stats["uptimeSeconds"], "number")
	assertKeys(t, "stats.counters", rawObject(t, "stats.counters", stats["counters"]),
		"requests", "logins", "loginFailures", "refreshes", "rateLimited")
	assertNumberFields(t, "stats.counters", rawObject(t, "stats.counters", stats["counters"]))
	for _, pair := range []string{"users", "refreshTokens"} {
		object := rawObject(t, "stats."+pair, stats[pair])
		assertKeys(t, "stats."+pair, object, "total", "active")
		assertNumberFields(t, "stats."+pair, object)
	}
	assertNumberFields(t, "stats.settings", rawObject(t, "stats.settings", stats["settings"]))

	status, gc := env.doRaw(t, "POST", "/auth/api/v1/maintenance/gc", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("maintenanceGC = %d %v", status, gc)
	}
	assertKeys(t, "maintenanceGC", gc,
		"pruned", "accountTokensPruned", "eventsPruned", "revokedTokensPruned")
	assertNumberFields(t, "maintenanceGC", gc)

	status, notFound := env.doRaw(t, "POST", "/auth/api/v1/password-reset/request",
		map[string]any{"identifier": "no-such-user"}, serviceHeaders())
	if status != 200 {
		t.Fatalf("passwordResetRequest.notFound = %d %v", status, notFound)
	}
	assertKeys(t, "passwordResetRequest.notFound", notFound, "found")
	assertBoolean(t, "passwordResetRequest.notFound.found", notFound["found"], false)

	status, found := env.doRaw(t, "POST", "/auth/api/v1/password-reset/request",
		map[string]any{"identifier": "contract-settings"}, serviceHeaders())
	if status != 200 {
		t.Fatalf("passwordResetRequest.found = %d %v", status, found)
	}
	assertKeys(t, "passwordResetRequest.found", found, "found", "token", "expiresAt")
	assertBoolean(t, "passwordResetRequest.found.found", found["found"], true)
	assertKind(t, "passwordResetRequest.found.token", found["token"], "string")
	assertKind(t, "passwordResetRequest.found.expiresAt", found["expiresAt"], "number")
}
