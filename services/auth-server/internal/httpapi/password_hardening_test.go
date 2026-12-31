package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/password"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
)

type httpResult struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func (e *testEnv) request(t testing.TB, method, path string, body any, headers map[string]string) httpResult {
	t.Helper()
	var reader io.Reader
	if body != nil {
		switch value := body.(type) {
		case string:
			reader = strings.NewReader(value)
		default:
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(encoded)
		}
	}
	req, err := http.NewRequest(method, e.http.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	rawBytes, _ := io.ReadAll(resp.Body)
	raw := string(rawBytes)
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal([]byte(raw), &parsed)
	}
	return httpResult{status: resp.StatusCode, header: resp.Header, body: parsed, raw: raw}
}

func (e *testEnv) setSettings(t testing.TB, values map[string]int) {
	t.Helper()
	patch := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		patch[key] = encoded
	}
	if _, err := e.server.settings.Update(context.Background(), patch); err != nil {
		t.Fatalf("update settings %v: %v", values, err)
	}
}

func (e *testEnv) saturatePasswordGate(t testing.TB) func() {
	t.Helper()
	e.setSettings(t, map[string]int{"password_concurrency": 1, "password_queue": 0})
	release, err := e.server.passwordGate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return release
}

func (e *testEnv) eventCount(t testing.TB) int {
	t.Helper()
	total, err := e.server.db.CountEvents(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	return total
}

func assertNoLegacyRateLimitHeaders(t testing.TB, header http.Header) {
	t.Helper()
	for name := range header {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "ratelimit") || strings.Contains(lower, "rate-limit") {
			t.Fatalf("unexpected legacy rate-limit header %q", name)
		}
	}
}

func assertPasswordBusy(t testing.TB, result httpResult) {
	t.Helper()
	if result.status != 503 || result.body["error"] != "password_busy" {
		t.Fatalf("busy response = %d %q, want 503 password_busy", result.status, result.raw)
	}
	if got := result.header.Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	if got := result.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	assertNoLegacyRateLimitHeaders(t, result.header)
}

func oldParamPasswordHash(t testing.TB, value string) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	key := argon2.IDKey([]byte(value), salt, 2, 8192, 1, 32)
	return fmt.Sprintf("$argon2id$v=19$m=8192,t=2,p=1$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key))
}

func TestAdminSettingsExposePasswordWorkDefinitions(t *testing.T) {
	env := newTestEnv(t)
	result := env.request(t, "GET", "/auth/api/v1/admin/settings", nil, serviceHeaders())
	if result.status != 200 {
		t.Fatalf("get settings = %d %s", result.status, result.raw)
	}
	settings, _ := result.body["settings"].(map[string]any)
	if settings["password_concurrency"] != float64(2) || settings["password_queue"] != float64(8) {
		t.Fatalf("password work defaults in settings = %v", settings)
	}
	definitions, _ := result.body["definitions"].([]any)
	found := map[string]map[string]any{}
	for _, raw := range definitions {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		key, _ := item["key"].(string)
		if key == "password_concurrency" || key == "password_queue" {
			found[key] = item
		}
	}
	if found["password_concurrency"]["unit"] != "slots" || found["password_queue"]["unit"] != "waiters" {
		t.Fatalf("password work definitions = %v", found)
	}
	updated := env.request(t, "PATCH", "/auth/api/v1/admin/settings",
		map[string]any{"password_concurrency": 4, "password_queue": 0}, serviceHeaders())
	if updated.status != 200 {
		t.Fatalf("patch settings = %d %s", updated.status, updated.raw)
	}
	rejected := env.request(t, "PATCH", "/auth/api/v1/admin/settings",
		map[string]any{"password_concurrency": 17}, serviceHeaders())
	if rejected.status != 400 || rejected.body["error"] != "invalid_setting: password_concurrency (1-16)" {
		t.Fatalf("out-of-range patch = %d %s", rejected.status, rejected.raw)
	}
	after := env.server.settings.All()
	if after["password_concurrency"] != 4 || after["password_queue"] != 0 {
		t.Fatalf("settings after update = %v", after)
	}
}

func TestPasswordValidationBoundsOnRoutes(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})

	legacyHash, err := password.Hash("tiny")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := env.server.db.InsertUser(context.Background(), store.NewUser{
		Sub: "legacy-sub", Username: "legacy", Name: "Legacy", PasswordHash: legacyHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	longPassword := strings.Repeat("a", 1024)
	env.createUser(t, "longuser", longPassword)

	t.Run("login presence max and legacy minimum", func(t *testing.T) {
		cases := []struct {
			name string
			body map[string]any
			code string
		}{
			{"missing", map[string]any{"identifier": "legacy", "clientId": "app"}, "password_required"},
			{"null", map[string]any{"identifier": "legacy", "password": nil, "clientId": "app"}, "password_required"},
			{"wrong type", map[string]any{"identifier": "legacy", "password": 42, "clientId": "app"}, "password_required"},
			{"empty", map[string]any{"identifier": "legacy", "password": "", "clientId": "app"}, "password_required"},
			{"too long", map[string]any{"identifier": "legacy", "password": strings.Repeat("a", 1025), "clientId": "app"}, "password_too_long"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				result := env.request(t, "POST", "/auth/api/v1/sessions", tc.body, nil)
				if result.status != 400 || result.body["error"] != tc.code {
					t.Fatalf("login %s = %d %s, want 400 %s", tc.name, result.status, result.raw, tc.code)
				}
			})
		}
		status, body := env.login(t, "legacy", "tiny", "app")
		if status != 200 {
			t.Fatalf("legacy short login = %d %v", status, body)
		}
		status, body = env.login(t, "legacy", "        ", "app")
		if status != 401 || body["error"] != "invalid_credentials" {
			t.Fatalf("spaces-only login = %d %v", status, body)
		}
		status, body = env.login(t, "longuser", longPassword, "app")
		if status != 200 {
			t.Fatalf("1024-byte login = %d %v", status, body)
		}
	})

	_, legacySession := env.login(t, "legacy", "tiny", "app")
	legacyToken := mustString(t, legacySession, "sessionToken")

	t.Run("change-password current and new bounds", func(t *testing.T) {
		cases := []struct {
			name string
			body map[string]any
			code string
		}{
			{"current missing", map[string]any{"newPassword": "password456"}, "currentPassword_required"},
			{"current null", map[string]any{"currentPassword": nil, "newPassword": "password456"}, "currentPassword_required"},
			{"current wrong type", map[string]any{"currentPassword": 1, "newPassword": "password456"}, "currentPassword_required"},
			{"current empty", map[string]any{"currentPassword": "", "newPassword": "password456"}, "currentPassword_required"},
			{"current too long", map[string]any{"currentPassword": strings.Repeat("a", 1025), "newPassword": "password456"}, "currentPassword_too_long"},
			{"new too short", map[string]any{"currentPassword": "tiny", "newPassword": "short"}, "password_too_short"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				result := env.request(t, "POST", "/auth/api/v1/change-password", tc.body, bearer(legacyToken))
				if result.status != 400 || result.body["error"] != tc.code {
					t.Fatalf("change-password %s = %d %s, want 400 %s", tc.name, result.status, result.raw, tc.code)
				}
			})
		}
	})

	t.Run("password-reset-confirm new-password bounds", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body map[string]any
			code string
		}{
			{"missing", map[string]any{"token": "x"}, "newPassword_required"},
			{"too short", map[string]any{"token": "x", "newPassword": "short"}, "password_too_short"},
			{"too long", map[string]any{"token": "x", "newPassword": strings.Repeat("a", 1025)}, "newPassword_too_long"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				result := env.request(t, "POST", "/auth/api/v1/password-reset/confirm", tc.body, nil)
				if result.status != 400 || result.body["error"] != tc.code {
					t.Fatalf("reset confirm %s = %d %s, want 400 %s", tc.name, result.status, result.raw, tc.code)
				}
			})
		}
	})

	t.Run("admin reset equality and minimum recovery", func(t *testing.T) {
		path := "/auth/api/v1/admin/users/" + legacy.Sub + "/password"
		overlong := env.request(t, "POST", path, map[string]any{"password": strings.Repeat("a", 1025)}, serviceHeaders())
		if overlong.status != 400 || overlong.body["error"] != "password_too_long" {
			t.Fatalf("admin reset overlong = %d %s", overlong.status, overlong.raw)
		}
		same := env.request(t, "POST", path, map[string]any{"password": "tiny"}, serviceHeaders())
		if same.status != 200 || same.body["changed"] != false {
			t.Fatalf("admin reset unchanged legacy short = %d %s", same.status, same.raw)
		}
		if current := env.request(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(legacyToken)); current.status != 200 {
			t.Fatalf("unchanged admin reset revoked session: %d %s", current.status, current.raw)
		}
		shortNew := env.request(t, "POST", path, map[string]any{"password": "abcd"}, serviceHeaders())
		if shortNew.status != 400 || shortNew.body["error"] != "password_too_short" {
			t.Fatalf("admin reset different short = %d %s", shortNew.status, shortNew.raw)
		}
		changed := env.request(t, "POST", path, map[string]any{"password": "newpassword123"}, serviceHeaders())
		if changed.status != 200 || changed.body["changed"] != true {
			t.Fatalf("admin reset changed = %d %s", changed.status, changed.raw)
		}
		if current := env.request(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(legacyToken)); current.status != 401 {
			t.Fatalf("changed admin reset session = %d %s", current.status, current.raw)
		}
		status, body := env.login(t, "legacy", "newpassword123", "app")
		if status != 200 {
			t.Fatalf("login after admin reset = %d %v", status, body)
		}
	})
}

func TestPasswordBusyContractForAllPasswordRoutes(t *testing.T) {
	t.Run("login", func(t *testing.T) {
		env := newTestEnv(t)
		env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
		sub := env.createUser(t, "alice", "password123")
		env.setSettings(t, map[string]int{"login_rate_limit_per_ip": 1})
		events := env.eventCount(t)
		release := env.saturatePasswordGate(t)
		defer release()

		// The gate precedes the client lookup, so even an unknown client is refused as busy.
		busyUnknown := env.request(t, "POST", "/auth/api/v1/sessions",
			map[string]any{"identifier": "alice", "password": "password123", "clientId": "unknown"}, nil)
		assertPasswordBusy(t, busyUnknown)
		busy := env.request(t, "POST", "/auth/api/v1/sessions",
			map[string]any{"identifier": "alice", "password": "password123", "clientId": "app"}, nil)
		assertPasswordBusy(t, busy)
		if got := env.eventCount(t); got != events {
			t.Fatalf("busy login audited events: %d -> %d", events, got)
		}
		sessions, err := env.server.db.CountSessionsForUser(context.Background(), sub, true)
		if err != nil {
			t.Fatal(err)
		}
		if sessions != 0 {
			t.Fatalf("busy login created %d sessions", sessions)
		}
		release()
		after := env.request(t, "POST", "/auth/api/v1/sessions",
			map[string]any{"identifier": "alice", "password": "password123", "clientId": "app"}, nil)
		if after.status != 200 {
			t.Fatalf("login after busy was charged the IP bucket: %d %s", after.status, after.raw)
		}
	})

	t.Run("change-password", func(t *testing.T) {
		env := newTestEnv(t)
		env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
		sub := env.createUser(t, "alice", "password123")
		_, session := env.login(t, "alice", "password123", "app")
		token := mustString(t, session, "sessionToken")
		before, err := env.server.db.GetUserBySub(context.Background(), sub)
		if err != nil {
			t.Fatal(err)
		}
		env.setSettings(t, map[string]int{"change_password_rate_limit_per_ip": 1})
		events := env.eventCount(t)
		release := env.saturatePasswordGate(t)
		defer release()

		busy := env.request(t, "POST", "/auth/api/v1/change-password",
			map[string]any{"currentPassword": "password123", "newPassword": "password456"}, bearer(token))
		assertPasswordBusy(t, busy)
		if got := env.eventCount(t); got != events {
			t.Fatalf("busy change-password audited events: %d -> %d", events, got)
		}
		afterBusy, err := env.server.db.GetUserBySub(context.Background(), sub)
		if err != nil {
			t.Fatal(err)
		}
		if afterBusy.PasswordHash != before.PasswordHash {
			t.Fatal("busy change-password changed the password hash")
		}
		release()
		result := env.request(t, "POST", "/auth/api/v1/change-password",
			map[string]any{"currentPassword": "password123", "newPassword": "password456"}, bearer(token))
		if result.status != 200 {
			t.Fatalf("change-password after busy was charged the IP bucket: %d %s", result.status, result.raw)
		}
	})

	t.Run("password-reset-confirm", func(t *testing.T) {
		env := newTestEnv(t)
		sub := env.createUser(t, "alice", "password123")
		requested := env.request(t, "POST", "/auth/api/v1/admin/password-reset/request",
			map[string]any{"identifier": "alice"}, serviceHeaders())
		if requested.status != 200 || requested.body["found"] != true {
			t.Fatalf("password reset request = %d %s", requested.status, requested.raw)
		}
		token := mustString(t, requested.body, "token")
		env.setSettings(t, map[string]int{"token_confirm_rate_limit_per_ip": 1})
		events := env.eventCount(t)
		release := env.saturatePasswordGate(t)
		defer release()

		// The gate precedes token resolution, so a malformed token is refused as busy.
		busyBadToken := env.request(t, "POST", "/auth/api/v1/password-reset/confirm",
			map[string]any{"token": "not-a-real-token", "newPassword": "newpassword123"}, nil)
		assertPasswordBusy(t, busyBadToken)
		busy := env.request(t, "POST", "/auth/api/v1/password-reset/confirm",
			map[string]any{"token": token, "newPassword": "newpassword123"}, nil)
		assertPasswordBusy(t, busy)
		if got := env.eventCount(t); got != events {
			t.Fatalf("busy reset-confirm audited events: %d -> %d", events, got)
		}
		before, err := env.server.db.GetUserBySub(context.Background(), sub)
		if err != nil {
			t.Fatal(err)
		}
		release()
		result := env.request(t, "POST", "/auth/api/v1/password-reset/confirm",
			map[string]any{"token": token, "newPassword": "newpassword123"}, nil)
		if result.status != 200 {
			t.Fatalf("reset-confirm after busy was charged or consumed: %d %s", result.status, result.raw)
		}
		after, err := env.server.db.GetUserBySub(context.Background(), sub)
		if err != nil {
			t.Fatal(err)
		}
		if after.PasswordHash == before.PasswordHash {
			t.Fatal("reset-confirm did not update the password after release")
		}
	})

	t.Run("create-user", func(t *testing.T) {
		env := newTestEnv(t)
		events := env.eventCount(t)
		release := env.saturatePasswordGate(t)
		defer release()
		body := map[string]any{"username": "newuser", "name": "New User", "password": "password123"}
		busy := env.request(t, "POST", "/auth/api/v1/admin/users", body, serviceHeaders())
		assertPasswordBusy(t, busy)
		if got := env.eventCount(t); got != events {
			t.Fatalf("busy create-user audited events: %d -> %d", events, got)
		}
		existing, err := env.server.db.GetUserByUsername(context.Background(), "newuser")
		if err != nil {
			t.Fatal(err)
		}
		if existing != nil {
			t.Fatal("busy create-user inserted a user")
		}
		release()
		created := env.request(t, "POST", "/auth/api/v1/admin/users", body, serviceHeaders())
		if created.status != 201 {
			t.Fatalf("create-user after busy = %d %s", created.status, created.raw)
		}
	})

	t.Run("admin-reset", func(t *testing.T) {
		env := newTestEnv(t)
		env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
		sub := env.createUser(t, "alice", "password123")
		_, session := env.login(t, "alice", "password123", "app")
		token := mustString(t, session, "sessionToken")
		before, err := env.server.db.GetUserBySub(context.Background(), sub)
		if err != nil {
			t.Fatal(err)
		}
		events := env.eventCount(t)
		release := env.saturatePasswordGate(t)
		defer release()
		path := "/auth/api/v1/admin/users/" + sub + "/password"

		// Equality verification is gated: busy must not fall through to Changed:false.
		busy := env.request(t, "POST", path, map[string]any{"password": "password123"}, serviceHeaders())
		assertPasswordBusy(t, busy)
		if got := env.eventCount(t); got != events {
			t.Fatalf("busy admin-reset audited events: %d -> %d", events, got)
		}
		afterBusy, err := env.server.db.GetUserBySub(context.Background(), sub)
		if err != nil {
			t.Fatal(err)
		}
		if afterBusy.PasswordHash != before.PasswordHash {
			t.Fatal("busy admin-reset changed the password hash")
		}
		if current := env.request(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(token)); current.status != 200 {
			t.Fatalf("busy admin-reset revoked the session: %d %s", current.status, current.raw)
		}
		release()
		unchanged := env.request(t, "POST", path, map[string]any{"password": "password123"}, serviceHeaders())
		if unchanged.status != 200 || unchanged.body["changed"] != false {
			t.Fatalf("admin-reset equality after release = %d %s", unchanged.status, unchanged.raw)
		}
		changed := env.request(t, "POST", path, map[string]any{"password": "newpassword123"}, serviceHeaders())
		if changed.status != 200 || changed.body["changed"] != true {
			t.Fatalf("admin-reset change after release = %d %s", changed.status, changed.raw)
		}
	})
}

func TestPasswordAdmissionOrderAndCancellation(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	sub := env.createUser(t, "alice", "password123")
	_, session := env.login(t, "alice", "password123", "app")
	token := mustString(t, session, "sessionToken")
	release := env.saturatePasswordGate(t)
	defer release()

	// Decoding, authentication, and field bounds run before the gate.
	preGate := []struct {
		name    string
		method  string
		path    string
		body    any
		headers map[string]string
		status  int
		code    string
	}{
		{"login missing password", "POST", "/auth/api/v1/sessions",
			map[string]any{"identifier": "alice", "clientId": "app"}, nil, 400, "password_required"},
		{"login overlong password", "POST", "/auth/api/v1/sessions",
			map[string]any{"identifier": "alice", "password": strings.Repeat("a", 1025), "clientId": "app"}, nil, 400, "password_too_long"},
		{"change-password no session", "POST", "/auth/api/v1/change-password",
			map[string]any{"currentPassword": "password123", "newPassword": "password456"}, nil, 401, "invalid_session"},
		{"change-password missing current", "POST", "/auth/api/v1/change-password",
			map[string]any{"newPassword": "password456"}, bearer(token), 400, "currentPassword_required"},
		{"reset-confirm short new", "POST", "/auth/api/v1/password-reset/confirm",
			map[string]any{"token": "x", "newPassword": "short"}, nil, 400, "password_too_short"},
		{"create-user missing auth", "POST", "/auth/api/v1/admin/users",
			map[string]any{"username": "newuser", "name": "New", "password": "password123"}, nil, 401, "unauthorized"},
		{"create-user short password", "POST", "/auth/api/v1/admin/users",
			map[string]any{"username": "newuser", "name": "New", "password": "short"}, serviceHeaders(), 400, "password_too_short"},
		{"admin-reset missing auth", "POST", "/auth/api/v1/admin/users/" + sub + "/password",
			map[string]any{"password": "password456"}, nil, 401, "unauthorized"},
		{"admin-reset overlong password", "POST", "/auth/api/v1/admin/users/" + sub + "/password",
			map[string]any{"password": strings.Repeat("a", 1025)}, serviceHeaders(), 400, "password_too_long"},
	}
	for _, tc := range preGate {
		t.Run(tc.name, func(t *testing.T) {
			result := env.request(t, tc.method, tc.path, tc.body, tc.headers)
			if result.status != tc.status || result.body["error"] != tc.code {
				t.Fatalf("%s = %d %s, want %d %s", tc.name, result.status, result.raw, tc.status, tc.code)
			}
		})
	}

	// With valid inputs, gate refusal wins before password-related lookups.
	for _, tc := range []struct {
		name    string
		path    string
		body    map[string]any
		headers map[string]string
	}{
		{"login", "/auth/api/v1/sessions", map[string]any{"identifier": "alice", "password": "password123", "clientId": "unknown"}, nil},
		{"reset-confirm", "/auth/api/v1/password-reset/confirm", map[string]any{"token": "not-a-real-token", "newPassword": "newpassword123"}, nil},
		{"create-user existing username", "/auth/api/v1/admin/users", map[string]any{"username": "alice", "name": "Alice", "password": "password123"}, serviceHeaders()},
	} {
		t.Run("gate before lookup "+tc.name, func(t *testing.T) {
			result := env.request(t, "POST", tc.path, tc.body, tc.headers)
			assertPasswordBusy(t, result)
		})
	}

	t.Run("context cancellation is not password_busy", func(t *testing.T) {
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		releaseSlot, err := env.server.acquirePasswordSlot(canceled)
		if releaseSlot != nil {
			t.Fatal("canceled acquire returned a release function")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("acquirePasswordSlot(canceled) error = %v, want context.Canceled", err)
		}
		var apiErr *apierr.Error
		if errors.As(err, &apiErr) {
			t.Fatalf("canceled acquire mapped to API error %+v", apiErr)
		}

		req := httptest.NewRequest("POST", "/auth/api/v1/sessions",
			strings.NewReader(`{"identifier":"alice","password":"password123","clientId":"app"}`))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(canceled)
		recorder := httptest.NewRecorder()
		env.server.Handler().ServeHTTP(recorder, req)
		if recorder.Code == 503 || strings.Contains(recorder.Body.String(), "password_busy") {
			t.Fatalf("canceled HTTP request mapped to busy: %d %s", recorder.Code, recorder.Body.String())
		}
	})
}

func TestLoginRehashNonblockingSkipAndLog(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	sub := env.createUser(t, "alice", "password123")
	oldHash := oldParamPasswordHash(t, "password123")
	if !password.Verify("password123", oldHash) || !password.NeedsRehash(oldHash) {
		t.Fatal("old-parameter test hash must verify and need rehash")
	}
	if err := env.server.db.UpdatePasswordHash(context.Background(), sub, oldHash); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	env.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))

	release := env.saturatePasswordGate(t)
	defer release()
	user, err := env.server.db.GetUserBySub(context.Background(), sub)
	if err != nil || user == nil {
		t.Fatalf("load user: %v", err)
	}
	env.server.rehashPassword(context.Background(), user, "password123", time.Now())
	if !strings.Contains(logs.String(), "password rehash skipped") || !strings.Contains(logs.String(), "password_busy") {
		t.Fatalf("rehash skip log = %q", logs.String())
	}
	unchanged, err := env.server.db.GetUserBySub(context.Background(), sub)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.PasswordHash != oldHash {
		t.Fatal("rehash changed the hash while the gate was full")
	}
	release()

	status, body := env.login(t, "alice", "password123", "app")
	if status != 200 {
		t.Fatalf("login with rehash = %d %v", status, body)
	}
	rehashed, err := env.server.db.GetUserBySub(context.Background(), sub)
	if err != nil {
		t.Fatal(err)
	}
	if rehashed.PasswordHash == oldHash || password.NeedsRehash(rehashed.PasswordHash) {
		t.Fatalf("login did not rehash the old-parameter hash: %q", rehashed.PasswordHash)
	}
	if !password.Verify("password123", rehashed.PasswordHash) {
		t.Fatal("rehashed password did not verify")
	}
}

func TestChangePasswordBucketResetOnlyAfterCommit(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	sub := env.createUser(t, "alice", "password123")
	_, session := env.login(t, "alice", "password123", "app")
	token := mustString(t, session, "sessionToken")
	env.setSettings(t, map[string]int{"change_password_rate_limit_per_identifier": 1})

	wrongCurrent := map[string]any{"currentPassword": "wrong-password", "newPassword": "password456"}
	first := env.request(t, "POST", "/auth/api/v1/change-password", wrongCurrent, bearer(token))
	if first.status != 401 || first.body["error"] != "invalid_credentials" {
		t.Fatalf("first wrong current = %d %s", first.status, first.raw)
	}
	limited := env.request(t, "POST", "/auth/api/v1/change-password", wrongCurrent, bearer(token))
	if limited.status != 429 || limited.body["error"] != "rate_limited" {
		t.Fatalf("second wrong current = %d %s, want 429 rate_limited", limited.status, limited.raw)
	}
	if retryAfter := limited.header.Get("Retry-After"); retryAfter == "" {
		t.Fatal("429 response missing Retry-After")
	} else if value, err := strconv.Atoi(retryAfter); err != nil || value < 1 {
		t.Fatalf("429 Retry-After = %q, want integer >= 1", retryAfter)
	}
	if got := limited.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("429 Cache-Control = %q", got)
	}
	assertNoLegacyRateLimitHeaders(t, limited.header)
	if env.server.metrics.rateLimited.Load() == 0 {
		t.Fatal("429 did not increment the rate-limited counter")
	}

	db, err := sql.Open("pgx", env.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(fmt.Sprintf(
		`CREATE OR REPLACE FUNCTION block_password_update() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN IF OLD.sub = '%s' THEN RAISE EXCEPTION 'password update blocked'; END IF; RETURN NEW; END $$;`, sub)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`CREATE TRIGGER fail_password_update BEFORE UPDATE OF password_hash ON users
		 FOR EACH ROW EXECUTE FUNCTION block_password_update();`); err != nil {
		t.Fatal(err)
	}
	valid := map[string]any{"currentPassword": "password123", "newPassword": "password456"}
	failed := env.request(t, "POST", "/auth/api/v1/change-password", valid, bearer(token))
	if failed.status != 500 || failed.body["error"] != "internal_error" {
		t.Fatalf("failed password update = %d %s, want 500 internal_error", failed.status, failed.raw)
	}
	if _, err := db.Exec("DROP TRIGGER fail_password_update ON users"); err != nil {
		t.Fatal(err)
	}
	// The failed database update must not have cleared the charged account bucket.
	stillLimited := env.request(t, "POST", "/auth/api/v1/change-password", wrongCurrent, bearer(token))
	if stillLimited.status != 429 || stillLimited.body["error"] != "rate_limited" {
		t.Fatalf("bucket after failed commit = %d %s, want 429 rate_limited", stillLimited.status, stillLimited.raw)
	}

	changed := env.request(t, "POST", "/auth/api/v1/change-password", valid, bearer(token))
	if changed.status != 200 {
		t.Fatalf("successful password change = %d %s", changed.status, changed.raw)
	}
	freshToken := mustString(t, changed.body, "sessionToken")
	afterReset := env.request(t, "POST", "/auth/api/v1/change-password", wrongCurrent, bearer(freshToken))
	if afterReset.status != 401 || afterReset.body["error"] != "invalid_credentials" {
		t.Fatalf("bucket after successful commit = %d %s, want 401 invalid_credentials", afterReset.status, afterReset.raw)
	}
}

func TestRateLimitResponseContract(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")
	env.setSettings(t, map[string]int{"login_rate_limit_per_ip": 1})
	status, body := env.login(t, "alice", "password123", "app")
	if status != 200 {
		t.Fatalf("first login = %d %v", status, body)
	}
	limited := env.request(t, "POST", "/auth/api/v1/sessions",
		map[string]any{"identifier": "alice", "password": "password123", "clientId": "app"}, nil)
	if limited.status != 429 || limited.body["error"] != "rate_limited" {
		t.Fatalf("second login = %d %s, want 429 rate_limited", limited.status, limited.raw)
	}
	if value, err := strconv.Atoi(limited.header.Get("Retry-After")); err != nil || value < 1 {
		t.Fatalf("429 Retry-After = %q, want integer >= 1", limited.header.Get("Retry-After"))
	}
	if got := limited.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("429 Cache-Control = %q", got)
	}
	assertNoLegacyRateLimitHeaders(t, limited.header)

	other := newTestEnv(t)
	other.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	other.createUser(t, "alice", "password123")
	unauthorized := other.request(t, "POST", "/auth/api/v1/sessions",
		map[string]any{"identifier": "alice", "password": "wrong-password", "clientId": "app"}, nil)
	if unauthorized.status != 401 || unauthorized.body["error"] != "invalid_credentials" {
		t.Fatalf("wrong password = %d %s", unauthorized.status, unauthorized.raw)
	}
	if got := unauthorized.header.Get("Retry-After"); got != "" {
		t.Fatalf("non-capacity 401 Retry-After = %q, want empty", got)
	}
	assertNoLegacyRateLimitHeaders(t, unauthorized.header)
}
