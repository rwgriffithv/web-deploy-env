package httpapi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/access"
)

func scopeNames(n int) []string {
	scopes := make([]string, n)
	for i := range scopes {
		scopes[i] = fmt.Sprintf("scope:%d", i)
	}
	return scopes
}

func TestRequireObjectBody(t *testing.T) {
	env := newTestEnv(t)
	for _, body := range []any{nil, []string{"x"}, "text", float64(42), true} {
		status, payload := env.do(t, "POST", "/auth/api/v1/sessions", body, nil)
		if status != 400 || payload["error"] != "body_required" {
			t.Fatalf("login body %v = %d %v, want 400 body_required", body, status, payload)
		}
	}
}

func TestStrictJSONDecoding(t *testing.T) {
	env := newTestEnv(t)
	cases := []struct {
		name string
		body string
	}{
		{
			name: "unknown field",
			body: `{"identifier":"alice","password":"x","clientId":"app","extra":true}`,
		},
		{
			name: "trailing value",
			body: `{"identifier":"alice","password":"x","clientId":"app"}{}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, payload := env.doRaw(t, "POST", "/auth/api/v1/sessions",
				strings.NewReader(tc.body), "application/json")
			if status != 400 || payload["error"] != "invalid_json_body" {
				t.Fatalf("strict decode = %d %v", status, payload)
			}
		})
	}
}

func TestRequestFieldErrors(t *testing.T) {
	env := newTestEnv(t)
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	sub := env.createUser(t, "jane", "password123")
	_, session := env.login(t, "jane", "password123", "app")
	sessionToken := mustString(t, session, "sessionToken")
	adminUser := "/auth/api/v1/admin/users/" + sub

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
			name: "login identifier type", method: "POST", path: "/auth/api/v1/sessions",
			body:   map[string]any{"identifier": 1, "password": "x", "clientId": "app"},
			status: 400, code: "identifier_required",
		},
		{
			name: "login password type", method: "POST", path: "/auth/api/v1/sessions",
			body:   map[string]any{"identifier": "jane", "password": 1, "clientId": "app"},
			status: 400, code: "password_required",
		},
		{
			name: "login client missing", method: "POST", path: "/auth/api/v1/sessions",
			body:   map[string]any{"identifier": "jane", "password": "password123"},
			status: 400, code: "clientId_required",
		},
		{
			name: "create username type", method: "POST", path: "/auth/api/v1/admin/users",
			body:    map[string]any{"username": 1, "name": "Jane", "password": "password123"},
			headers: serviceHeaders(), status: 400, code: "username_required",
		},
		{
			name: "create name missing", method: "POST", path: "/auth/api/v1/admin/users",
			body:    map[string]any{"username": "kate", "password": "password123"},
			headers: serviceHeaders(), status: 400, code: "name_required",
		},
		{
			name: "create password short", method: "POST", path: "/auth/api/v1/admin/users",
			body:    map[string]any{"username": "kate", "name": "Kate", "password": "short"},
			headers: serviceHeaders(), status: 400, code: "password_too_short",
		},
		{
			name: "ban duration missing", method: "POST", path: adminUser + "/ban",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "invalid_duration",
		},
		{
			name: "ban duration fractional", method: "POST", path: adminUser + "/ban",
			body: map[string]any{"durationSeconds": 1.5}, headers: serviceHeaders(), status: 400, code: "invalid_duration",
		},
		{
			name: "ban duration quoted", method: "POST", path: adminUser + "/ban",
			body: map[string]any{"durationSeconds": "3600"}, headers: serviceHeaders(), status: 400, code: "invalid_duration",
		},
		{
			name: "ban reason empty", method: "POST", path: adminUser + "/ban",
			body: map[string]any{"durationSeconds": 3600, "reason": " "}, headers: serviceHeaders(), status: 400, code: "invalid_reason",
		},
		{
			name: "patch user isActive type", method: "PATCH", path: adminUser,
			body: map[string]any{"isActive": "yes"}, headers: serviceHeaders(), status: 400, code: "invalid_is_active",
		},
		{
			name: "patch user null username", method: "PATCH", path: adminUser,
			body: map[string]any{"username": nil}, headers: serviceHeaders(), status: 400, code: "username_required",
		},
		{
			name: "mint token purpose missing", method: "POST", path: adminUser + "/account-tokens",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "purpose_required",
		},
		{
			name: "mint token ttl fractional", method: "POST", path: adminUser + "/account-tokens",
			body: map[string]any{"purpose": "invite", "ttlSeconds": 60.5}, headers: serviceHeaders(), status: 400, code: "invalid_ttl",
		},
		{
			name: "admin reset password missing", method: "POST", path: adminUser + "/password",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "password_required",
		},
		{
			name: "confirm token missing", method: "POST", path: "/auth/api/v1/admin/account-tokens/confirm",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "token_required",
		},
		{
			name: "confirm purpose missing", method: "POST", path: "/auth/api/v1/admin/account-tokens/confirm",
			body: map[string]any{"token": "abc"}, headers: serviceHeaders(), status: 400, code: "purpose_required",
		},
		{
			name: "reset request identifier missing", method: "POST", path: "/auth/api/v1/admin/password-reset/request",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "identifier_required",
		},
		{
			name: "settings empty", method: "PATCH", path: "/auth/api/v1/admin/settings",
			body: map[string]any{}, headers: serviceHeaders(), status: 400, code: "no_settings_provided",
		},
		{
			name: "settings unknown", method: "PATCH", path: "/auth/api/v1/admin/settings",
			body: map[string]any{"nope": 1}, headers: serviceHeaders(), status: 400, code: "unknown_setting: nope",
		},
		{
			name: "settings numeric string", method: "PATCH", path: "/auth/api/v1/admin/settings",
			body: map[string]any{"password_min_length": "8"}, headers: serviceHeaders(), status: 400,
			code: "invalid_setting: password_min_length (1-128)",
		},
		{
			name: "access token audience missing", method: "POST", path: "/auth/api/v1/sessions/current/access-tokens",
			body: map[string]any{"scopes": []string{"profile:read"}}, headers: bearer(sessionToken),
			status: 400, code: "audience_required",
		},
		{
			name: "access token scopes missing", method: "POST", path: "/auth/api/v1/sessions/current/access-tokens",
			body: map[string]any{"audience": "app"}, headers: bearer(sessionToken),
			status: 400, code: "scope_required",
		},
		{
			name: "access token too many scopes", method: "POST", path: "/auth/api/v1/sessions/current/access-tokens",
			body:    map[string]any{"audience": "app", "scopes": scopeNames(access.MaxScopesPerToken + 1)},
			headers: bearer(sessionToken), status: 400, code: "too_many_scopes",
		},
		{
			name: "access token ttl fractional", method: "POST", path: "/auth/api/v1/sessions/current/access-tokens",
			body:    map[string]any{"audience": "app", "scopes": []string{"profile:read"}, "ttlSeconds": 60.5},
			headers: bearer(sessionToken), status: 400, code: "invalid_ttl",
		},
		{
			name: "client invalid kind", method: "PUT", path: "/auth/api/v1/admin/clients/thing",
			body:    map[string]any{"name": "Thing", "kind": "device", "audiences": []string{"app"}},
			headers: serviceHeaders(), status: 400, code: "invalid_kind",
		},
		{
			name: "client missing audience", method: "PUT", path: "/auth/api/v1/admin/clients/thing",
			body:    map[string]any{"name": "Thing", "kind": "service"},
			headers: serviceHeaders(), status: 400, code: "audience_required",
		},
		{
			name: "client introspection first party", method: "PUT", path: "/auth/api/v1/admin/clients/thing",
			body:    map[string]any{"name": "Thing", "kind": "first_party", "canIntrospect": true, "audiences": []string{"app"}},
			headers: serviceHeaders(), status: 400, code: "introspection_requires_service_client",
		},
		{
			name: "client enabled wrong type", method: "PUT", path: "/auth/api/v1/admin/clients/thing",
			body:    map[string]any{"name": "Thing", "kind": "first_party", "enabled": "yes", "audiences": []string{"app"}},
			headers: serviceHeaders(), status: 400, code: "invalid_enabled",
		},
		{
			name: "client too many scopes", method: "PUT", path: "/auth/api/v1/admin/clients/thing",
			body: map[string]any{"name": "Thing", "kind": "service", "audiences": []string{"app"},
				"scopes": map[string][]string{"app": scopeNames(access.MaxScopesPerToken + 1)}},
			headers: serviceHeaders(), status: 400, code: "too_many_scopes",
		},
		{
			name: "client introspection wrong type", method: "PUT", path: "/auth/api/v1/admin/clients/thing",
			body:    map[string]any{"name": "Thing", "kind": "service", "canIntrospect": "yes", "audiences": []string{"app"}},
			headers: serviceHeaders(), status: 400, code: "invalid_can_introspect",
		},
		{
			name: "purpose enabled wrong type", method: "PUT", path: "/auth/api/v1/admin/capability-purposes/raw_asset_fetch",
			body: map[string]any{"audience": "storage-proxy", "enabled": "yes",
				"claimSchema": map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"}}}},
			headers: serviceHeaders(), status: 400, code: "invalid_enabled",
		},
		{
			name: "purpose revocable wrong type", method: "PUT", path: "/auth/api/v1/admin/capability-purposes/raw_asset_fetch",
			body: map[string]any{"audience": "storage-proxy", "revocable": "yes",
				"claimSchema": map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"}}}},
			headers: serviceHeaders(), status: 400, code: "invalid_revocable",
		},
		{
			name: "purpose introspection wrong type", method: "PUT", path: "/auth/api/v1/admin/capability-purposes/raw_asset_fetch",
			body: map[string]any{"audience": "storage-proxy", "requireIntrospection": "yes",
				"claimSchema": map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"}}}},
			headers: serviceHeaders(), status: 400, code: "invalid_require_introspection",
		},
		{
			name: "purpose missing audience", method: "PUT", path: "/auth/api/v1/admin/capability-purposes/raw_asset_fetch",
			body:    map[string]any{"claimSchema": map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"}}}},
			headers: serviceHeaders(), status: 400, code: "audience_required",
		},
		{
			name: "purpose description wrong type", method: "PUT", path: "/auth/api/v1/admin/capability-purposes/raw_asset_fetch",
			body: map[string]any{"audience": "storage-proxy", "description": 123,
				"claimSchema": map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"}}}},
			headers: serviceHeaders(), status: 400, code: "invalid_description",
		},
		{
			name: "purpose missing claim schema", method: "PUT", path: "/auth/api/v1/admin/capability-purposes/raw_asset_fetch",
			body: map[string]any{"audience": "storage-proxy"}, headers: serviceHeaders(),
			status: 400, code: "claimSchema_required",
		},
		{
			name: "invalid purpose path", method: "PUT", path: "/auth/api/v1/admin/capability-purposes/Invalid",
			body: map[string]any{"audience": "storage-proxy"}, headers: serviceHeaders(),
			status: 400, code: "invalid_purpose",
		},
		{
			name: "mint capability purpose missing", method: "POST", path: "/auth/api/v1/capabilities",
			body: map[string]any{}, headers: bearer(sessionToken), status: 400, code: "purpose_required",
		},
		{
			name: "revoke capability token missing", method: "POST", path: "/auth/api/v1/admin/capabilities/revoke",
			body: map[string]any{"reason": "test"}, headers: serviceHeaders(), status: 400, code: "token_required",
		},
		{
			name: "patch me null name", method: "PATCH", path: "/auth/api/v1/me",
			body: map[string]any{"name": nil}, headers: bearer(sessionToken), status: 400, code: "no_fields_provided",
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
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	sub := env.createUser(t, "olive", "password123")
	_, _ = env.login(t, "olive", "password123", "app")
	adminUser := "/auth/api/v1/admin/users/" + sub

	// A null reason means "no reason", not invalid_reason.
	if status, payload := env.do(t, "POST", adminUser+"/ban",
		map[string]any{"durationSeconds": 3600, "reason": nil}, serviceHeaders()); status != 200 {
		t.Fatalf("ban with null reason = %d %v", status, payload)
	}
	if status, _ := env.do(t, "POST", adminUser+"/unban", nil, serviceHeaders()); status != 200 {
		t.Fatalf("unban = %d", status)
	}
	// Banning revoked the previous session; log in again for the self-service calls.
	_, session := env.login(t, "olive", "password123", "app")
	sessionToken := mustString(t, session, "sessionToken")

	// Null ttlSeconds selects the default TTL rather than invalid_ttl.
	if status, payload := env.do(t, "POST", adminUser+"/account-tokens",
		map[string]any{"purpose": "invite", "ttlSeconds": nil}, serviceHeaders()); status != 201 {
		t.Fatalf("mint token with null ttl = %d %v", status, payload)
	}
	if status, payload := env.do(t, "POST", "/auth/api/v1/sessions/current/access-tokens",
		map[string]any{"audience": "app", "scopes": []string{"profile:read"}, "ttlSeconds": nil},
		bearer(sessionToken)); status != 201 {
		t.Fatalf("mint access token with null ttl = %d %v", status, payload)
	}

	// logout without a bearer still succeeds and keeps the session alive.
	if status, payload := env.do(t, "DELETE", "/auth/api/v1/sessions/current", nil, nil); status != 200 {
		t.Fatalf("logout without token = %d %v", status, payload)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(sessionToken)); status != 200 {
		t.Fatalf("session after anonymous logout = %d", status)
	}
	if status, _ := env.do(t, "DELETE", "/auth/api/v1/sessions/current", nil, bearer(sessionToken)); status != 200 {
		t.Fatalf("authenticated logout = %d", status)
	}
	if status, _ := env.do(t, "GET", "/auth/api/v1/sessions/current", nil, bearer(sessionToken)); status != 401 {
		t.Fatalf("session after logout = %d", status)
	}
}

func TestInvalidJSONAndContentType(t *testing.T) {
	env := newTestEnv(t)
	status, payload := env.doRaw(t, "POST", "/auth/api/v1/sessions", strings.NewReader(`{"identifier":`), "application/json")
	if status != 400 || payload["error"] != "invalid_json_body" {
		t.Fatalf("invalid JSON = %d %v", status, payload)
	}
	status, payload = env.doRaw(t, "POST", "/auth/api/v1/sessions", strings.NewReader(`not json`), "text/plain")
	if status != 400 || payload["error"] != "body_required" {
		t.Fatalf("non-JSON content type = %d %v", status, payload)
	}
}
