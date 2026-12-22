package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"
)

func TestAudienceLifecycleAPIAndCreatorOnlyAuthorization(t *testing.T) {
	e := newGroupEnv(t)
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)

	// Capability-only route; service token is rejected.
	response, payload := e.service(t, http.MethodPost, "/message/api/v1/audiences", []byte(`{}`))
	wantError(t, response, payload, 401, "capability_required")

	clientKey := "broadcast:11111111-1111-4111-8111-111111111111"
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"`+clientKey+`"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create audience = %d %s", response.StatusCode, payload)
	}
	created := decodeJSON(t, payload)
	wantKeys(t, "createAudience", created, "audience", "created")
	if created["created"] != true {
		t.Fatalf("created = %v", created["created"])
	}
	audience := created["audience"].(map[string]any)
	wantKeys(t, "collectingAudience", audience,
		"id", "kind", "state", "entryCount", "createdAt")
	if audience["kind"] != "explicit" || audience["state"] != "collecting" ||
		audience["entryCount"] != float64(0) {
		t.Fatalf("collecting audience = %v", audience)
	}
	audienceID := audience["id"].(string)

	// Create-or-get returns the existing row without charging the cap twice.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"`+clientKey+`"}`))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["created"] != false ||
		decodeJSON(t, payload)["audience"].(map[string]any)["id"] != audienceID {
		t.Fatalf("create-or-get = %d %s", response.StatusCode, payload)
	}

	// A non-owner in the same source app receives the same 404 on every route
	// as a missing audience, with no mutation or state disclosure.
	nonOwnerEntries := []byte(`{"add":["erin"]}`)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, bobSend, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", bobSend, nonOwnerEntries)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", bobSend, nil)
	wantError(t, response, payload, 404, "not_found")
	nonOwnerSendBody := []byte(`{"kind":"announcement","subject":"Intrusion","body":"Body","idempotencyKey":"audience-intrusion-key-1","forwardToEmail":false}`)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", bobSend, nonOwnerSendBody)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+audienceID, bobSend, nil)
	wantError(t, response, payload, 404, "not_found")

	// The owner adds entries; the non-owner attempts above did not mutate them.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend,
		[]byte(`{"add":["bob","bob","carol"]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("alice add entries = %d %s", response.StatusCode, payload)
	}
	entries := decodeJSON(t, payload)
	wantKeys(t, "entries", entries, "added", "unchanged", "entryCount")
	if entries["added"] != float64(2) || entries["unchanged"] != float64(1) ||
		entries["entryCount"] != float64(2) {
		t.Fatalf("entries = %v", entries)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend,
		[]byte(`{"add":["bob","dave"]}`))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["added"] != float64(1) ||
		decodeJSON(t, payload)["unchanged"] != float64(1) ||
		decodeJSON(t, payload)["entryCount"] != float64(3) {
		t.Fatalf("second entries = %d %s", response.StatusCode, payload)
	}

	// Get metadata for collecting explicit (message_send capability, read bucket).
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get collecting = %d %s", response.StatusCode, payload)
	}
	collected := decodeJSON(t, payload)
	wantKeys(t, "collectingGet", collected, "id", "kind", "state", "entryCount", "createdAt")
	if collected["entryCount"] != float64(3) {
		t.Fatalf("collecting get = %v", collected)
	}
	// Read capabilities are never accepted on audience routes.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, e.signRead("alice", "none"), nil)
	wantError(t, response, payload, 401, "invalid_capability")

	// Seal is idempotent and returns stored metadata; a non-owner still gets
	// not_found without a state disclosure.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", bobSend, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("seal = %d %s", response.StatusCode, payload)
	}
	sealed := decodeJSON(t, payload)
	wantKeys(t, "sealedAudience", sealed, "id", "kind", "state", "entryCount", "targetCount",
		"createdAt", "sealedAt")
	if sealed["state"] != "sealed" || sealed["targetCount"] != float64(3) {
		t.Fatalf("sealed = %v", sealed)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, []byte(`{}`))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["targetCount"] != float64(3) {
		t.Fatalf("seal replay = %d %s", response.StatusCode, payload)
	}
	// Seal rejects unknown fields strictly.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, []byte(`{"x":null}`))
	wantError(t, response, payload, 400, "invalid_json_body")

	// Forbidden audience-message fields are rejected on presence for null/[]/""/value.
	for _, raw := range []string{
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"aud-msg-bad-1","groupId":null}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"aud-msg-bad-2","groupId":""}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"aud-msg-bad-3","threadId":[]}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"aud-msg-bad-4","replyToMessageId":null}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"aud-msg-bad-5","recipients":[]}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"aud-msg-bad-6","sourceApp":"x"}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"aud-msg-bad-7","label":null}`,
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}

	sendBody := []byte(`{"kind":"announcement","subject":"Audience broadcast","body":"Body","idempotencyKey":"audience-send-key-1","forwardToEmail":false}`)
	// A non-owner cannot send, even with the owner's idempotency key; it
	// receives not_found instead of replay or state data.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", bobSend, sendBody)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend, sendBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("audience send = %d %s", response.StatusCode, payload)
	}
	sent := decodeJSON(t, payload)
	wantKeys(t, "audienceConversation", sent, "message", "fanout", "idempotentReplay")
	fanout := sent["fanout"].(map[string]any)
	wantKeys(t, "explicitFanout", fanout, "state", "audienceKind", "recipientLimit",
		"targetCount", "deliveredCount", "attempts")
	if fanout["audienceKind"] != "explicit" || fanout["targetCount"] != float64(3) ||
		fanout["recipientLimit"] != float64(10) {
		t.Fatalf("explicit fanout = %v", fanout)
	}
	messageID := sent["message"].(map[string]any)["id"].(string)

	// Same key replay by the same sender returns stored response even though
	// the audience is sent.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend, sendBody)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["idempotentReplay"] != true ||
		decodeJSON(t, payload)["message"].(map[string]any)["id"] != messageID {
		t.Fatalf("audience replay = %d %s", response.StatusCode, payload)
	}
	// Different key against sent -> invalid_state; changed hash same key -> conflict.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
		[]byte(`{"kind":"announcement","subject":"Audience broadcast","body":"Body","idempotencyKey":"audience-send-key-2","forwardToEmail":false}`))
	wantError(t, response, payload, 409, "invalid_state")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
		[]byte(`{"kind":"announcement","subject":"Audience broadcast","body":"Changed","idempotencyKey":"audience-send-key-1","forwardToEmail":false}`))
	wantError(t, response, payload, 409, "idempotency_conflict")

	// GET sent joins messageId from the unique job.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get sent = %d %s", response.StatusCode, payload)
	}
	sentMeta := decodeJSON(t, payload)
	wantKeys(t, "sentAudience", sentMeta, "id", "kind", "state", "entryCount", "targetCount",
		"createdAt", "sealedAt", "sentAt", "messageId")
	if sentMeta["state"] != "sent" || sentMeta["messageId"] != messageID {
		t.Fatalf("sent audience = %v", sentMeta)
	}

	// Delete sent is invalid_state for the owner; non-owner gets not_found for
	// sent/collecting, missing is not_found, other app gets not_found.
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	wantError(t, response, payload, 409, "invalid_state")
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+audienceID, bobSend, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, bobSend, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", bobSend, nonOwnerEntries)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", bobSend, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/missing", aliceSend, nil)
	wantError(t, response, payload, 404, "not_found")
	otherRead := e.signSendForApp("alice", "other-client", 10)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, otherRead, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", e.signSendForApp("alice", "other-client", 10),
		[]byte(`{"add":["erin"]}`))
	wantError(t, response, payload, 404, "not_found")
}

func TestAudienceOwnerScopedClientKeysAndCapsHTTP(t *testing.T) {
	e := newGroupEnv(t)
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)
	response, payload := e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_open_audiences_per_principal":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings cap = %d %s", response.StatusCode, payload)
	}
	sharedKey := `{"clientKey":"shared-owner-key"}`

	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(sharedKey))
	if response.StatusCode != http.StatusCreated || decodeJSON(t, payload)["created"] != true {
		t.Fatalf("alice shared-key create = %d %s", response.StatusCode, payload)
	}
	aliceID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)

	// Same key for a different creator is a separate audience and charges that
	// creator's own open cap.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", bobSend,
		[]byte(sharedKey))
	if response.StatusCode != http.StatusCreated || decodeJSON(t, payload)["created"] != true {
		t.Fatalf("bob shared-key create = %d %s", response.StatusCode, payload)
	}
	bobID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	if bobID == aliceID {
		t.Fatalf("shared clientKey returned same audience %s for both owners", aliceID)
	}

	for name, send := range map[string]string{"alice": aliceSend, "bob": bobSend} {
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", send,
			[]byte(sharedKey))
		if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["created"] != false {
			t.Fatalf("%s shared-key replay = %d %s", name, response.StatusCode, payload)
		}
		gotID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
		wantID := aliceID
		if name == "bob" {
			wantID = bobID
		}
		if gotID != wantID {
			t.Fatalf("%s replay id = %s, want %s", name, gotID, wantID)
		}
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", send,
			[]byte(`{"clientKey":"other-owner-key-`+name+`"}`))
		wantError(t, response, payload, 429, "audience_limit")
	}

	// Creating the same key in another source app is also a separate audience.
	otherAppSend := e.signSendForApp("alice", "other-client", 10)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", otherAppSend,
		[]byte(sharedKey))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("other source app shared-key create = %d %s", response.StatusCode, payload)
	}
}

func (e *env) signSendForApp(subject, app string, maxRecipients int) string {
	return e.auth.Sign("message_send", map[string]any{"max_recipients": maxRecipients}, func(c *authkitjwt.Claims) {
		c.Subject = "user:" + subject
		c.ClientID = app
	})
}

func TestAudienceSealEnforcesEntryCaps(t *testing.T) {
	e := newGroupEnv(t)
	aliceSend := e.signSend("alice", 10)
	tightGrant := e.signSend("alice", 1)

	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"seal-cap-audience"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create audience = %d %s", response.StatusCode, payload)
	}
	audienceID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend,
		[]byte(`{"add":["bob","carol"]}`))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["entryCount"] != float64(2) {
		t.Fatalf("add entries = %d %s", response.StatusCode, payload)
	}

	// Collecting audience over current grant/runtime cap cannot seal and stays
	// collecting without target metadata.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", tightGrant, nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get after grant seal failure = %d %s", response.StatusCode, payload)
	}
	meta := decodeJSON(t, payload)
	wantKeys(t, "collectingAudienceAfterFailedSeal", meta, "id", "kind", "state", "entryCount", "createdAt")
	if meta["state"] != "collecting" || meta["entryCount"] != float64(2) {
		t.Fatalf("collecting after failed seal = %v", meta)
	}

	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_group_recipients":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings max_group_recipients=1 = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, nil)
	wantError(t, response, payload, 409, "recipient_limit")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get after runtime seal failure = %d %s", response.StatusCode, payload)
	}
	meta = decodeJSON(t, payload)
	if meta["state"] != "collecting" || meta["entryCount"] != float64(2) {
		t.Fatalf("collecting after runtime seal failure = %v", meta)
	}

	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_group_recipients":100000}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("restore max_group_recipients = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["targetCount"] != float64(2) ||
		decodeJSON(t, payload)["state"] != "sealed" {
		t.Fatalf("seal under caps = %d %s", response.StatusCode, payload)
	}
	// Sealed replay is idempotent and returns stored metadata even under a
	// smaller grant.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", tightGrant, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["targetCount"] != float64(2) ||
		decodeJSON(t, payload)["state"] != "sealed" {
		t.Fatalf("seal tight replay = %d %s", response.StatusCode, payload)
	}
}

func TestAudienceZeroCreateSealCapsAndValidation(t *testing.T) {
	e := newGroupEnv(t)
	aliceSend := e.signSend("alice", 10)

	// Strict create validation: clientKey must be a visible string when present.
	for _, raw := range []string{
		`{"clientKey":null}`,
		`{"clientKey":""}`,
		`{"clientKey":"   "}`,
		`{"clientKey":123}`,
		`{"clientKey":["x"]}`,
		`{"clientKey":""}`,
	} {
		response, payload := e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"k","extra":1}`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend, []byte(`{}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create zero audience = %d %s", response.StatusCode, payload)
	}
	zeroID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)

	// Send while collecting is invalid_state before content budget checks.
	sendBody := []byte(`{"kind":"announcement","subject":"S","body":"B","idempotencyKey":"aud-collecting-send","forwardToEmail":false}`)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+zeroID+"/messages", aliceSend, sendBody)
	wantError(t, response, payload, 409, "invalid_state")

	// Entry validation.
	for _, raw := range []string{
		`{}`, `{"add":null}`, `{"add":[]}`, `{"add":[""]}`, `{"add":["bad sub"]}`, `{"add":[7]}`,
		`{"add":["a"],"x":1}`,
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/audiences/"+zeroID+"/entries", aliceSend, []byte(raw))
		if raw == `{"add":["a"],"x":1}` {
			wantError(t, response, payload, 400, "invalid_json_body")
		} else {
			wantError(t, response, payload, 400, "invalid_request")
		}
	}
	// Seal empty explicit audience allows target 0; send returns no_recipients
	// and stays sealed until deleted.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+zeroID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["targetCount"] != float64(0) {
		t.Fatalf("seal zero = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+zeroID+"/messages", aliceSend, sendBody)
	wantError(t, response, payload, 400, "no_recipients")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/audiences/"+zeroID,
		aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get zero audience = %d %s", response.StatusCode, payload)
	}
	meta := decodeJSON(t, payload)
	if meta["state"] != "sealed" || meta["targetCount"] != float64(0) {
		t.Fatalf("zero audience after no_recipients = %v", meta)
	}
	if _, present := meta["messageId"]; present {
		t.Fatalf("zero send bound messageId: %v", meta)
	}
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+zeroID, aliceSend, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["success"] != true {
		t.Fatalf("delete zero = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+zeroID, aliceSend, nil)
	wantError(t, response, payload, 404, "not_found")

	// Open-audience cap returns 429 audience_limit; clientKey lookup precedes cap.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_open_audiences_per_principal":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings cap = %d %s", response.StatusCode, payload)
	}
	createdID := ""
	for i := 0; i < 2; i++ {
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
			[]byte(`{"clientKey":"cap-key"}`))
		if i == 0 {
			if response.StatusCode != http.StatusCreated {
				t.Fatalf("cap first = %d %s", response.StatusCode, payload)
			}
			createdID = decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
		} else if response.StatusCode != http.StatusOK ||
			decodeJSON(t, payload)["audience"].(map[string]any)["id"] != createdID {
			t.Fatalf("cap clientKey lookup = %d %s", response.StatusCode, payload)
		}
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"other-cap-key"}`))
	wantError(t, response, payload, 429, "audience_limit")
	// Settings update to 4 permits creation again; 5th fails.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_open_audiences_per_principal":2}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings cap2 = %d %s", response.StatusCode, payload)
	}
	secondID := ""
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"second-cap-key"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("second under cap2 = %d %s", response.StatusCode, payload)
	}
	secondID = decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"third-cap-key"}`))
	wantError(t, response, payload, 429, "audience_limit")
	// Deleting one draft releases a slot.
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+secondID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete draft = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"third-cap-key"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("post-delete create = %d %s", response.StatusCode, payload)
	}
	_ = createdID
}

func TestGroupAudienceGETShapeAndPresenceStrictRoutes(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	group := e.createGroup(t, aliceOwned, "audience-shape", "room", "members", "members", 10)["group"].(map[string]any)
	groupID := group["id"].(string)
	e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"})
	aliceSend := e.signSend("alice", 10)
	response, payload := e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend, messagePayload("group-aud-shape-key"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group send = %d %s", response.StatusCode, payload)
	}
	messageID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)
	job, err := e.server.db.GetFanoutJob(context.Background(), messageID)
	if err != nil || job == nil {
		t.Fatalf("get job = %+v %v", job, err)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+job.AudienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("group audience get = %d %s", response.StatusCode, payload)
	}
	meta := decodeJSON(t, payload)
	wantKeys(t, "groupAudienceGet", meta, "id", "kind", "state", "groupId", "membershipVersion",
		"targetCount", "createdAt", "sealedAt", "sentAt", "messageId")
	if meta["kind"] != "group" || meta["state"] != "sent" || meta["groupId"] != groupID ||
		meta["membershipVersion"] != float64(2) || meta["targetCount"] != float64(2) ||
		meta["messageId"] != messageID {
		t.Fatalf("group audience meta = %v", meta)
	}
	// Group audience creator is the sender auth sub; another sender gets 404.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+job.AudienceID, e.signSend("bob", 10), nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/audiences/"+job.AudienceID, e.signSend("bob", 10), nil)
	wantError(t, response, payload, 404, "not_found")
	if _, present := meta["entryCount"]; present {
		t.Fatalf("group audience exposed entryCount: %v", meta)
	}

	// Presence-strict route negatives.
	for _, raw := range []string{
		`{"recipients":[],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-neg-1"}`,
		`{"recipients":null,"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-neg-2"}`,
		`{"recipients":"","kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-neg-3"}`,
		`{"recipients":["bob"],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-neg-4"}`,
		`{"threadLabel":null,"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-neg-5"}`,
		`{"sourceApp":null,"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-neg-6"}`,
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/groups/"+groupID+"/messages", aliceSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Standalone thread with neither root nor recipients is invalid; null/empty
	// recipients are rejected; supplied recipients stay synchronous without fanout.
	for _, raw := range []string{
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-neg-1"}`,
		`{"recipients":null,"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-neg-2"}`,
		`{"recipients":[],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-neg-3"}`,
		`{"rootMessageId":null,"recipients":["bob"],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-neg-4"}`,
		`{"sourceApp":"x","recipients":["bob"],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-neg-5"}`,
	} {
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	threadBody := messagePayload("standalone-sync-thread-key", func(p map[string]any) {
		p["recipients"] = []string{"bob"}
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, threadBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("sync standalone thread = %d %s", response.StatusCode, payload)
	}
	res := decodeJSON(t, payload)
	wantKeys(t, "syncThread", res, "message", "thread", "idempotentReplay")
	if _, present := res["fanout"]; present {
		t.Fatalf("sync standalone thread has fanout: %v", res)
	}
	threadID := res["thread"].(map[string]any)["id"].(string)
	// Thread route rejects null replyToMessageId/sourceApp/recipients null.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", aliceSend,
		[]byte(`{"replyToMessageId":null,"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-reply-neg-1"}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", aliceSend,
		[]byte(`{"recipients":null,"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-reply-neg-2"}`))
	wantError(t, response, payload, 400, "invalid_request")

	// Group-thread supplied subset is synchronous, no fanout, no roster change,
	// and the next omitted reply still targets the full group snapshot.
	e.runFanout(t)
	rootThreadBody := messagePayload("group-thread-root-key", func(p map[string]any) {
		p["rootMessageId"] = messageID
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads",
		e.signSend("bob", 10), rootThreadBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group thread root = %d %s", response.StatusCode, payload)
	}
	threadRes := decodeJSON(t, payload)
	groupThreadID := threadRes["thread"].(map[string]any)["id"].(string)
	subsetBody := messagePayload("group-thread-subset-key", func(p map[string]any) {
		p["recipients"] = []string{"carol"}
	})
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+groupThreadID+"/messages", e.signSend("bob", 10), subsetBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group-thread subset = %d %s", response.StatusCode, payload)
	}
	subsetRes := decodeJSON(t, payload)
	if _, present := subsetRes["fanout"]; present {
		t.Fatalf("group-thread subset has fanout: %v", subsetRes)
	}
	// Omitted reply is async snapshot with fanout present and target 2
	// (group members alice/carol, sender bob excluded).
	e.clock = e.clock.Add(time.Second)
	omittedBody := messagePayload("group-thread-omitted-key")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+groupThreadID+"/messages", e.signSend("bob", 10), omittedBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group-thread omitted reply = %d %s", response.StatusCode, payload)
	}
	omittedRes := decodeJSON(t, payload)
	fanout := omittedRes["fanout"].(map[string]any)
	if fanout["audienceKind"] != "group" || fanout["targetCount"] != float64(2) {
		t.Fatalf("group-thread omitted fanout = %v", fanout)
	}
	// Participants endpoint on group-bound thread is invalid_request; standalone works.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+groupThreadID+"/participants", e.signReadGroupScope("bob", "member"), nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants", e.signReadGroupScope("bob", "member"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("standalone participants = %d %s", response.StatusCode, payload)
	}
	standaloneParticipants := decodeJSON(t, payload)["participants"].([]any)
	if len(standaloneParticipants) != 2 {
		t.Fatalf("standalone participants = %s", payload)
	}
}

func TestAudienceRateLimitBuckets(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "10",
		"MESSAGE_RATE_LIMIT_READ":              "10",
	})
	aliceSend := e.signSend("alice", 10)
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"rl-aud-1"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("first create = %d %s", response.StatusCode, payload)
	}
	audienceID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"rl-aud-2"}`))
	wantError(t, response, payload, 429, "rate_limited")
	// GET uses read bucket, unaffected by group-send exhaustion.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get after send bucket = %d %s", response.StatusCode, payload)
	}
}
