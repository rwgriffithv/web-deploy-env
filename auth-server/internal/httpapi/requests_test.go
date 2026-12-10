package httpapi

import (
	"testing"
)

func TestRequireObjectBody(t *testing.T) {
	env := newTestEnv(t)
	for _, body := range []any{nil, []string{"x"}, "text", float64(42), true} {
		status, payload := env.do(t, "POST", "/auth/api/v1/login", body, nil)
		if status != 400 || payload["error"] != "body_required" {
			t.Fatalf("login body %v = %d %v, want 400 body_required", body, status, payload)
		}
	}
}

func TestRequestFieldErrors(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "jane", "password123")
	_, session := env.login(t, "jane", "password123")
	access, _ := session["accessToken"].(string)
	if access == "" {
		t.Fatalf("login returned no access token: %v", session)
	}
	ban := "/auth/api/v1/users/" + sub + "/ban"

	cases := []struct {
		name    string
		method  string
		path    string
		body    any
		headers map[string]string
		status  int
		code    string
	}{
		{
			name: "login identifier type", method: "POST", path: "/auth/api/v1/login",
			body: map[string]any{"identifier": 1, "password": "x"}, status: 400, code: "identifier_required",
		},
		{
			name: "login password type", method: "POST", path: "/auth/api/v1/login",
			body: map[string]any{"identifier": "jane", "password": 1}, status: 400, code: "password_required",
		},
		{
			name: "refresh missing", method: "POST", path: "/auth/api/v1/refresh",
			body: map[string]any{}, status: 400, code: "refreshToken_required",
		},
		{
			name: "create username type", method: "POST", path: "/auth/api/v1/users",
			body:    map[string]any{"username": 1, "name": "Jane", "password": "password123"},
			headers: serviceHeaders(), status: 400, code: "username_required",
		},
		{
			name: "create name missing", method: "POST", path: "/auth/api/v1/users",
			body:    map[string]any{"username": "kate", "password": "password123"},
			headers: serviceHeaders(), status: 400, code: "name_required",
		},
		{
			name: "create password short", method: "POST", path: "/auth/api/v1/users",
			body:    map[string]any{"username": "kate", "name": "Kate", "password": "short"},
			headers: serviceHeaders(), status: 400, code: "password_too_short",
		},
		{
			name: "ban duration missing", method: "POST", path: ban,
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "invalid_duration",
		},
		{
			name: "ban duration fractional", method: "POST", path: ban,
			body: map[string]any{"durationSeconds": 1.5}, headers: serviceHeaders(), status: 400, code: "invalid_duration",
		},
		{
			name: "ban duration quoted", method: "POST", path: ban,
			body: map[string]any{"durationSeconds": "3600"}, headers: serviceHeaders(), status: 400, code: "invalid_duration",
		},
		{
			name: "ban reason empty", method: "POST", path: ban,
			body: map[string]any{"durationSeconds": 3600, "reason": " "}, headers: serviceHeaders(), status: 400, code: "invalid_reason",
		},
		{
			name: "patch user isActive type", method: "PATCH", path: "/auth/api/v1/users/" + sub,
			body: map[string]any{"isActive": "yes"}, headers: serviceHeaders(), status: 400, code: "invalid_is_active",
		},
		{
			name: "patch user null username", method: "PATCH", path: "/auth/api/v1/users/" + sub,
			body: map[string]any{"username": nil}, headers: serviceHeaders(), status: 400, code: "username_required",
		},
		{
			name: "mint ttl fractional", method: "POST", path: "/auth/api/v1/users/" + sub + "/tokens",
			body: map[string]any{"purpose": "invite", "ttlSeconds": 60.5}, headers: serviceHeaders(), status: 400, code: "invalid_ttl",
		},
		{
			name: "revoke token expiresAt string", method: "POST", path: "/auth/api/v1/users/" + sub + "/revoke-token",
			body: map[string]any{"jti": "abc", "expiresAt": "9999999999"}, headers: serviceHeaders(), status: 400, code: "invalid_expires_at",
		},
		{
			name: "admin reset password missing", method: "POST", path: "/auth/api/v1/users/" + sub + "/password",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "password_required",
		},
		{
			name: "confirm purpose missing", method: "POST", path: "/auth/api/v1/tokens/confirm",
			body: map[string]any{"token": "abc"}, headers: serviceHeaders(), status: 400, code: "purpose_required",
		},
		{
			name: "reset request identifier missing", method: "POST", path: "/auth/api/v1/password-reset/request",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "identifier_required",
		},
		{
			name: "settings empty", method: "PATCH", path: "/auth/api/v1/settings",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "no_settings_provided",
		},
		{
			name: "settings unknown", method: "PATCH", path: "/auth/api/v1/settings",
			body: map[string]any{"nope": 1}, headers: serviceHeaders(), status: 400, code: "unknown_setting: nope",
		},
		{
			name: "settings numeric string", method: "PATCH", path: "/auth/api/v1/settings",
			body: map[string]any{"password_min_length": "8"}, headers: serviceHeaders(), status: 400,
			code: "invalid_setting: password_min_length (1-128)",
		},
		{
			name: "patch me null name", method: "PATCH", path: "/auth/api/v1/me",
			body: map[string]any{"name": nil}, headers: bearer(access), status: 400, code: "no_fields_provided",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, payload := env.do(t, tc.method, tc.path, tc.body, tc.headers)
			if status != tc.status || payload["error"] != tc.code {
				t.Fatalf("%s = %d %v, want %d %s", tc.name, status, payload, tc.status, tc.code)
			}
		})
	}
}

func TestNullableRequestFields(t *testing.T) {
	env := newTestEnv(t)
	sub := env.createUser(t, "olive", "password123")
	_, session := env.login(t, "olive", "password123")
	access, _ := session["accessToken"].(string)

	// A null reason means "no reason", not invalid_reason.
	if status, payload := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/ban",
		map[string]any{"durationSeconds": 3600, "reason": nil}, serviceHeaders()); status != 200 {
		t.Fatalf("ban with null reason = %d %v", status, payload)
	}
	if status, _ := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/unban", nil, serviceHeaders()); status != 200 {
		t.Fatalf("unban = %d", status)
	}

	// Null ttlSeconds selects the default TTL rather than invalid_ttl.
	if status, payload := env.do(t, "POST", "/auth/api/v1/users/"+sub+"/tokens",
		map[string]any{"purpose": "invite", "ttlSeconds": nil}, serviceHeaders()); status != 201 {
		t.Fatalf("mint token with null ttl = %d %v", status, payload)
	}

	// logout accepts a null refresh token as absent.
	if status, payload := env.do(t, "POST", "/auth/api/v1/logout",
		map[string]any{"refreshToken": nil}, nil); status != 200 {
		t.Fatalf("logout with null token = %d %v", status, payload)
	}

	// revoke ignores a non-string refresh token instead of failing the request.
	if status, payload := env.do(t, "POST", "/auth/api/v1/revoke",
		map[string]any{"refreshToken": 1}, bearer(access)); status != 200 {
		t.Fatalf("revoke with numeric token = %d %v", status, payload)
	}

	// introspect treats any non-object body as an empty request.
	status, payload := env.do(t, "POST", "/auth/api/v1/introspect", []int{1}, serviceHeaders())
	if status != 200 || payload["active"] != false {
		t.Fatalf("introspect with array body = %d %v", status, payload)
	}
}
