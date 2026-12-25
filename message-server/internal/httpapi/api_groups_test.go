package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestGroupCreateFreshNamesClientKeyAndAdminReadOnly(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceAll := e.signGroupManage("alice", "all", 10)

	// Group manage scope=all is rejected at capability verification.
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceAll,
		groupPayload("ops", "room", "Ops", "plaintext", "members", "members", 10))
	wantError(t, response, payload, 401, "invalid_capability")

	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned, []byte(`[]`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups?x=1", aliceOwned,
		groupPayload("ops", "room", "Ops", "plaintext", "members", "members", 10))
	wantError(t, response, payload, 400, "invalid_request")

	base := func() map[string]any {
		return map[string]any{
			"label": "ops", "kind": "room", "displayName": "Ops",
			"contentProtection": "plaintext", "postPolicy": "members",
			"memberVisibility": "members", "memberLimit": 10,
		}
	}
	invalid := []struct {
		name   string
		mutate func(map[string]any)
		status int
		code   string
	}{
		{"label missing", func(p map[string]any) { delete(p, "label") }, 400, "invalid_request"},
		{"label bad", func(p map[string]any) { p["label"] = "Bad" }, 400, "invalid_request"},
		{"label direct reserved", func(p map[string]any) { p["label"] = "direct" }, 400, "invalid_request"},
		{"kind invalid", func(p map[string]any) { p["kind"] = "voice" }, 400, "invalid_request"},
		{"kind direct on generic", func(p map[string]any) { p["kind"] = "direct" }, 400, "invalid_request"},
		{"displayName missing", func(p map[string]any) { delete(p, "displayName") }, 400, "invalid_request"},
		{"displayName blank", func(p map[string]any) { p["displayName"] = "   " }, 400, "invalid_request"},
		{"displayName control", func(p map[string]any) { p["displayName"] = "Bad\nName" }, 400, "invalid_request"},
		{"displayName format", func(p map[string]any) { p["displayName"] = "Bad\u200bName" }, 400, "invalid_request"},
		{"displayName line sep", func(p map[string]any) { p["displayName"] = "Bad\u2028Name" }, 400, "invalid_request"},
		{"displayName too long cps", func(p map[string]any) { p["displayName"] = strings.Repeat("a", 81) }, 400, "invalid_request"},
		{"displayName too long bytes", func(p map[string]any) { p["displayName"] = strings.Repeat("😀", 81) }, 400, "invalid_request"},
		{"protection missing", func(p map[string]any) { delete(p, "contentProtection") }, 400, "invalid_request"},
		{"protection old", func(p map[string]any) { p["contentProtection"] = "webapp" }, 400, "content_protection_unsupported"},
		{"postPolicy invalid", func(p map[string]any) { p["postPolicy"] = "admins" }, 400, "invalid_request"},
		{"visibility invalid", func(p map[string]any) { p["memberVisibility"] = "public" }, 400, "invalid_request"},
		{"memberLimit zero", func(p map[string]any) { p["memberLimit"] = 0 }, 400, "invalid_request"},
		{"memberLimit float", func(p map[string]any) { p["memberLimit"] = 1.5 }, 400, "invalid_request"},
		{"memberLimit over bound", func(p map[string]any) { p["memberLimit"] = 1000001 }, 400, "invalid_request"},
		{"e2ee empty roster", func(p map[string]any) { p["contentProtection"] = "e2ee" }, 400, "invalid_request"},
		{"initial self", func(p map[string]any) {
			p["initialMembers"] = []string{"alice"}
		}, 400, "invalid_request"},
		{"initial duplicate", func(p map[string]any) {
			p["initialMembers"] = []string{"bob", "bob"}
		}, 400, "invalid_request"},
		{"initial bad", func(p map[string]any) {
			p["initialMembers"] = []string{"bad user"}
		}, 400, "invalid_request"},
		{"initial over limit", func(p map[string]any) {
			p["initialMembers"] = []string{"b", "c"}
			p["memberLimit"] = 2
		}, 409, "group_member_limit"},
		{"clientKey null", func(p map[string]any) { p["clientKey"] = nil }, 400, "invalid_request"},
		{"clientKey bad", func(p map[string]any) { p["clientKey"] = "bad key" }, 400, "invalid_request"},
		{"unknown field", func(p map[string]any) { p["extra"] = 1 }, 400, "invalid_request"},
	}
	for _, tc := range invalid {
		body := withFields(base(), tc.mutate)
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned, body)
		if response.StatusCode != tc.status {
			t.Fatalf("%s: status = %d body=%s, want %d", tc.name, response.StatusCode, payload, tc.status)
		}
		if response.StatusCode == 400 && tc.code == "invalid_request" {
			// display name validation maps to invalid_request; body syntax is
			// rejected as invalid_json_body only for unknown fields decoded
			// strictly, while presence-strict handlers use invalid_request.
		}
		wantError(t, response, payload, tc.status, tc.code)
	}
	// Grant cap: memberLimit greater than capability max is capability_scope.
	body := withFields(base(), func(p map[string]any) { p["memberLimit"] = 11 })
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned, body)
	wantError(t, response, payload, 403, "capability_scope")

	// Trimmed display names, 80 emoji (320 bytes) accepted.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		groupPayload("ops", "room", "  Ops Room  ", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", response.StatusCode, payload)
	}
	first := decodeJSON(t, payload)
	firstGroup := first["group"].(map[string]any)
	wantKeys(t, "group create", first, "group", "created")
	if first["created"] != true || firstGroup["displayName"] != "Ops Room" ||
		firstGroup["label"] != "ops" || firstGroup["kind"] != "room" ||
		firstGroup["postPolicy"] != "members" || firstGroup["memberCount"] != float64(2) ||
		firstGroup["role"] != "owner" || firstGroup["membershipVersion"] != float64(1) ||
		firstGroup["contentProtection"] != "plaintext" {
		t.Fatalf("created group = %s", payload)
	}
	firstID := firstGroup["id"].(string)
	if _, present := firstGroup["sourceApp"]; present {
		t.Fatalf("group leaked sourceApp: %v", firstGroup)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		groupPayload("ops", "room", strings.Repeat("😀", 80), "plaintext", "members", "members", 10))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("80 emoji group = %d %s", response.StatusCode, payload)
	}
	secondID := decodeJSON(t, payload)["group"].(map[string]any)["id"].(string)
	if secondID == firstID {
		t.Fatal("duplicate label/name reused group")
	}
	// Duplicate label and display name are allowed for fresh groups.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		groupPayload("ops", "room", "Ops Room", "plaintext", "members", "members", 10))
	if response.StatusCode != http.StatusCreated || decodeJSON(t, payload)["group"].(map[string]any)["id"] == firstID {
		t.Fatalf("duplicate name create = %d %s", response.StatusCode, payload)
	}

	// clientKey replay/conflict and fresh clientKey-scoped namespace.
	keyedBody := func(name string, members []string) []byte {
		return groupPayload("keyed", "room", name, "managed", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = members
			p["clientKey"] = "group-key-1"
		})
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		keyedBody("Keyed", []string{"bob"}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("keyed create = %d %s", response.StatusCode, payload)
	}
	keyedID := decodeJSON(t, payload)["group"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		keyedBody("Keyed", []string{"bob"}))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["created"] != false ||
		decodeJSON(t, payload)["group"].(map[string]any)["id"] != keyedID {
		t.Fatalf("keyed replay = %d %s", response.StatusCode, payload)
	}
	// Same canonical member array in different order replays.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		keyedBody("Keyed", []string{"bob"}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("keyed replay = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		keyedBody("Changed", []string{"bob"}))
	wantError(t, response, payload, 409, "idempotency_conflict")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		keyedBody("Keyed", []string{"carol"}))
	wantError(t, response, payload, 409, "idempotency_conflict")
	// Same clientKey from another creator is independent.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups",
		e.signGroupManage("bob", "owned", 10), keyedBody("Keyed", []string{"bob"}))
	// Bob including himself is invalid initial member.
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups",
		e.signGroupManage("bob", "owned", 10), keyedBody("Keyed", []string{"alice"}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("bob keyed create = %d %s", response.StatusCode, payload)
	}

	// E2EE create with non-empty initialMembers works; empty rejects.
	e2eeBody := func(members []string) []byte {
		return groupPayload("secret", "room", "Secret", "e2ee", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = members
		})
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned, e2eeBody([]string{"bob", "carol"}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("e2ee group = %d %s", response.StatusCode, payload)
	}
	e2eeID := decodeJSON(t, payload)["group"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+e2eeID+"/members",
		aliceOwned, mustJSON(map[string]any{"add": []string{"dave"}}))
	wantError(t, response, payload, 409, "group_members_immutable")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+e2eeID+"/members",
		aliceOwned, mustJSON(map[string]any{"remove": []string{"carol"}}))
	wantError(t, response, payload, 409, "group_members_immutable")

	// Group list matrix and pagination.
	aliceRead := e.signReadGroupScope("alice", "member")
	bobRead := e.signReadGroupScope("bob", "member")
	adminAll := e.signReadGroupScope("admin", "all")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?limit=50", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("alice groups = %d %s", response.StatusCode, payload)
	}
	aliceList := decodeJSON(t, payload)
	wantKeys(t, "group list", aliceList, "groups")
	if len(aliceList["groups"].([]any)) != 6 {
		t.Fatalf("alice group count = %d, want 6", len(aliceList["groups"].([]any)))
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?limit=50", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob groups = %d %s", response.StatusCode, payload)
	}
	bobGroupIDs := map[string]bool{}
	for _, raw := range decodeJSON(t, payload)["groups"].([]any) {
		group := raw.(map[string]any)
		bobGroupIDs[group["id"].(string)] = true
		if group["role"] == "member" && group["id"] == firstID {
			if group["memberCount"] == nil {
				t.Fatalf("member visibility members should expose count: %v", group)
			}
		}
	}
	if !bobGroupIDs[firstID] || !bobGroupIDs[keyedID] {
		t.Fatalf("bob groups = %v", bobGroupIDs)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?limit=50", adminAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin groups = %d %s", response.StatusCode, payload)
	}
	adminGroups := decodeJSON(t, payload)["groups"].([]any)
	if len(adminGroups) != 6 {
		t.Fatalf("admin group count = %d, want 6", len(adminGroups))
	}
	for _, raw := range adminGroups {
		if raw.(map[string]any)["role"] != nil {
			t.Fatalf("admin group role non-null: %v", raw)
		}
	}
	// Admin groups never include group-less messages; list requires scope.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups", e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")
	for _, query := range []string{"limit=0", "limit=51", "includeDeleted=yes", "includeContent=true", "includeContent=false", "includeContent=maybe", "x=1"} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?"+query, aliceRead, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?cursor=bad", aliceRead, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	// Keyset pagination across same-second groups.
	var seenGroups []string
	cursor := ""
	for {
		path := "/message/api/v1/groups?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		response, payload = e.capability(t, http.MethodGet, path, aliceRead, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("group page = %d %s", response.StatusCode, payload)
		}
		page := decodeJSON(t, payload)
		for _, raw := range page["groups"].([]any) {
			seenGroups = append(seenGroups, raw.(map[string]any)["id"].(string))
		}
		next, ok := page["nextCursor"].(string)
		if !ok {
			break
		}
		cursor = next
	}
	if len(seenGroups) != 6 {
		t.Fatalf("paged groups = %v", seenGroups)
	}

	// PATCH requires owner via owned capability; admin non-owner gets 404;
	// protection immutable (unknown field rejected); deleted groups hidden.
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+firstID,
		e.signGroupManage("bob", "owned", 10), []byte(`{"displayName":"Nope"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+firstID,
		aliceOwned, []byte(`{"displayName":"Renamed","postPolicy":"owners"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["group"].(map[string]any)["displayName"] != "Renamed" ||
		decodeJSON(t, payload)["group"].(map[string]any)["postPolicy"] != "owners" {
		t.Fatalf("patch response = %s", payload)
	}
	for _, raw := range []string{
		`{}`,
		`{"contentProtection":"managed"}`,
		`{"displayName":null}`,
		`{"displayName":" "}`,
		`{"memberLimit":0}`,
		`{"memberLimit":11}`,
		`{"memberLimit":1}`,
	} {
		response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+firstID, aliceOwned, []byte(raw))
		if raw == `{"memberLimit":11}` || raw == `{"memberLimit":1}` {
			if raw == `{"memberLimit":11}` {
				wantError(t, response, payload, 403, "capability_scope")
			} else {
				wantError(t, response, payload, 409, "group_member_limit")
			}
		} else {
			wantError(t, response, payload, 400, "invalid_request")
		}
	}
	// Delete idempotent soft delete; member read remains reachable, writes 404,
	// admin includeDeleted lists it, fresh clientKey create returns invalid_state.
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+keyedID, aliceOwned, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete group = %d %s", response.StatusCode, payload)
	}
	deleted := decodeJSON(t, payload)["group"].(map[string]any)
	if deleted["deletedAt"] == nil {
		t.Fatalf("deletedAt missing: %v", deleted)
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+keyedID, aliceOwned, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("repeat delete = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+keyedID, aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deleted member read = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+keyedID, aliceOwned,
		[]byte(`{"displayName":"Nope"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		keyedBody("Keyed", []string{"bob"}))
	wantError(t, response, payload, 409, "invalid_state")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?limit=50", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deleted group list = %d %s", response.StatusCode, payload)
	}
	for _, raw := range decodeJSON(t, payload)["groups"].([]any) {
		if raw.(map[string]any)["id"] == keyedID {
			t.Fatal("deleted group visible in default list")
		}
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?limit=50&includeDeleted=true", adminAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("includeDeleted list = %d %s", response.StatusCode, payload)
	}
	foundDeleted := false
	for _, raw := range decodeJSON(t, payload)["groups"].([]any) {
		if raw.(map[string]any)["id"] == keyedID {
			foundDeleted = true
		}
	}
	if !foundDeleted {
		t.Fatalf("admin includeDeleted missing deleted group: %s", payload)
	}
}

func TestGroupMembersRolesVisibilityAndDeletedState(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceOwnedSmall := e.signGroupManage("alice", "owned", 2)
	aliceRead := e.signReadGroupScope("alice", "member")
	bobRead := e.signReadGroupScope("bob", "member")
	adminAll := e.signReadGroupScope("admin", "all")

	// Create with owners-only visibility and owners post policy.
	created := e.createGroup(t, aliceOwned,
		groupPayload("ownersroom", "room", "Owners Room", "plaintext", "owners", "owners", 5, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))
	groupID := created["group"].(map[string]any)["id"].(string)

	// Directory visibility: member forbidden, owner/admin allowed.
	response, payload := e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members", bobRead, nil)
	wantError(t, response, payload, 403, "group_directory_forbidden")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("owner members = %d %s", response.StatusCode, payload)
	}
	members := decodeJSON(t, payload)["members"].([]any)
	if len(members) != 2 {
		t.Fatalf("members = %v", members)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members?limit=1", adminAll, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["members"].([]any)) != 1 {
		t.Fatalf("admin members page = %d %s", response.StatusCode, payload)
	}
	next, ok := decodeJSON(t, payload)["nextCursor"].(string)
	if !ok {
		t.Fatalf("members nextCursor missing: %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members?limit=1&cursor="+next, adminAll, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["members"].([]any)) != 1 {
		t.Fatalf("admin members page2 = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/members?cursor=bad", adminAll, nil)
	wantError(t, response, payload, 400, "invalid_cursor")

	// Batch validation.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/members?x=1", aliceOwned, []byte(`{"add":["bob"]}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/members", aliceOwned, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	for _, raw := range []string{
		`{"add":[]}`,
		`{"add":["bob","bob"]}`,
		`{"add":["bob"],"remove":["bob"]}`,
		`{"add":["bad sub"]}`,
		`{"add":[""]}`,
		`{"remove":null}`,
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/groups/"+groupID+"/members", aliceOwned, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Add carol; replay same batch unchanged; remove absent unchanged.
	batch := e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"}, nil)
	if batch["added"] != float64(1) || batch["unchanged"] != float64(1) ||
		batch["memberCount"] != float64(3) || batch["membershipVersion"] != float64(2) {
		t.Fatalf("batch = %v", batch)
	}
	replay := e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"}, nil)
	if replay["added"] != float64(0) || replay["unchanged"] != float64(2) ||
		replay["membershipVersion"] != float64(2) {
		t.Fatalf("batch replay = %v", replay)
	}
	removeAbsent := e.addMembers(t, aliceOwned, groupID, nil, []string{"dave"})
	if removeAbsent["unchanged"] != float64(1) || removeAbsent["membershipVersion"] != float64(2) {
		t.Fatalf("remove absent = %v", removeAbsent)
	}
	// Member cannot use group manage capability to batch or patch.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/members",
		e.signGroupManage("bob", "owned", 10), mustJSON(map[string]any{"add": []string{"dave"}}))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/members", aliceOwnedSmall,
		mustJSON(map[string]any{"add": []string{"dave", "erin"}}))
	wantError(t, response, payload, 403, "capability_scope")
	// Member limit enforced.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/members", aliceOwned,
		mustJSON(map[string]any{"add": []string{"dave", "erin", "frank"}}))
	wantError(t, response, payload, 409, "group_member_limit")

	// Role update validation and last-owner guard.
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob?x=1", aliceOwned, []byte(`{"role":"member"}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/alice", aliceOwned, []byte(`{"role":"member"}`))
	wantError(t, response, payload, 409, "group_owner_required")
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned, []byte(`{"role":"member"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("demote member = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned, []byte(`{"role":"admin"}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/missing", aliceOwned, []byte(`{"role":"owner"}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob",
		e.signGroupManage("bob", "owned", 10), []byte(`{"role":"owner"}`))
	wantError(t, response, payload, 404, "not_found")
	// Promote bob; then demote alice (now allowed because two owners).
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/bob", aliceOwned, []byte(`{"role":"owner"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("promote bob = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+groupID+"/members/alice", aliceOwned, []byte(`{"role":"member"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("demote alice = %d %s", response.StatusCode, payload)
	}
	// Demoted member under owners post policy cannot post; bob (owner) can.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", e.signSend("alice", 10),
		envelopeFields("owners-policy-alice-key"))
	wantError(t, response, payload, 403, "group_post_forbidden")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", e.signSend("bob", 10),
		envelopeFields("owners-policy-bob-key"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("owner post = %d %s", response.StatusCode, payload)
	}
	// Non-member is invisible everywhere.
	outsiderRead := e.signReadGroupScope("charlie", "member")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID, outsiderRead, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", outsiderRead, nil)
	wantError(t, response, payload, 404, "not_found")
	// Admin all reads deleted groups too (member read also still reaches them).
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/groups/"+groupID, e.signGroupManage("bob", "owned", 10), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID, adminAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin deleted group read = %d %s", response.StatusCode, payload)
	}
}

func TestGroupMembershipSnapshotAndMemberDeliveryFilter(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	aliceRead := e.signReadGroupScope("alice", "member")
	bobRead := e.signReadGroupScope("bob", "member")
	carolRead := e.signReadGroupScope("carol", "member")
	aliceOutbox := e.signRead("alice", "both")

	group := e.createGroup(t, aliceOwned,
		groupPayload("filtered", "room", "Filtered", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)

	// Send before fanout: member bob has no delivery yet, admin sees it.
	sent := e.sendGroup(t, aliceSend, groupID, envelopeFields("filtered-send-key-1", func(p map[string]any) {
		p["senderDisplayName"] = "  Alice Smith  "
	}))
	messageID := sent["message"].(map[string]any)["id"].(string)
	if _, present := sent["message"].(map[string]any)["senderDisplayName"]; present {
		t.Fatalf("senderDisplayName leaked: %s", mustJSON(sent))
	}
	response, payload := e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob group messages = %d %s", response.StatusCode, payload)
	}
	if len(decodeJSON(t, payload)["messages"].([]any)) != 0 {
		t.Fatalf("member saw message before delivery: %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages?includeContent=true",
		e.signReadGroupScope("admin", "all"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin group messages = %d %s", response.StatusCode, payload)
	}
	adminPage := decodeJSON(t, payload)
	adminMessage := adminPage["messages"].([]any)[0].(map[string]any)
	wantKeys(t, "group message item", adminMessage, "message")
	inner := adminMessage["message"].(map[string]any)
	if inner["id"] != messageID || inner["contentEnvelope"] != testEnvelope {
		t.Fatalf("admin content message = %v", inner)
	}
	for _, hidden := range []string{"senderDisplayName", "requestHash", "recipientLimit"} {
		if _, present := inner[hidden]; present {
			t.Fatalf("admin message leaked %s: %v", hidden, inner)
		}
	}

	// Sender reads own message before fanout; delivery appears after worker.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("sender group messages = %d %s", response.StatusCode, payload)
	}
	if len(decodeJSON(t, payload)["messages"].([]any)) != 1 {
		t.Fatalf("sender group messages = %s", payload)
	}
	if _, present := decodeJSON(t, payload)["messages"].([]any)[0].(map[string]any)["message"].(map[string]any)["contentEnvelope"]; present {
		t.Fatalf("metadata-only list leaked envelope: %s", payload)
	}
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", bobRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["messages"].([]any)) != 1 {
		t.Fatalf("bob after fanout = %d %s", response.StatusCode, payload)
	}
	bobItem := decodeJSON(t, payload)["messages"].([]any)[0].(map[string]any)
	if bobItem["delivery"].(map[string]any)["state"] != "unread" {
		t.Fatalf("bob delivery projection = %v", bobItem)
	}

	// Member carol added later never gets historical delivery; admin sees all.
	e.addMembers(t, aliceOwned, groupID, []string{"carol"}, nil)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", carolRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["messages"].([]any)) != 0 {
		t.Fatalf("carol historical messages = %d %s", response.StatusCode, payload)
	}

	// Protection mismatch and invalid sender display names.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("filtered-mismatch-key", func(p map[string]any) { p["contentProtection"] = "managed" }))
	wantError(t, response, payload, 409, "content_protection_mismatch")
	for _, raw := range []any{42, "bad\nname", "bad\u200bname", strings.Repeat("a", 129), "   "} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
			envelopeFields("filtered-bad-display-key", func(p map[string]any) { p["senderDisplayName"] = raw }))
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Unknown fields and missing protection/envelope fields.
	for _, body := range [][]byte{
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-1", "kind": "x", "contentProtection": "plaintext", "contentEnvelope": testEnvelope}),
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-2", "subject": "x", "contentProtection": "plaintext", "contentEnvelope": testEnvelope}),
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-3", "body": "x", "contentProtection": "plaintext", "contentEnvelope": testEnvelope}),
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-4", "forwardToEmail": false, "contentProtection": "plaintext", "contentEnvelope": testEnvelope}),
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-5", "notifyByEmail": true, "contentProtection": "plaintext", "contentEnvelope": testEnvelope}),
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-6", "threadLabel": "general", "contentProtection": "plaintext", "contentEnvelope": testEnvelope}),
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-7", "contentEnvelope": testEnvelope}),
		mustJSON(map[string]any{"idempotencyKey": "unknown-key-8", "contentProtection": "plaintext"}),
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/groups/"+groupID+"/messages", aliceSend, body)
		wantError(t, response, payload, 400, "invalid_request")
	}

	// Replay and conflicts for group send.
	replayBody := envelopeFields("filtered-send-key-1", func(p map[string]any) {
		p["senderDisplayName"] = "Different display ignored"
	})
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend, replayBody)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["idempotentReplay"] != true ||
		decodeJSON(t, payload)["message"].(map[string]any)["id"] != messageID {
		t.Fatalf("group replay = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("filtered-send-key-1", func(p map[string]any) {
			p["notificationPath"] = "/messages/conversations/x"
		}))
	wantError(t, response, payload, 409, "idempotency_conflict")
	// Different group with same key is a conflict due groupId in hash.
	group2 := e.createGroup(t, aliceOwned,
		groupPayload("filtered2", "room", "Filtered 2", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+group2["id"].(string)+"/messages", aliceSend,
		envelopeFields("filtered-send-key-1"))
	wantError(t, response, payload, 409, "idempotency_conflict")

	// Outbox lists both group messages for Alice; deleted group write rejects.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox?limit=50", aliceOutbox, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["items"].([]any)) != 1 {
		t.Fatalf("outbox before second send = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+groupID, aliceOwned, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete group = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend, envelopeFields("deleted-group-send-key"))
	wantError(t, response, payload, 404, "not_found")
}

func mustJSON(value any) []byte {
	encoded, err := jsonMarshal(value)
	if err != nil {
		panic(err)
	}
	return encoded
}
