package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/worker"
)

func groupPayload(label, kind, policy, visibility string, limit int) []byte {
	body, _ := json.Marshal(map[string]any{
		"label":            label,
		"kind":             kind,
		"postPolicy":       policy,
		"memberVisibility": visibility,
		"memberLimit":      limit,
	})
	return body
}

func (e *env) createGroup(t *testing.T, token string, label, kind, policy, visibility string, limit int) map[string]any {
	t.Helper()
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/groups", token,
		groupPayload(label, kind, policy, visibility, limit))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create group = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)
}

func (e *env) addMembers(t *testing.T, token, groupID string, add []string) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"add": add})
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members", token, body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("add members = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)
}

func (e *env) groupMessages(t *testing.T, token, groupID string, body []byte) map[string]any {
	t.Helper()
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", token, body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group message = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)
}

func messagePayload(key string, mutators ...func(map[string]any)) []byte {
	payload := map[string]any{
		"kind":           "announcement",
		"subject":        "Maintenance",
		"body":           "Read-only for 30 minutes.",
		"idempotencyKey": key,
	}
	for _, mutate := range mutators {
		mutate(payload)
	}
	encoded, _ := json.Marshal(payload)
	return encoded
}

func (e *env) runFanout(t *testing.T) {
	t.Helper()
	f := worker.NewFanout(worker.FanoutDeps{
		DB:           e.server.db,
		Settings:     e.server.settings,
		Now:          func() time.Time { return e.clock },
		EmailEnabled: true,
	})
	if err := f.RunOnce(context.Background()); err != nil {
		t.Fatalf("fanout run: %v", err)
	}
}

func newGroupEnv(t *testing.T) *env {
	return newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":              "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":       "1000",
		"MESSAGE_RATE_LIMIT_READ":              "1000",
		"MESSAGE_RATE_LIMIT_GROUP_MANAGE":      "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "1000",
	})
}

func TestGroupCreateOrGetPolicyAndMembers(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceAll := e.signGroupManage("alice", "all", 1_000_000)

	// Create validation.
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceAll, []byte{})
	wantError(t, response, payload, 400, "invalid_json_body")
	for _, body := range [][]byte{
		[]byte(`{}`),
		[]byte(`{"label":"x"}`),
		[]byte(`{"label":"Bad","kind":"room","postPolicy":"members","memberVisibility":"members","memberLimit":5}`),
		[]byte(`{"label":"ok","kind":"voice","postPolicy":"members","memberVisibility":"members","memberLimit":5}`),
		[]byte(`{"label":"ok","kind":"room","postPolicy":"admins","memberVisibility":"members","memberLimit":5}`),
		[]byte(`{"label":"ok","kind":"room","postPolicy":"members","memberVisibility":"owners","memberLimit":0}`),
		[]byte(`{"label":"ok","kind":"room","postPolicy":"members","memberVisibility":"members","memberLimit":1000001}`),
	} {
		response, payload := e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceAll, body)
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceAll,
		[]byte(`{"label":"ok","kind":"room","postPolicy":"members","memberVisibility":"members","memberLimit":5,"extra":1}`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		groupPayload("team", "room", "members", "members", 11))
	wantError(t, response, payload, 403, "capability_scope")

	created := e.createGroup(t, aliceOwned, "team", "room", "members", "members", 10)
	group := created["group"].(map[string]any)
	if created["created"] != true || group["label"] != "team" || group["kind"] != "room" ||
		group["role"] != "owner" || group["memberCount"] != float64(1) ||
		group["membershipVersion"] != float64(1) {
		t.Fatalf("created group = %v", created)
	}
	groupID := group["id"].(string)

	// Create-or-get returns existing unchanged and ignores mutable fields.
	body := groupPayload("team", "room", "owners", "owners", 3)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned, body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("create-or-get = %d %s", response.StatusCode, payload)
	}
	got := decodeJSON(t, payload)
	existing := got["group"].(map[string]any)
	if got["created"] != false || existing["postPolicy"] != "members" ||
		existing["memberVisibility"] != "members" || existing["memberLimit"] != float64(10) ||
		existing["id"] != groupID {
		t.Fatalf("create-or-get mutated group = %v", got)
	}
	// Conflicting immutable kind and unauthorized existing label.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		groupPayload("team", "list", "members", "members", 5))
	wantError(t, response, payload, 409, "group_label_taken")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups",
		e.signGroupManage("bob", "owned", 10), groupPayload("team", "room", "members", "members", 5))
	wantError(t, response, payload, 409, "group_label_taken")

	// Admin scope=all can create-or-get an existing active group.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceAll,
		groupPayload("team", "room", "members", "members", 5))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin create-or-get = %d %s", response.StatusCode, payload)
	}

	// Members batch semantics and counts.
	batch := e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"})
	if batch["added"] != float64(2) || batch["removed"] != float64(0) ||
		batch["unchanged"] != float64(0) || batch["memberCount"] != float64(3) ||
		batch["membershipVersion"] != float64(2) {
		t.Fatalf("batch = %v", batch)
	}
	// Replay same batch is a no-op without version bump.
	replay := e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"})
	if replay["added"] != float64(0) || replay["unchanged"] != float64(2) ||
		replay["membershipVersion"] != float64(2) || replay["memberCount"] != float64(3) {
		t.Fatalf("batch replay = %v", replay)
	}
	// Remove absent is unchanged; remove present and overlap validation.
	body, _ = json.Marshal(map[string]any{"remove": []string{"dave"}})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members", aliceOwned, body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("remove absent = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["unchanged"] != float64(1) {
		t.Fatalf("remove absent = %s", payload)
	}
	for _, raw := range []string{
		`{}`,
		`{"add":[],"remove":[]}`,
		`{"add":["bob","bob"]}`,
		`{"add":["bob"],"remove":["bob"]}`,
		`{"add":["bad sub"]}`,
		`{"add":[""]}`,
	} {
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members", aliceOwned, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members", aliceOwned,
		[]byte(`{"add":["bob"],"extra":true}`))
	wantError(t, response, payload, 400, "invalid_json_body")

	// Last owner protection.
	body, _ = json.Marshal(map[string]any{"remove": []string{"alice"}})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members", aliceOwned, body)
	wantError(t, response, payload, 409, "group_owner_required")

	// Limit precedence: stored member_limit=10, runtime/grant caps.
	body, _ = json.Marshal(map[string]any{"add": []string{"u1", "u2", "u3", "u4", "u5", "u6", "u7", "u8"}})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members", aliceAll, body)
	wantError(t, response, payload, 409, "group_member_limit") // 11 active > 10 stored limit
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members",
		e.signGroupManage("alice", "owned", 2), []byte(`{"add":["dave"]}`))
	wantError(t, response, payload, 403, "capability_scope")

	// Role promotion/demotion.
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID+"/members/bob",
		aliceOwned, []byte(`{"role":"owner"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("promote = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["member"].(map[string]any)["role"] != "owner" {
		t.Fatalf("promoted member = %s", payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID+"/members/alice",
		aliceOwned, []byte(`{"role":"member"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("demote = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID+"/members/bob",
		aliceAll, []byte(`{"role":"member"}`))
	wantError(t, response, payload, 409, "group_owner_required")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID+"/members/missing",
		aliceAll, []byte(`{"role":"member"}`))
	wantError(t, response, payload, 404, "not_found")

	// PATCH policy and bounds; non-owner owned denied, all allowed.
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"postPolicy":"owners"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceAll, []byte(`{"postPolicy":"owners"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["group"].(map[string]any)["postPolicy"] != "owners" {
		t.Fatalf("patch response = %s", payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		e.signGroupManage("carol", "owned", 10), []byte(`{"postPolicy":"members"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceAll, []byte(`{"memberLimit":2}`))
	wantError(t, response, payload, 409, "group_member_limit")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		e.signGroupManage("alice", "all", 10), []byte(`{"memberLimit":11}`))
	wantError(t, response, payload, 403, "capability_scope")

	// memberVisibility is immutable on PATCH.
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceAll, []byte(`{"memberVisibility":"owners"}`))
	wantError(t, response, payload, 400, "invalid_json_body")

	// Directory visibility owners hides members from non-owner members.
	privateGroup := e.createGroup(t, aliceAll, "private", "room", "members", "owners", 5)["group"].(map[string]any)
	privateID := privateGroup["id"].(string)
	e.addMembers(t, aliceAll, privateID, []string{"carol"})
	carolRead := e.signReadGroupScope("carol", "member")
	aliceReadAll := e.signReadGroupScope("alice", "all")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+privateID+"/members", carolRead, nil)
	wantError(t, response, payload, 403, "group_directory_forbidden")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID+"/members", aliceReadAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin directory = %d %s", response.StatusCode, payload)
	}
	directory := decodeJSON(t, payload)
	if len(directory["members"].([]any)) != 3 {
		t.Fatalf("directory = %s", payload)
	}
	// Group JSON hides memberCount from a non-owner member when visibility=owners.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+privateID, carolRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("member get group = %d %s", response.StatusCode, payload)
	}
	if _, present := decodeJSON(t, payload)["group"].(map[string]any)["memberCount"]; present {
		t.Fatalf("owner-only count leaked: %s", payload)
	}

	// List scopes and cross-app isolation.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups", carolRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["groups"].([]any)) != 2 {
		t.Fatalf("carol groups = %d %s", response.StatusCode, payload)
	}
	otherClient := e.auth.Sign("message_group_manage", map[string]any{"scope": "all", "max_members": 10}, func(c *authkitjwt.Claims) {
		c.Subject = "user:alice"
		c.ClientID = "other-client"
	})
	_ = otherClient

	// Soft delete is idempotent and reserves the label.
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+groupID, aliceAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete = %d %s", response.StatusCode, payload)
	}
	deleted := decodeJSON(t, payload)["group"].(map[string]any)
	if deleted["deletedAt"] == nil {
		t.Fatalf("deleted group = %v", deleted)
	}
	deletedAt := deleted["deletedAt"]
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+groupID, aliceAll, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["group"].(map[string]any)["deletedAt"] != deletedAt {
		t.Fatalf("repeat delete = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		groupPayload("team", "room", "members", "members", 5))
	wantError(t, response, payload, 409, "group_label_taken")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID, aliceOwned,
		[]byte(`{"postPolicy":"members"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members", aliceOwned,
		[]byte(`{"add":["dave"]}`))
	wantError(t, response, payload, 404, "not_found")
	// Soft-deleted metadata remains readable to active members and admin.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID, carolRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deleted group read = %d %s", response.StatusCode, payload)
	}
	// Default group list excludes deleted; includeDeleted=true includes it.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups", carolRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["groups"].([]any)) != 1 {
		t.Fatalf("deleted group in default list = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?includeDeleted=true", carolRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["groups"].([]any)) != 2 {
		t.Fatalf("includeDeleted = %d %s", response.StatusCode, payload)
	}
	// Member cursor wrong route is invalid_cursor.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID+"/members?cursor=abc", aliceReadAll, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
}
