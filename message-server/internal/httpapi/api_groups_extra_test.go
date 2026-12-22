package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	cursorcodec "github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
)

func TestGroupRoutesScopesPaginationValidationAndCrossApp(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceAll := e.signGroupManage("alice", "all", 100)
	aliceMemberRead := e.signReadGroupScope("alice", "member")
	aliceOutbox := e.signRead("alice", "outbox")

	// Auth and body validation.
	response, payload := e.anonymous(t, http.MethodPost, "/message/api/v1/groups",
		groupPayload("anon", "room", "members", "members", 5))
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOutbox,
		groupPayload("wrong-purpose", "room", "members", "members", 5))
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups", aliceOutbox, nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups",
		e.signAddress("alice"), nil)
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.anonymous(t, http.MethodGet, "/message/api/v1/groups", nil)
	wantError(t, response, payload, 401, "capability_required")
	for query, code := range map[string]string{
		"?limit=0": "invalid_request", "?limit=51": "invalid_request",
		"?limit=x": "invalid_request", "?includeDeleted=maybe": "invalid_request",
		"?cursor=bad": "invalid_cursor",
	} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups"+query,
			aliceMemberRead, nil)
		wantError(t, response, payload, 400, code)
	}
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/groups",
		aliceOwned, groupPayload("bad-method", "room", "members", "members", 5))
	wantError(t, response, payload, 404, "not_found")

	// Create response shape and directory.
	created := e.createGroup(t, aliceOwned, "alpha", "room", "members", "members", 10)
	if created["created"] != true {
		t.Fatalf("create alpha = %v", created)
	}
	group := created["group"].(map[string]any)
	groupID := group["id"].(string)
	wantKeys(t, "ownerGroup", group, "id", "label", "kind", "postPolicy",
		"memberVisibility", "memberLimit", "memberCount", "membershipVersion",
		"role", "createdAt", "updatedAt")
	if group["label"] != "alpha" || group["kind"] != "room" || group["postPolicy"] != "members" ||
		group["memberVisibility"] != "members" || group["memberLimit"] != float64(10) ||
		group["memberCount"] != float64(1) || group["membershipVersion"] != float64(1) ||
		group["role"] != "owner" {
		t.Fatalf("created group = %v", group)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID,
		aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get group = %d %s", response.StatusCode, payload)
	}
	getGroup := decodeJSON(t, payload)
	wantKeys(t, "groupGet", getGroup, "group")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/missing",
		aliceMemberRead, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID,
		aliceOwned, groupPayload("ignored", "room", "members", "members", 5))
	wantError(t, response, payload, 404, "not_found")

	batch := e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol", "dave"})
	wantKeys(t, "membershipBatch", batch, "added", "removed", "unchanged",
		"memberCount", "membershipVersion")
	if batch["added"] != float64(3) || batch["memberCount"] != float64(4) ||
		batch["membershipVersion"] != float64(2) {
		t.Fatalf("batch = %v", batch)
	}
	// Member directory pagination and cursors.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members?limit=2", aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("members page1 = %d %s", response.StatusCode, payload)
	}
	membersPage1 := decodeJSON(t, payload)
	wantKeys(t, "membersPage1", membersPage1, "members", "nextCursor")
	page1Members := membersPage1["members"].([]any)
	if len(page1Members) != 2 ||
		page1Members[0].(map[string]any)["authSub"] != "alice" ||
		page1Members[1].(map[string]any)["authSub"] != "bob" {
		t.Fatalf("members page1 = %s", payload)
	}
	wantKeys(t, "groupMember", page1Members[0].(map[string]any), "authSub", "role", "addedAt")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members?limit=2&cursor="+
			membersPage1["nextCursor"].(string), aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("members page2 = %d %s", response.StatusCode, payload)
	}
	membersPage2 := decodeJSON(t, payload)
	page2Members := membersPage2["members"].([]any)
	if len(page2Members) != 2 ||
		page2Members[0].(map[string]any)["authSub"] != "carol" ||
		page2Members[1].(map[string]any)["authSub"] != "dave" {
		t.Fatalf("members page2 = %s", payload)
	}
	if _, present := membersPage2["nextCursor"]; present {
		t.Fatalf("members page2 cursor = %v", membersPage2["nextCursor"])
	}
	for query, code := range map[string]string{
		"?limit=201": "invalid_request", "?limit=0": "invalid_request",
		"?cursor=bad": "invalid_cursor",
	} {
		response, payload = e.capability(t, http.MethodGet,
			"/message/api/v1/groups/"+groupID+"/members"+query, aliceMemberRead, nil)
		wantError(t, response, payload, 400, code)
	}
	wrongRouteCursor, err := e.server.cursors.SealAuthSub(cursorcodec.RouteThreadParticipants, "alice")
	if err != nil {
		t.Fatal(err)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members?cursor="+wrongRouteCursor, aliceMemberRead, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	// Role update shape and validation.
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned, []byte(`{"role":"owner"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("promote bob = %d %s", response.StatusCode, payload)
	}
	roleRes := decodeJSON(t, payload)
	wantKeys(t, "groupMemberResponse", roleRes, "member")
	if roleRes["member"].(map[string]any)["role"] != "owner" {
		t.Fatalf("promoted member = %s", payload)
	}
	for _, raw := range []string{`{}`, `{"role":"admin"}`, `{"role":null}`} {
		response, payload = e.capability(t, http.MethodPatch,
			"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned,
		[]byte(`{"role":"member","extra":1}`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/missing", aliceOwned, []byte(`{"role":"member"}`))
	wantError(t, response, payload, 404, "not_found")
	// Demote bob back for stable owner set.
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned, []byte(`{"role":"member"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("demote bob = %d %s", response.StatusCode, payload)
	}

	// Private (owners-only) directory visibility: member hides count/directory.
	private := e.createGroup(t, aliceAll, "private", "list", "owners", "owners", 5)
	privateID := private["group"].(map[string]any)["id"].(string)
	e.addMembers(t, aliceAll, privateID, []string{"bob"})
	bobMemberRead := e.signReadGroupScope("bob", "member")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+privateID+"/members", bobMemberRead, nil)
	wantError(t, response, payload, 403, "group_directory_forbidden")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+privateID,
		bobMemberRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("private member get = %d %s", response.StatusCode, payload)
	}
	privateView := decodeJSON(t, payload)["group"].(map[string]any)
	if _, present := privateView["memberCount"]; present {
		t.Fatalf("private group leaked memberCount: %v", privateView)
	}
	if privateView["role"] != "member" {
		t.Fatalf("private member role = %v", privateView["role"])
	}
	wantKeys(t, "privateMemberGroup", privateView, "id", "label", "kind", "postPolicy",
		"memberVisibility", "memberLimit", "membershipVersion", "role", "createdAt", "updatedAt")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+privateID,
		aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK ||
		decodeJSON(t, payload)["group"].(map[string]any)["memberCount"] != float64(2) {
		t.Fatalf("private owner get = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+privateID+"/members", e.signReadGroupScope("erin", "all"), nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["members"].([]any)) != 2 {
		t.Fatalf("all-scope private directory = %d %s", response.StatusCode, payload)
	}

	// Group list pagination over alpha/private; membership scope respects
	// source app and soft deletes.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?limit=1",
		aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("groups page1 = %d %s", response.StatusCode, payload)
	}
	groupsPage1 := decodeJSON(t, payload)
	wantKeys(t, "groupsPage1", groupsPage1, "groups", "nextCursor")
	if len(groupsPage1["groups"].([]any)) != 1 {
		t.Fatalf("groups page1 = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups?limit=1&cursor="+groupsPage1["nextCursor"].(string), aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("groups page2 = %d %s", response.StatusCode, payload)
	}
	groupsPage2 := decodeJSON(t, payload)
	if len(groupsPage2["groups"].([]any)) != 1 || groupsPage2["nextCursor"] != nil {
		t.Fatalf("groups page2 = %s", payload)
	}
	if _, present := groupsPage2["nextCursor"]; present {
		t.Fatalf("groups page2 cursor = %v", groupsPage2["nextCursor"])
	}
	seenGroups := map[string]bool{
		groupsPage1["groups"].([]any)[0].(map[string]any)["id"].(string): true,
		groupsPage2["groups"].([]any)[0].(map[string]any)["id"].(string): true,
	}
	if !seenGroups[groupID] || !seenGroups[privateID] {
		t.Fatalf("paged groups = %v", seenGroups)
	}
	// Outsider under all scope sees the same source_app groups.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups",
		e.signReadGroupScope("erin", "all"), nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["groups"].([]any)) != 2 {
		t.Fatalf("all-scope group list = %d %s", response.StatusCode, payload)
	}
	// Non-member member scope sees no groups.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups",
		e.signReadGroupScope("erin", "member"), nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["groups"].([]any)) != 0 {
		t.Fatalf("outsider member list = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/missing",
		e.signReadGroupScope("erin", "all"), nil)
	wantError(t, response, payload, 404, "not_found")

	// PATCH validation/bounds: runtime max_group_members=5.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_group_members":5}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("set max_group_members = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"postPolicy":"admins"}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"memberLimit":0}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"postPolicy":"owners"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch policy = %d %s", response.StatusCode, payload)
	}
	patched := decodeJSON(t, payload)
	wantKeys(t, "patchedGroup", patched, "group")
	if patched["group"].(map[string]any)["postPolicy"] != "owners" {
		t.Fatalf("patched group = %s", payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"memberLimit":3}`))
	wantError(t, response, payload, 409, "group_member_limit")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"memberLimit":11}`))
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceAll, []byte(`{"memberLimit":11}`))
	wantError(t, response, payload, 409, "group_member_limit")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"memberLimit":5,"memberVisibility":"owners"}`))
	wantError(t, response, payload, 400, "invalid_json_body")
	// Non-owner owned-scope and owner-less scope denial both 404.
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		e.signGroupManage("bob", "owned", 10), []byte(`{"postPolicy":"members"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+groupID,
		e.signGroupManage("bob", "owned", 10), nil)
	wantError(t, response, payload, 404, "not_found")

	// Batch runtime max entries=1; member limit enforcement after adding.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_group_batch_recipients":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("set max_group_batch = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members",
		aliceOwned, []byte(`{"add":["erin","frank"]}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members",
		aliceOwned, []byte(`{"add":["erin"]}`))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["memberCount"] != float64(5) {
		t.Fatalf("batch single add = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members",
		aliceOwned, []byte(`{"add":["frank"]}`))
	wantError(t, response, payload, 409, "group_member_limit")

	// Cross-app: tokens with another client_id cannot see/mutate alpha.
	otherManage := e.auth.Sign("message_group_manage", map[string]any{"scope": "owned", "max_members": 10},
		func(c *authkitjwt.Claims) { c.Subject = "user:alice"; c.ClientID = "other-client" })
	otherRead := e.auth.Sign("message_read", map[string]any{"box": "none", "group_scope": "member"},
		func(c *authkitjwt.Claims) { c.Subject = "user:alice"; c.ClientID = "other-client" })
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID,
		otherRead, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		otherManage, []byte(`{"postPolicy":"members"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", otherManage,
		groupPayload("other", "room", "members", "members", 5))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("other-client create = %d %s", response.StatusCode, payload)
	}
	otherID := decodeJSON(t, payload)["group"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups", otherRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("other-client list = %d %s", response.StatusCode, payload)
	}
	otherGroups := decodeJSON(t, payload)["groups"].([]any)
	if len(otherGroups) != 1 || otherGroups[0].(map[string]any)["id"] != otherID {
		t.Fatalf("other-client groups = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID,
		otherRead, nil)
	wantError(t, response, payload, 404, "not_found")

	// Soft delete hides from default lists; includeDeleted shows both.
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+groupID,
		aliceOwned, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete alpha = %d %s", response.StatusCode, payload)
	}
	deletedGroup := decodeJSON(t, payload)["group"].(map[string]any)
	if deletedGroup["deletedAt"] == nil {
		t.Fatalf("deleted alpha = %v", deletedGroup)
	}
	wantKeys(t, "deletedGroup", deletedGroup, "id", "label", "kind", "postPolicy",
		"memberVisibility", "memberLimit", "memberCount", "membershipVersion",
		"role", "createdAt", "updatedAt", "deletedAt")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups",
		aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("list after delete = %d %s", response.StatusCode, payload)
	}
	defaultGroups := decodeJSON(t, payload)["groups"].([]any)
	if len(defaultGroups) != 1 || defaultGroups[0].(map[string]any)["id"] == groupID {
		t.Fatalf("default list after delete = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?includeDeleted=true",
		aliceMemberRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["groups"].([]any)) != 2 {
		t.Fatalf("includeDeleted list = %d %s", response.StatusCode, payload)
	}
	// JSON helper sanity for raw payloads used above.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatal(err)
	}
}
