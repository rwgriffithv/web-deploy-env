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

func TestScalarResponseStructs(t *testing.T) {
	fixture := store.IdentityUser{
		Sub: "sub", Username: "user", Name: "Name", IsActive: true,
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	cases := []struct {
		name    string
		payload any
		keys    []string
	}{
		{"errorResponse", errorResponse{Error: "internal_error"}, []string{"error"}},
		{"healthResponse", healthResponse{Status: "ok"}, []string{"status"}},
		{"successResponse", successResponse{Success: true}, []string{"success"}},
		{"successChangedResponse", successChangedResponse{Success: true, Changed: false}, []string{"success", "changed"}},
		{"deleteUserResponse", deleteUserResponse{Success: true, Purged: true}, []string{"success", "purged"}},
		{"bannedLoginResponse", bannedLoginResponse{Error: "account_banned", BannedUntil: func() *int64 { v := int64(42); return &v }()}, []string{"error", "bannedUntil"}},
		{"issuedAccountTokenResponse", issuedAccountTokenResponse{Token: "t", ExpiresAt: 1, Purpose: "verify"}, []string{"token", "expiresAt", "purpose"}},
		{"confirmedAccountTokenResponse", confirmedAccountTokenResponse{Sub: "s", Username: "u", Purpose: "verify"}, []string{"sub", "username", "purpose"}},
		{"meResponse", meResponse{User: fixture, ExpiresAt: 1}, []string{"user", "expiresAt"}},
		{"authConfigResponse", authConfigResponse{PasswordMinLength: 8, AccessTTLSeconds: 1, RefreshTTLSeconds: 2, TokenTTLSeconds: 3}, []string{"passwordMinLength", "accessTtlSeconds", "refreshTtlSeconds", "tokenTtlSeconds"}},
		{"countPair", countPair{Total: 1, Active: 1}, []string{"total", "active"}},
		{"authCounterSnapshot", authCounterSnapshot{Requests: 1, Logins: 2, LoginFailures: 3, Refreshes: 4, RateLimited: 5}, []string{"requests", "logins", "loginFailures", "refreshes", "rateLimited"}},
		{"authMaintenanceGCResponse", authMaintenanceGCResponse{Pruned: 1, AccountTokensPruned: 2, EventsPruned: 3, RevokedTokensPruned: 4}, []string{"pruned", "accountTokensPruned", "eventsPruned", "revokedTokensPruned"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			object := marshalToObject(t, tc.payload)
			assertKeys(t, tc.name, object, tc.keys...)
		})
	}

	t.Run("bannedLoginResponse null branch", func(t *testing.T) {
		object := marshalToObject(t, bannedLoginResponse{Error: "account_banned"})
		assertKind(t, "bannedUntil", object["bannedUntil"], "null")
	})
	t.Run("meResponse user keys", func(t *testing.T) {
		object := marshalToObject(t, meResponse{User: fixture, ExpiresAt: 1})
		assertIdentityUserObject(t, "user", rawObject(t, "user", object["user"]))
		assertKind(t, "expiresAt", object["expiresAt"], "number")
	})
	t.Run("counts are numbers, not strings", func(t *testing.T) {
		object := marshalToObject(t, authConfigResponse{PasswordMinLength: 8})
		assertNumberFields(t, "config", object)
	})
}

func TestListResponseStructs(t *testing.T) {
	identity := store.IdentityUser{Sub: "sub", Username: "user", Name: "Name", IsActive: true}
	session := store.SessionSummary{FamilyID: "f", Jti: "j", CreatedAt: "c", ExpiresAt: 1, TokenVersion: 1}
	tokenSummary := store.AccountTokenSummary{Jti: "j", Purpose: "verify", ExpiresAt: 1, CreatedAt: "c"}
	event := store.AuditEvent{ID: 1, Type: "user.created", CreatedAt: "c"}

	t.Run("identityListResponse", func(t *testing.T) {
		object := marshalToObject(t, identityListResponse{Items: []store.IdentityUser{identity}, Total: 1, Limit: 50, Offset: 0})
		assertKeys(t, "identityListResponse", object, "items", "total", "limit", "offset")
		assertIdentityUserObject(t, "items[0]", firstArrayObject(t, "items", object["items"]))
	})
	t.Run("sessionListResponse", func(t *testing.T) {
		object := marshalToObject(t, sessionListResponse{Items: []store.SessionSummary{session}})
		assertKeys(t, "sessionListResponse", object, "items")
		assertKeys(t, "items[0]", firstArrayObject(t, "items", object["items"]),
			"familyId", "jti", "createdAt", "expiresAt", "tokenVersion")
	})
	t.Run("accountTokenListResponse", func(t *testing.T) {
		object := marshalToObject(t, accountTokenListResponse{Items: []store.AccountTokenSummary{tokenSummary}, Total: 1, Limit: 50})
		assertKeys(t, "accountTokenListResponse", object, "items", "total", "limit", "offset")
		assertKeys(t, "items[0]", firstArrayObject(t, "items", object["items"]),
			"jti", "purpose", "expiresAt", "consumedAt", "createdAt")
	})
	t.Run("auditEventListResponse", func(t *testing.T) {
		object := marshalToObject(t, auditEventListResponse{Items: []store.AuditEvent{event}, Total: 1, Limit: 50})
		assertKeys(t, "auditEventListResponse", object, "items", "total", "limit", "offset")
		assertKeys(t, "items[0]", firstArrayObject(t, "items", object["items"]),
			"id", "sub", "type", "metadata", "ip", "createdAt")
	})

	// Handlers pass the store's initialized empty slices, so empty lists stay
	// JSON arrays. The HTTP contract tests also prove this against the store.
	for name, payload := range map[string]any{
		"identityListResponse":     identityListResponse{Items: []store.IdentityUser{}},
		"sessionListResponse":      sessionListResponse{Items: []store.SessionSummary{}},
		"accountTokenListResponse": accountTokenListResponse{Items: []store.AccountTokenSummary{}},
		"auditEventListResponse":   auditEventListResponse{Items: []store.AuditEvent{}},
	} {
		t.Run(name+" empty items", func(t *testing.T) {
			object := marshalToObject(t, payload)
			assertKind(t, "items", object["items"], "array")
		})
	}
}

func TestOptionalResponseBranches(t *testing.T) {
	t.Run("passwordResetRequestResponse not found", func(t *testing.T) {
		object := marshalToObject(t, passwordResetRequestResponse{Found: false})
		assertKeys(t, "notFound", object, "found")
		assertBoolean(t, "found", object["found"], false)
	})
	t.Run("passwordResetRequestResponse found", func(t *testing.T) {
		token := "raw"
		expiresAt := int64(123)
		object := marshalToObject(t, passwordResetRequestResponse{
			Found: true, Token: &token, ExpiresAt: &expiresAt,
		})
		assertKeys(t, "found", object, "found", "token", "expiresAt")
		assertKind(t, "token", object["token"], "string")
		assertKind(t, "expiresAt", object["expiresAt"], "number")
	})
	t.Run("passwordResetRequestResponse empty token is still emitted", func(t *testing.T) {
		empty := ""
		zero := int64(0)
		object := marshalToObject(t, passwordResetRequestResponse{
			Found: true, Token: &empty, ExpiresAt: &zero,
		})
		assertKeys(t, "found", object, "found", "token", "expiresAt")
		if got := jsonString(t, object["token"]); got != "" {
			t.Fatalf("token = %q, want empty string", got)
		}
	})
	t.Run("introspectResponse inactive", func(t *testing.T) {
		object := marshalToObject(t, introspectResponse{Active: false})
		assertKeys(t, "inactive", object, "active")
		assertBoolean(t, "active", object["active"], false)
	})
	t.Run("introspectResponse active with empty name", func(t *testing.T) {
		sub, username, name := "s", "u", ""
		expiresAt := int64(1)
		object := marshalToObject(t, introspectResponse{
			Active: true, Sub: &sub, Username: &username, Name: &name, ExpiresAt: &expiresAt,
		})
		assertKeys(t, "active", object, "active", "sub", "username", "name", "expiresAt")
		if got := jsonString(t, object["name"]); got != "" {
			t.Fatalf("name = %q, want empty string emitted", got)
		}
	})
}

func TestSettingsAndStatsResponseStructs(t *testing.T) {
	plain := settings.Definition{Key: "password_min_length", Label: "Minimum", Default: 8, Min: 1, Max: 128}
	withUnit := settings.Definition{Key: "access_ttl_seconds", Label: "Access", Default: 1, Min: 1, Max: 2, Unit: "seconds"}

	t.Run("authSettingsResponse definitions omit empty unit", func(t *testing.T) {
		object := marshalToObject(t, authSettingsResponse{
			Settings: map[string]int{"password_min_length": 8}, Definitions: []settings.Definition{plain, withUnit},
		})
		assertKeys(t, "authSettingsResponse", object, "settings", "definitions")
		var definitions []json.RawMessage
		if err := json.Unmarshal(object["definitions"], &definitions); err != nil {
			t.Fatal(err)
		}
		assertKeys(t, "definitions[0]", rawObject(t, "definitions[0]", definitions[0]),
			"key", "label", "default", "min", "max")
		assertKeys(t, "definitions[1]", rawObject(t, "definitions[1]", definitions[1]),
			"key", "label", "default", "min", "max", "unit")
	})
	t.Run("settingsUpdateResponse", func(t *testing.T) {
		object := marshalToObject(t, settingsUpdateResponse{Settings: map[string]int{"a": 1}})
		assertKeys(t, "settingsUpdateResponse", object, "settings")
	})
	t.Run("authStatsResponse", func(t *testing.T) {
		object := marshalToObject(t, authStatsResponse{
			UptimeSeconds: 1,
			Counters:      authCounterSnapshot{Requests: 1},
			Users:         countPair{Total: 1, Active: 1},
			RefreshTokens: countPair{Total: 2, Active: 2},
			Settings:      map[string]int{"a": 1},
		})
		assertKeys(t, "authStatsResponse", object,
			"uptimeSeconds", "counters", "users", "refreshTokens", "settings")
		assertKeys(t, "counters", rawObject(t, "counters", object["counters"]),
			"requests", "logins", "loginFailures", "refreshes", "rateLimited")
		assertKeys(t, "users", rawObject(t, "users", object["users"]), "total", "active")
		assertKind(t, "uptimeSeconds", object["uptimeSeconds"], "number")
	})
}

func TestWriteJSONEncodesBeforeWritingStatus(t *testing.T) {
	var logs strings.Builder
	server := &Server{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	t.Run("marshal failure becomes a 500 error body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, 200, map[string]any{"bad": make(chan int)})
		if recorder.Code != 500 {
			t.Fatalf("status = %d, want 500", recorder.Code)
		}
		if body := recorder.Body.String(); body != `{"error":"internal_error"}` {
			t.Fatalf("body = %q", body)
		}
		if !strings.Contains(logs.String(), "encode response failed") {
			t.Fatalf("marshal failure was not logged: %q", logs.String())
		}
	})

	t.Run("successful payload keeps the requested status", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, 201, successResponse{Success: true})
		if recorder.Code != 201 {
			t.Fatalf("status = %d, want 201", recorder.Code)
		}
		if body := recorder.Body.String(); body != `{"success":true}` {
			t.Fatalf("body = %q", body)
		}
	})

	t.Run("nil payload writes the status with no body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, 204, nil)
		if recorder.Code != 204 {
			t.Fatalf("status = %d, want 204", recorder.Code)
		}
		if recorder.Body.Len() != 0 {
			t.Fatalf("body = %q, want empty", recorder.Body.String())
		}
	})
}

// TestWriteJSONRejectsMapLiterals is the mechanical guard against regressing to
// map literals: a handler must pass a named response type, not a map literal.
// Indirect maps (assigned to a local first) are covered by the contract tests
// and review; see docs/api-response-contracts.md.
func TestWriteJSONRejectsMapLiterals(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") ||
			strings.HasSuffix(name, "_test.go") {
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

// mapWriteJSONCalls returns the positions of writeJSON and s.writeJSON calls
// whose payload is a map composite literal. Both the free-function and method
// forms are matched so the guard survives transport refactors.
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
