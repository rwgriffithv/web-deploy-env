package httpapi

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/store"
)

func marshalToObject(t testing.TB, payload any) map[string]json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %T: %v", payload, err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		t.Fatalf("unmarshal %T: %v", payload, err)
	}
	return object
}

func assertKeys(t testing.TB, label string, object map[string]json.RawMessage, keys ...string) {
	t.Helper()
	if len(object) != len(keys) {
		t.Fatalf("%s keys = %v, want %v", label, keysOf(object), keys)
	}
	for _, key := range keys {
		if _, ok := object[key]; !ok {
			t.Fatalf("%s missing key %q in %v", label, key, keysOf(object))
		}
	}
}

func keysOf(object map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	return keys
}

func rawObject(t testing.TB, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("%s is not an object: %v", label, err)
	}
	return object
}

func firstArrayObject(t testing.TB, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		t.Fatalf("%s is not a non-empty array: %v", label, err)
	}
	return rawObject(t, label+"[0]", items[0])
}

func assertKind(t testing.TB, label string, raw json.RawMessage, kind string) {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	switch kind {
	case "number":
		if _, ok := value.(float64); !ok {
			t.Fatalf("%s = %T, want number", label, value)
		}
	case "string":
		if _, ok := value.(string); !ok {
			t.Fatalf("%s = %T, want string", label, value)
		}
	case "array":
		if _, ok := value.([]any); !ok {
			t.Fatalf("%s = %T, want array", label, value)
		}
	case "null":
		if value != nil {
			t.Fatalf("%s = %v, want null", label, value)
		}
	default:
		t.Fatalf("unknown kind %q", kind)
	}
}

func TestScalarResponseStructs(t *testing.T) {
	identity := store.IdentityUser{
		Sub: "sub", Username: "user", Name: "Name", IsActive: true,
		CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:00.000Z",
	}
	session := store.SessionSummary{
		ID: "sid", CreatedAt: "c", LastSeenAt: "l", IdleExpiresAt: 1,
		AbsoluteExpiresAt: 2, ClientID: "app", Current: true,
	}
	cases := []struct {
		name    string
		payload any
		keys    []string
	}{
		{"errorResponse", errorResponse{Error: "internal_error"}, []string{"error"}},
		{"healthResponse", healthResponse{Status: "ok"}, []string{"status"}},
		{"successResponse", successResponse{Success: true}, []string{"success"}},
		{"deleteUserResponse", deleteUserResponse{Success: true, Purged: true}, []string{"success", "purged"}},
		{"issuedAccountTokenResponse", issuedAccountTokenResponse{Token: "t", ExpiresAt: 1, Purpose: "verify"}, []string{"token", "expiresAt", "purpose"}},
		{"confirmedAccountTokenResponse", confirmedAccountTokenResponse{Sub: "s", Username: "u", Purpose: "verify"}, []string{"sub", "username", "purpose"}},
		{"meResponse", meResponse{User: identity, ExpiresAt: 1}, []string{"user", "expiresAt"}},
		{"loginResponse", loginResponse{SessionToken: "t", Session: sessionResponse{ID: "sid"}, User: identity}, []string{"sessionToken", "session", "user"}},
		{"accessTokenResponse", accessTokenResponse{Token: "t", ExpiresAt: 1, Audience: "app", Scopes: []string{"x"}, SessionID: "sid"}, []string{"token", "expiresAt", "audience", "scopes", "sessionId"}},
		{"capabilityResponse", capabilityResponse{Token: "t", JTI: "j", ExpiresAt: 1, Purpose: "p", Audience: "a", Sub: "s"}, []string{"token", "jti", "expiresAt", "purpose", "audience", "sub"}},
		{"authConfigResponse", authConfigResponse{PasswordMinLength: 8, SessionIdleTTLSeconds: 1, SessionAbsoluteTTLSeconds: 2, AccessTTLSeconds: 3, TokenTTLSeconds: 4, Issuer: "i", JWKSURL: "u"}, []string{"passwordMinLength", "sessionIdleTtlSeconds", "sessionAbsoluteTtlSeconds", "accessTtlSeconds", "tokenTtlSeconds", "issuer", "jwksUrl"}},
		{"authCounterSnapshot", authCounterSnapshot{Requests: 1, Logins: 2, LoginFailures: 3, SessionLookups: 4, AccessTokens: 5, Capabilities: 6, RateLimited: 7}, []string{"requests", "logins", "loginFailures", "sessionLookups", "accessTokens", "capabilities", "rateLimited"}},
		{"authMaintenanceGCResponse", authMaintenanceGCResponse{SessionsPruned: 1, AccountTokensPruned: 2, EventsPruned: 3, RevokedCapabilitiesPruned: 4, KeysPruned: 5}, []string{"sessionsPruned", "accountTokensPruned", "eventsPruned", "revokedCapabilitiesPruned", "keysPruned"}},
		{"sessionListResponse", sessionListResponse{Items: []store.SessionSummary{session}}, []string{"items"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertKeys(t, tc.name, marshalToObject(t, tc.payload), tc.keys...)
		})
	}
	t.Run("session keys", func(t *testing.T) {
		object := marshalToObject(t, session)
		assertKeys(t, "session", object, "id", "createdAt", "lastSeenAt", "idleExpiresAt",
			"absoluteExpiresAt", "revokedAt", "revokeReason", "clientId", "userAgent", "clientIp", "current")
	})
	t.Run("optional branches", func(t *testing.T) {
		assertKeys(t, "password reset not found", marshalToObject(t, passwordResetRequestResponse{Found: false}), "found")
		assertKeys(t, "access introspect inactive", marshalToObject(t, accessIntrospectResponse{Active: false}), "active")
		assertKeys(t, "capability introspect inactive", marshalToObject(t, capabilityIntrospectResponse{Active: false}), "active")
	})
	t.Run("settings definitions", func(t *testing.T) {
		object := marshalToObject(t, authSettingsResponse{
			Settings: map[string]int{"password_min_length": 8},
			Definitions: []settings.Definition{{
				Key: "password_min_length", Label: "Minimum", Default: 8, Min: 1, Max: 128,
			}},
		})
		assertKeys(t, "settings", object, "settings", "definitions")
		assertKeys(t, "definition", firstArrayObject(t, "definitions", object["definitions"]),
			"key", "label", "default", "min", "max")
	})
}

func TestWriteJSONEncodesBeforeWritingStatus(t *testing.T) {
	var logs strings.Builder
	server := &Server{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	recorder := httptest.NewRecorder()
	server.writeJSON(recorder, 200, map[string]any{"bad": make(chan int)})
	if recorder.Code != 500 || recorder.Body.String() != `{"error":"internal_error"}` {
		t.Fatalf("marshal failure = %d %q", recorder.Code, recorder.Body.String())
	}
	recorder = httptest.NewRecorder()
	server.writeJSON(recorder, 201, successResponse{Success: true})
	if recorder.Code != 201 || recorder.Body.String() != `{"success":true}` {
		t.Fatalf("success = %d %q", recorder.Code, recorder.Body.String())
	}
	recorder = httptest.NewRecorder()
	server.writeJSON(recorder, 204, nil)
	if recorder.Code != 204 || recorder.Body.Len() != 0 {
		t.Fatalf("nil payload = %d %q", recorder.Code, recorder.Body.String())
	}
}

func TestWriteJSONRejectsMapLiterals(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, pos := range mapWriteJSONCalls(file) {
			t.Errorf("%s: writeJSON payload is a map literal; use a named response struct",
				fset.Position(pos))
		}
	}
}

func mapWriteJSONCalls(file *ast.File) []token.Pos {
	var found []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 3 {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			if fn.Name != "writeJSON" {
				return true
			}
		case *ast.SelectorExpr:
			if fn.Sel.Name != "writeJSON" {
				return true
			}
		default:
			return true
		}
		lit, ok := call.Args[2].(*ast.CompositeLit)
		if !ok {
			return true
		}
		if _, isMap := lit.Type.(*ast.MapType); isMap {
			found = append(found, call.Pos())
		}
		return true
	})
	return found
}

func TestMapWriteJSONScanner(t *testing.T) {
	const src = `package p
func f() {
	s.writeJSON(w, 200, map[string]any{"ok": true})
	writeJSON(w, 201, successResponse{Success: true})
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(mapWriteJSONCalls(file)); got != 1 {
		t.Fatalf("map literal findings = %d, want 1", got)
	}
}
