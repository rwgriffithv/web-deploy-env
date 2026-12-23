package httpapi

import (
	"strings"
	"testing"
)

// The auth service stores capability definitions generically; the message
// service and deployment seed own the schema. This test simulates the
// coordinated destructive auth reset + seed path for the renamed message
// contract: fresh auth data, registration of message_box,
// message_notifications, message_send, and owned-only message_group_manage,
// and rejection of old purpose names/claims at mint time.
func TestMessagePurposeContractRegistrationAfterReset(t *testing.T) {
	env := newTestEnv(t)
	secret := env.createServiceClient(t, "message-app", false, "message")

	purposes := map[string]map[string]any{
		"message_box": {
			"audience":          "message",
			"description":       "List, read, update, and soft-delete the subject's own inbox/outbox and read durable groups and threads within the granted scope.",
			"defaultTtlSeconds": 600, "maxTtlSeconds": 3600,
			"claimSchema": map[string]any{
				"required": []string{"box"},
				"properties": map[string]any{
					"box":         map[string]any{"type": "string", "enum": []string{"inbox", "outbox", "both", "none"}},
					"group_scope": map[string]any{"type": "string", "enum": []string{"member", "all"}},
				},
			},
			"revocable": false, "requireIntrospection": false, "maxMintsPerMinute": 6000,
			"serviceMinters": []string{"message-app"},
		},
		"message_send": {
			"audience":          "message",
			"description":       "Prepare and send one logical message within max_recipients.",
			"defaultTtlSeconds": 900, "maxTtlSeconds": 3600,
			"claimSchema": map[string]any{
				"required": []string{"max_recipients"},
				"properties": map[string]any{
					"max_recipients": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000},
				},
			},
			"revocable": false, "requireIntrospection": false, "maxMintsPerMinute": 600,
			"serviceMinters": []string{"message-app"},
		},
		"message_notifications": {
			"audience":          "message",
			"description":       "Manage the subject's notification address, verification, and recipient preferences.",
			"defaultTtlSeconds": 600, "maxTtlSeconds": 3600,
			"claimSchema": map[string]any{
				"required": []string{"action"},
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": []string{"manage"}},
				},
			},
			"revocable": false, "requireIntrospection": false, "maxMintsPerMinute": 600,
			"serviceMinters": []string{"message-app"},
		},
		"message_group_manage": {
			"audience":          "message",
			"description":       "Create, update, delete, and manage members of owned durable groups.",
			"defaultTtlSeconds": 900, "maxTtlSeconds": 3600,
			"claimSchema": map[string]any{
				"required": []string{"scope", "max_members"},
				"properties": map[string]any{
					"scope":       map[string]any{"type": "string", "enum": []string{"owned"}},
					"max_members": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000000},
				},
			},
			"revocable": false, "requireIntrospection": false, "maxMintsPerMinute": 600,
			"serviceMinters": []string{"message-app"},
		},
	}
	for name, body := range purposes {
		status, payload := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/"+name, body, serviceHeaders())
		if status != 200 {
			t.Fatalf("register %s = %d %v", name, status, payload)
		}
	}

	status, listed := env.do(t, "GET", "/auth/api/v1/admin/capability-purposes", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("list purposes = %d %v", status, listed)
	}
	registered := map[string]bool{}
	for _, raw := range listed["items"].([]any) {
		item := raw.(map[string]any)
		registered[item["name"].(string)] = true
	}
	for name := range purposes {
		if !registered[name] {
			t.Fatalf("registered purposes %v missing %s", registered, name)
		}
	}
	for _, oldName := range []string{"message_read", "message_address"} {
		if registered[oldName] {
			t.Fatalf("old purpose %s must not be registered after reset", oldName)
		}
		status, payload := env.do(t, "GET", "/auth/api/v1/admin/capability-purposes/"+oldName, nil, serviceHeaders())
		if status != 404 || payload["error"] != "not_found" {
			t.Fatalf("old purpose %s read = %d %v, want 404", oldName, status, payload)
		}
	}
	status, groupManage := env.do(t, "GET", "/auth/api/v1/admin/capability-purposes/message_group_manage", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("read group manage purpose = %d %v", status, groupManage)
	}
	if schema, _ := groupManage["claimSchema"].(string); strings.Contains(schema, `"all"`) ||
		!strings.Contains(schema, `"owned"`) {
		t.Fatalf("message_group_manage schema must be owned-only, got %s", schema)
	}
	status, boxPurpose := env.do(t, "GET", "/auth/api/v1/admin/capability-purposes/message_box", nil, serviceHeaders())
	if status != 200 {
		t.Fatalf("read message_box purpose = %d %v", status, boxPurpose)
	}
	if schema, _ := boxPurpose["claimSchema"].(string); !strings.Contains(schema, `"all"`) {
		t.Fatalf("message_box group_scope all must remain valid, got %s", schema)
	}

	mint := func(purpose string, claims map[string]any) (int, map[string]any) {
		t.Helper()
		return env.do(t, "POST", "/auth/api/v1/capabilities",
			map[string]any{"purpose": purpose, "claims": claims}, bearer(secret))
	}
	for _, claims := range []map[string]any{
		{"box": "none", "group_scope": "all"},
		{"box": "none", "group_scope": "member"},
		{"box": "inbox"},
	} {
		status, body := mint("message_box", claims)
		if status != 201 || body["purpose"] != "message_box" {
			t.Fatalf("mint message_box %v = %d %v", claims, status, body)
		}
	}
	if status, body := mint("message_box", map[string]any{"box": "none", "group_scope": "global"}); status != 400 ||
		!strings.HasPrefix(body["error"].(string), "invalid_claims") {
		t.Fatalf("invalid message_box claims = %d %v", status, body)
	}
	if status, body := mint("message_notifications", map[string]any{"action": "manage"}); status != 201 {
		t.Fatalf("mint message_notifications = %d %v", status, body)
	}
	if status, body := mint("message_send", map[string]any{"max_recipients": 10}); status != 201 {
		t.Fatalf("mint message_send = %d %v", status, body)
	}
	if status, body := mint("message_group_manage", map[string]any{"scope": "owned", "max_members": 10}); status != 201 {
		t.Fatalf("mint owned message_group_manage = %d %v", status, body)
	}
	if status, body := mint("message_group_manage", map[string]any{"scope": "all", "max_members": 10}); status != 400 ||
		!strings.HasPrefix(body["error"].(string), "invalid_claims") {
		t.Fatalf("message_group_manage all = %d %v, want invalid_claims", status, body)
	}
	for _, old := range []struct {
		purpose string
		claims  map[string]any
	}{
		{"message_read", map[string]any{"box": "inbox"}},
		{"message_address", map[string]any{"action": "manage"}},
	} {
		if status, body := mint(old.purpose, old.claims); status != 400 || body["error"] != "unknown_purpose" {
			t.Fatalf("old purpose %s mint = %d %v, want unknown_purpose", old.purpose, status, body)
		}
	}
}
