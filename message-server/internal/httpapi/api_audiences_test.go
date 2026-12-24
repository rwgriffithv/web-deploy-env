package httpapi

import (
	"context"
	"net/http"
	"testing"
)

func TestAudienceLifecycleCreatorScopeAndSend(t *testing.T) {
	e := newGroupEnv(t)
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)

	// Create/replay clientKey + strict body.
	response, payload := e.anonymous(t, http.MethodGet, "/message/api/v1/audiences", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend, []byte(`[]`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"unknown":1}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":null}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"bad key"}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences?x=1", aliceSend, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")

	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"aud-key-1"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create audience = %d %s", response.StatusCode, payload)
	}
	created := decodeJSON(t, payload)
	wantKeys(t, "create audience", created, "audience", "created")
	audience := created["audience"].(map[string]any)
	wantKeys(t, "audience metadata", audience,
		"id", "kind", "state", "entryCount", "createdAt")
	if created["created"] != true || audience["kind"] != "explicit" ||
		audience["state"] != "collecting" || audience["entryCount"] != float64(0) {
		t.Fatalf("audience = %s", payload)
	}
	audienceID := audience["id"].(string)
	// Retry key replays 200.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"aud-key-1"}`))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["created"] != false ||
		decodeJSON(t, payload)["audience"].(map[string]any)["id"] != audienceID {
		t.Fatalf("audience replay = %d %s", response.StatusCode, payload)
	}
	// Creator scope and sourceApp isolation.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get audience = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/audiences/"+audienceID, bobSend, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/audiences/"+audienceID+"?x=1", aliceSend, nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/audiences/bad id", aliceSend, nil)
	wantError(t, response, payload, 404, "not_found")

	// Entry validation, dedupe, and cumulative caps.
	for _, raw := range []string{
		`{}`,
		`{"add":[]}`,
		`{"add":null}`,
		`{"add":["bad user"]}`,
		`{"add":["bob","bob"]}`,
		`{"add":["bob"],"remove":[]}`,
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend,
		mustJSON(map[string]any{"add": []string{"bob", "carol"}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("add entries = %d %s", response.StatusCode, payload)
	}
	entries := decodeJSON(t, payload)
	if entries["added"] != float64(2) || entries["unchanged"] != float64(0) ||
		entries["entryCount"] != float64(2) {
		t.Fatalf("entries = %v", entries)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend,
		mustJSON(map[string]any{"add": []string{"bob", "dave"}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("add entries2 = %d %s", response.StatusCode, payload)
	}
	entries = decodeJSON(t, payload)
	if entries["added"] != float64(1) || entries["unchanged"] != float64(1) ||
		entries["entryCount"] != float64(3) {
		t.Fatalf("entries2 = %v", entries)
	}
	// Grant cap beats stored entries -> capability_scope. Create another with
	// smaller capability in a fresh environment later; here use cap 10 not hit.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", bobSend,
		mustJSON(map[string]any{"add": []string{"bob"}}))
	wantError(t, response, payload, 404, "not_found")

	// Seal transitions and idempotency; entries blocked after seal.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("seal = %d %s", response.StatusCode, payload)
	}
	sealed := decodeJSON(t, payload)
	if sealed["state"] != "sealed" || sealed["targetCount"] != float64(3) ||
		sealed["sealedAt"] == nil || sealed["entryCount"] != float64(3) {
		t.Fatalf("sealed = %v", sealed)
	}
	if _, present := sealed["groupId"]; present {
		t.Fatalf("explicit audience has groupId: %v", sealed)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["state"] != "sealed" {
		t.Fatalf("seal replay = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, []byte(`{"x":1}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend,
		mustJSON(map[string]any{"add": []string{"erin"}}))
	wantError(t, response, payload, 409, "invalid_state")

	// Send: explicit envelope/plaintext only; strict fields; replay/conflict.
	for _, mutate := range []func(map[string]any){
		func(p map[string]any) { p["contentProtection"] = "managed" },
		func(p map[string]any) { p["contentProtection"] = "e2ee" },
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
			envelopeFields("aud-send-key-1", mutate))
		wantError(t, response, payload, 400, "content_protection_unsupported")
	}
	for _, raw := range []string{
		`{"idempotencyKey":"aud-send-key-1","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `","recipients":["bob"]}`,
		`{"idempotencyKey":"aud-send-key-1","kind":"x","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `"}`,
		`{"idempotencyKey":"aud-send-key-1","contentProtection":"plaintext"}`,
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", bobSend,
		envelopeFields("aud-send-bob-key-1"))
	wantError(t, response, payload, 404, "not_found")
	sendBody := envelopeFields("aud-send-key-1")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend, sendBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("audience send = %d %s", response.StatusCode, payload)
	}
	sent := decodeJSON(t, payload)
	wantKeys(t, "audience send", sent, "message", "fanout", "idempotentReplay")
	fanout := sent["fanout"].(map[string]any)
	wantKeys(t, "audience fanout", fanout,
		"state", "audienceKind", "recipientLimit", "targetCount", "deliveredCount", "attempts")
	if fanout["audienceKind"] != "explicit" || fanout["targetCount"] != float64(3) ||
		fanout["state"] != "pending" || sent["message"].(map[string]any)["contentProtection"] != "plaintext" {
		t.Fatalf("audience send response = %s", payload)
	}
	if _, present := sent["message"].(map[string]any)["groupId"]; present {
		t.Fatalf("explicit audience message has groupId: %v", sent["message"])
	}
	messageID := sent["message"].(map[string]any)["id"].(string)
	// Replay 200 same message, conflict changed envelope/path.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend, sendBody)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["idempotentReplay"] != true ||
		decodeJSON(t, payload)["message"].(map[string]any)["id"] != messageID {
		t.Fatalf("audience replay = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
		envelopeFields("aud-send-key-1", func(p map[string]any) {
			p["notificationPath"] = "/messages"
		}))
	wantError(t, response, payload, 409, "idempotency_conflict")
	// Second distinct send fails because audience already sent.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
		envelopeFields("aud-send-key-2"))
	wantError(t, response, payload, 409, "invalid_state")
	// Sent audience cannot be deleted.
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	wantError(t, response, payload, 409, "invalid_state")
	// GET after send reports sent metadata.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("sent audience metadata = %d %s", response.StatusCode, payload)
	}
	sentMeta := decodeJSON(t, payload)
	if sentMeta["state"] != "sent" || sentMeta["messageId"] != messageID || sentMeta["sentAt"] == nil {
		t.Fatalf("sent audience metadata = %v", sentMeta)
	}
	// Outbox detail for sender shows explicit audience completed fanout after worker.
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID, e.signRead("alice", "outbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("audience outbox detail = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["fanout"].(map[string]any)["state"] != "complete" {
		t.Fatalf("audience fanout not complete = %s", payload)
	}
}

func TestAudienceCapsDeleteAndEmptySend(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":                  "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":           "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":            "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL":     "1000",
		"MESSAGE_MAX_OPEN_AUDIENCES_PER_PRINCIPAL": "2",
	})
	aliceSend := e.signSend("alice", 2)
	// Open audience cap.
	for i := 0; i < 2; i++ {
		response, payload := e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend, []byte(`{}`))
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("audience %d = %d %s", i, response.StatusCode, payload)
		}
	}
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend, []byte(`{}`))
	wantError(t, response, payload, 429, "audience_limit")
	// Existing clientKey still replays despite cap.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"cap-replay"}`))
	// Cap was hit before this key existed; use a fresh env to test replay-after-cap.
	_ = response
	_ = payload

	e2 := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":                  "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":           "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":            "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL":     "1000",
		"MESSAGE_MAX_OPEN_AUDIENCES_PER_PRINCIPAL": "1",
	})
	aliceSend2 := e2.signSend("alice", 2)
	response, payload = e2.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend2,
		[]byte(`{"clientKey":"cap-key"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("keyed audience = %d %s", response.StatusCode, payload)
	}
	response, payload = e2.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend2,
		[]byte(`{"clientKey":"cap-key"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("keyed replay at cap = %d %s", response.StatusCode, payload)
	}
	// Entry grant/runtime cap. Grant max 2; adding 3 rejects capability_scope.
	id := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e2.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+id+"/entries", aliceSend2,
		mustJSON(map[string]any{"add": []string{"bob", "carol"}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("entries cap = %d %s", response.StatusCode, payload)
	}
	response, payload = e2.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+id+"/entries", aliceSend2,
		mustJSON(map[string]any{"add": []string{"dave"}}))
	wantError(t, response, payload, 403, "capability_scope")
	// Seal with over-cap grant rejects capability_scope. Use env runtime cap.
	e3 := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":              "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":       "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "1000",
		"MESSAGE_MAX_GROUP_RECIPIENTS":         "1",
	})
	aliceSend3 := e3.signSend("alice", 2)
	response, payload = e3.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend3, []byte(`{}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("audience e3 = %d %s", response.StatusCode, payload)
	}
	e3ID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e3.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+e3ID+"/entries", aliceSend3,
		mustJSON(map[string]any{"add": []string{"bob", "carol"}}))
	wantError(t, response, payload, 409, "recipient_limit")

	// Delete collecting/sealed audience and verify forgotten afterwards.
	response, payload = e2.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+id, aliceSend2, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete collecting audience = %d %s", response.StatusCode, payload)
	}
	response, payload = e2.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+id, aliceSend2, nil)
	wantError(t, response, payload, 404, "not_found")

	// Empty sealed audience send returns no_recipients.
	e4 := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":              "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":       "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "1000",
	})
	aliceSend4 := e4.signSend("alice", 2)
	response, payload = e4.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend4, []byte(`{}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("empty audience = %d %s", response.StatusCode, payload)
	}
	emptyID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e4.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+emptyID+"/seal", aliceSend4, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("seal empty = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["targetCount"] != float64(0) {
		t.Fatalf("empty seal = %s", payload)
	}
	response, payload = e4.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+emptyID+"/messages", aliceSend4,
		envelopeFields("empty-audience-send-key"))
	wantError(t, response, payload, 400, "no_recipients")
	// Delete sealed empty audience works.
	response, payload = e4.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+emptyID, aliceSend4, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete sealed = %d %s", response.StatusCode, payload)
	}

	// Group audience metadata visible to its creator (group sends create hidden
	// group audiences). Shape has groupId/membershipVersion and no entryCount.
	aliceOwned := e4.signGroupManage("alice", "owned", 10)
	group := e4.createGroup(t, aliceOwned,
		groupPayload("audgroup", "room", "Aud Group", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupSend := e4.sendGroup(t, e4.signSend("alice", 10), group["id"].(string),
		envelopeFields("group-audience-send-key"))
	groupMessageID := groupSend["message"].(map[string]any)["id"].(string)
	job, err := e4.server.db.GetFanoutJob(context.Background(), groupMessageID)
	if err != nil || job == nil {
		t.Fatalf("group job = %+v, %v", job, err)
	}
	response, payload = e4.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+job.AudienceID, e4.signSend("alice", 10), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("group audience GET = %d %s", response.StatusCode, payload)
	}
	groupAudience := decodeJSON(t, payload)
	if groupAudience["kind"] != "group" || groupAudience["groupId"] != group["id"] ||
		groupAudience["membershipVersion"] != float64(1) || groupAudience["targetCount"] != float64(1) {
		t.Fatalf("group audience = %v", groupAudience)
	}
	if _, present := groupAudience["entryCount"]; present {
		t.Fatalf("group audience exposed entryCount: %v", groupAudience)
	}
}
