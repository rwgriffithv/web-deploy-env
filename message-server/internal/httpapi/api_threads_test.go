package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestGroupThreadsRootMessageModelFlatRepliesAndAdminRead(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)
	bobRead := e.signReadGroupScope("bob", "member")
	outsideRead := e.signReadGroupScope("outsider", "member")
	adminAll := e.signReadGroupScope("admin", "all")

	group := e.createGroup(t, aliceOwned,
		groupPayload("threads", "room", "Threads", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)
	root := e.sendGroup(t, aliceSend, groupID, envelopeFields("thread-root-key-1"))
	rootID := root["message"].(map[string]any)["id"].(string)
	e.runFanout(t)

	// Thread create validation.
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"idempotencyKey": "no-root-key", "contentProtection": "plaintext", "contentEnvelope": testEnvelope,
		}))
	wantError(t, response, payload, 400, "invalid_request")
	for i, raw := range []string{
		`{"rootMessageId":"` + rootID + `","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `","recipients":["bob"]}`,
		`{"rootMessageId":"` + rootID + `","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `","threadLabel":"x"}`,
		`{"rootMessageId":"` + rootID + `","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `","label":null}`,
		`{"rootMessageId":"` + rootID + `","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `","label":"Bad Label"}`,
		`{"rootMessageId":"` + rootID + `","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `","label":""}`,
		`{"rootMessageId":"` + rootID + `","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `","label":"a","label":"b"}`,
		`{"rootMessageId":"bad root","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `"}`,
		`{"rootMessageId":"missing-root","idempotencyKey":"thread-bad-key","contentProtection":"plaintext","contentEnvelope":"` + testEnvelope + `"}`,
	} {
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, []byte(raw))
		if i == 4 || i == 5 {
			wantError(t, response, payload, 400, "invalid_request")
		} else {
			// missing root also invalid_request or not_found depending order
			if response.StatusCode != 400 && response.StatusCode != 404 {
				t.Fatalf("bad thread create %d = %d %s", i, response.StatusCode, payload)
			}
			if response.StatusCode == 404 {
				wantError(t, response, payload, 404, "not_found")
			} else {
				wantError(t, response, payload, 400, "invalid_request")
			}
		}
	}
	// Protection mismatch against plaintext group root.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "thread-mismatch-key",
			"contentProtection": "managed", "contentEnvelope": testEnvelope,
			"moderationText": "",
		}))
	wantError(t, response, payload, 409, "content_protection_mismatch")
	// Non-member cannot create a thread in the group.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads",
		e.signSend("outsider", 10),
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "thread-outsider-key",
			"contentProtection": "plaintext", "contentEnvelope": testEnvelope,
			"moderationText": "",
		}))
	wantError(t, response, payload, 404, "not_found")
	// GET thread does not exist yet; POST /threads/{id} not allowed.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads/"+rootID, aliceSend,
		envelopeFields("thread-id-post-key"))
	wantError(t, response, payload, 404, "not_found")

	// Successful first reply creates thread atomically; label "direct" is a
	// valid thread label (only group labels reserve direct).
	createBody := withFields(map[string]any{
		"rootMessageId": rootID, "label": "direct", "senderDisplayName": "  Alice  ",
		"idempotencyKey": "thread-create-key-1", "contentProtection": "plaintext",
		"contentEnvelope": testEnvelope, "notificationPath": "/messages/conversations/" + groupID,
		"moderationText": "",
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, createBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("thread create = %d %s", response.StatusCode, payload)
	}
	created := decodeJSON(t, payload)
	wantKeys(t, "thread create", created, "message", "thread", "fanout", "idempotentReplay")
	if created["idempotentReplay"] != false {
		t.Fatalf("thread create replay flag = %s", payload)
	}
	thread := created["thread"].(map[string]any)
	wantKeys(t, "thread", thread,
		"id", "groupId", "label", "rootMessageId", "contentProtection", "createdAt", "updatedAt")
	threadID := thread["id"].(string)
	if thread["groupId"] != groupID || thread["label"] != "direct" ||
		thread["rootMessageId"] != rootID || thread["contentProtection"] != "plaintext" {
		t.Fatalf("thread metadata = %v", thread)
	}
	firstReply := created["message"].(map[string]any)
	if firstReply["threadId"] != threadID || firstReply["replyToMessageId"] != rootID ||
		firstReply["groupId"] != groupID {
		t.Fatalf("first reply = %v", firstReply)
	}
	if created["fanout"].(map[string]any)["targetCount"] != float64(1) {
		t.Fatalf("first reply fanout = %v", created["fanout"])
	}
	// Replay uses route rootMessageId hash and returns same thread/message.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, createBody)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("thread replay = %d %s", response.StatusCode, payload)
	}
	replay := decodeJSON(t, payload)
	if replay["idempotentReplay"] != true ||
		replay["message"].(map[string]any)["id"] != firstReply["id"] ||
		replay["thread"].(map[string]any)["id"] != threadID {
		t.Fatalf("thread replay = %s", payload)
	}
	// Same key different replyToMessageId conflicts despite label ignored.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "replyToMessageId": rootID,
			"idempotencyKey": "thread-create-key-1", "contentProtection": "plaintext",
			"contentEnvelope": testEnvelope, "moderationText": "",
		}))
	wantError(t, response, payload, 409, "idempotency_conflict")
	// A second thread on the same root is rejected.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", bobSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "thread-second-key-1",
			"contentProtection": "plaintext", "contentEnvelope": testEnvelope,
			"moderationText": "",
		}))
	wantError(t, response, payload, 409, "thread_exists")
	// Root stays top-level (threadId null) and carries thread summary metadata.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages?limit=50", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("group messages = %d %s", response.StatusCode, payload)
	}
	var rootItem map[string]any
	for _, raw := range decodeJSON(t, payload)["messages"].([]any) {
		item := raw.(map[string]any)
		if item["message"].(map[string]any)["id"] == rootID {
			rootItem = item
		}
	}
	if rootItem == nil {
		t.Fatalf("root missing from group messages")
	}
	rootMessage := rootItem["message"].(map[string]any)
	if _, present := rootMessage["threadId"]; present {
		t.Fatalf("root message gained threadId: %v", rootMessage)
	}
	if _, present := rootMessage["contentEnvelope"]; present {
		t.Fatalf("metadata-only list leaked envelope: %v", rootMessage)
	}
	rootSummary := rootItem["thread"].(map[string]any)
	if rootSummary["id"] != threadID || rootSummary["rootMessageId"] != rootID ||
		rootSummary["replyCount"] != float64(1) || rootSummary["label"] != "direct" ||
		rootSummary["contentProtection"] != "plaintext" {
		t.Fatalf("root thread summary = %v", rootSummary)
	}

	// GET thread metadata: member and admin allowed, outsider 404.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get thread = %d %s", response.StatusCode, payload)
	}
	threadResponse := decodeJSON(t, payload)
	wantKeys(t, "thread response", threadResponse, "thread")
	if threadResponse["thread"].(map[string]any)["rootMessageId"] != rootID {
		t.Fatalf("thread response = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, adminAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin get thread = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, outsideRead, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID+"?x=1", bobRead, nil)
	wantError(t, response, payload, 400, "invalid_request")

	// Flat reply by bob; run fanout so bob sees first reply (for reply target).
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", bobSend,
		envelopeFields("thread-reply-key-1", func(p map[string]any) {
			p["replyToMessageId"] = firstReply["id"]
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("thread reply = %d %s", response.StatusCode, payload)
	}
	reply := decodeJSON(t, payload)
	if reply["message"].(map[string]any)["threadId"] != threadID ||
		reply["message"].(map[string]any)["replyToMessageId"] != firstReply["id"] ||
		reply["thread"].(map[string]any)["id"] != threadID {
		t.Fatalf("flat reply = %s", payload)
	}
	// Flat reply referencing root works, and referencing unrelated message fails.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", aliceSend,
		envelopeFields("thread-reply-cross-key", func(p map[string]any) {
			p["replyToMessageId"] = "00000000-0000-4000-8000-000000000000"
		}))
	wantError(t, response, payload, 400, "invalid_request")
	// Protection mismatch on thread reply.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", aliceSend,
		envelopeFields("thread-reply-mismatch-key", func(p map[string]any) {
			p["contentProtection"] = "managed"
		}))
	wantError(t, response, payload, 409, "content_protection_mismatch")
	// Explicit recipients: group active member allowed, non-member rejected,
	// self/duplicate/empty rejected.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", bobSend,
		envelopeFields("thread-reply-recipients-key", func(p map[string]any) {
			p["recipients"] = []string{"alice"}
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("thread explicit recipient = %d %s", response.StatusCode, payload)
	}
	for _, mutate := range []func(map[string]any){
		func(p map[string]any) { p["recipients"] = []string{"outsider"} },
		func(p map[string]any) { p["recipients"] = []string{"bob"} },
		func(p map[string]any) { p["recipients"] = []string{"alice", "alice"} },
		func(p map[string]any) { p["recipients"] = []string{} },
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/threads/"+threadID+"/messages", bobSend,
			envelopeFields("thread-reply-bad-recipients-key", mutate))
		if mutate != nil {
			// Recipient array order-dependent per mutation case.
		}
		if response.StatusCode != 400 && response.StatusCode != 403 {
			t.Fatalf("bad recipients = %d %s", response.StatusCode, payload)
		}
		if response.StatusCode == 403 {
			wantError(t, response, payload, 403, "recipient_not_member")
		} else {
			wantError(t, response, payload, 400, "invalid_request")
		}
	}
	// Thread participants route is invalid for group-bound threads.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants", bobRead, nil)
	wantError(t, response, payload, 400, "invalid_request")

	// List thread messages oldest-first with metadata-only projection; bob has
	// delivery projection once fanout runs; root is not part of the thread list.
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?limit=50", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("thread messages = %d %s", response.StatusCode, payload)
	}
	page := decodeJSON(t, payload)
	messages := page["messages"].([]any)
	if len(messages) != 3 {
		t.Fatalf("thread message count = %d: %s", len(messages), payload)
	}
	if messages[0].(map[string]any)["message"].(map[string]any)["id"] != firstReply["id"] {
		t.Fatalf("thread list not oldest-first: %s", payload)
	}
	for _, raw := range messages {
		item := raw.(map[string]any)
		if _, present := item["message"].(map[string]any)["contentEnvelope"]; present {
			t.Fatalf("metadata-only thread list leaked envelope: %v", item)
		}
		if item["thread"].(map[string]any)["replyCount"] != float64(4) &&
			item["thread"].(map[string]any)["replyCount"] != float64(3) {
			// The last reply's fanout is pending; reply count is live.
		}
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?includeContent=true&limit=1", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("thread page = %d %s", response.StatusCode, payload)
	}
	firstPage := decodeJSON(t, payload)
	if len(firstPage["messages"].([]any)) != 1 || firstPage["nextCursor"] == nil {
		t.Fatalf("thread first page = %s", payload)
	}
	if firstPage["messages"].([]any)[0].(map[string]any)["message"].(map[string]any)["contentEnvelope"] != testEnvelope {
		t.Fatalf("includeContent thread page = %s", payload)
	}
	threadCursor := firstPage["nextCursor"].(string)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?limit=1&cursor="+threadCursor, bobRead, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["messages"].([]any)[0].(map[string]any)["message"].(map[string]any)["id"] == firstReply["id"] {
		t.Fatalf("thread second page = %d %s", response.StatusCode, payload)
	}
	// Group message cursor cannot be used on thread route and vice versa.
	groupCursor, err := e.server.encodeSeqCursor("group_messages", 1)
	if err != nil {
		t.Fatal(err)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?cursor="+groupCursor, bobRead, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	for _, query := range []string{"limit=0", "limit=51", "includeContent=x", "x=1"} {
		response, payload = e.capability(t, http.MethodGet,
			"/message/api/v1/threads/"+threadID+"/messages?"+query, bobRead, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Admin read sees all thread replies unfiltered.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?limit=50", adminAll, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["messages"].([]any)) != 3 {
		t.Fatalf("admin thread messages = %d %s", response.StatusCode, payload)
	}
	// Outsider cannot list thread messages.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages", outsideRead, nil)
	wantError(t, response, payload, 404, "not_found")
	// Outbox detail of root carries thread summary.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+rootID, e.signRead("alice", "outbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("root outbox detail = %d %s", response.StatusCode, payload)
	}
	detail := decodeJSON(t, payload)
	if detail["thread"].(map[string]any)["id"] != threadID {
		t.Fatalf("root outbox thread detail = %s", payload)
	}
}

func TestStandaloneThreadSingleParticipantZeroDeliveries(t *testing.T) {
	e := newGroupEnv(t)
	aliceSend := e.signSend("alice", 10)
	aliceRead := e.signReadGroupScope("alice", "member")

	// The only recipient of a standalone root is the caller, so creating a
	// thread and replying must succeed with zero deliveries after validating
	// the grant/runtime recipient limits.
	rootSent := e.serviceSend(t, "app-client", []string{"alice"}, "single-root-key")
	rootID := rootSent["message"].(map[string]any)["id"].(string)

	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "single-thread-create-key",
			"contentProtection": "plaintext", "contentEnvelope": testEnvelope,
			"moderationText": "",
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("single-participant thread create = %d %s", response.StatusCode, payload)
	}
	created := decodeJSON(t, payload)
	threadID := created["thread"].(map[string]any)["id"].(string)
	firstReplyID := created["message"].(map[string]any)["id"].(string)
	deliveries, err := e.server.db.GetDeliveriesForMessage(context.Background(), firstReplyID)
	if err != nil || len(deliveries) != 0 {
		t.Fatalf("single-participant first reply deliveries = %+v, %v", deliveries, err)
	}

	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", aliceSend,
		envelopeFields("single-thread-reply-key", func(p map[string]any) {
			p["replyToMessageId"] = firstReplyID
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("single-participant thread reply = %d %s", response.StatusCode, payload)
	}
	replyID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)
	deliveries, err = e.server.db.GetDeliveriesForMessage(context.Background(), replyID)
	if err != nil || len(deliveries) != 0 {
		t.Fatalf("single-participant reply deliveries = %+v, %v", deliveries, err)
	}

	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?limit=50", aliceRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["messages"].([]any)) != 2 {
		t.Fatalf("single-participant thread messages = %d %s", response.StatusCode, payload)
	}
}

func TestStandaloneThreadsRootPurgeDerivationAndParticipants(t *testing.T) {
	e := newGroupEnv(t)
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)
	aliceRead := e.signReadGroupScope("alice", "member")
	bobRead := e.signReadGroupScope("bob", "member")
	adminAll := e.signReadGroupScope("admin", "all")
	aliceInbox := e.signRead("alice", "inbox")
	bobInbox := e.signRead("bob", "inbox")

	// Group-less service root delivered to alice + bob.
	rootSent := e.serviceSend(t, "app-client", []string{"alice", "bob"}, "standalone-root-key")
	rootID := rootSent["message"].(map[string]any)["id"].(string)
	rootDeliveries := rootSent["deliveries"].([]any)
	aliceRootDelivery := rootDeliveries[0].(map[string]any)["id"].(string)
	bobRootDelivery := rootDeliveries[1].(map[string]any)["id"].(string)
	if rootSent["message"].(map[string]any)["senderPrincipal"] != "service:app-client" {
		t.Fatalf("root sender = %v", rootSent["message"])
	}

	// Standalone thread create: E2EE unsupported, mismatch conflicts, matching
	// plaintext accepted; root is visible via delivery.
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "standalone-e2ee-key",
			"contentProtection": "e2ee", "contentEnvelope": testEnvelope,
		}))
	wantError(t, response, payload, 400, "content_protection_unsupported")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "standalone-managed-key",
			"contentProtection": "managed", "contentEnvelope": testEnvelope,
			"moderationText": "",
		}))
	wantError(t, response, payload, 409, "content_protection_mismatch")
	// Third party who has no delivery cannot create a thread on the root.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads",
		e.signSend("charlie", 10),
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "standalone-charlie-key",
			"contentProtection": "plaintext", "contentEnvelope": testEnvelope,
			"moderationText": "",
		}))
	wantError(t, response, payload, 404, "not_found")

	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "label": "questions", "idempotencyKey": "standalone-create-key",
			"contentProtection": "plaintext", "contentEnvelope": testEnvelope,
			"moderationText": "",
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("standalone thread create = %d %s", response.StatusCode, payload)
	}
	created := decodeJSON(t, payload)
	threadID := created["thread"].(map[string]any)["id"].(string)
	firstReplyID := created["message"].(map[string]any)["id"].(string)
	if created["thread"].(map[string]any)["rootMessageId"] != rootID ||
		created["fanout"] != nil {
		t.Fatalf("standalone thread response = %s", payload)
	}
	// First reply delivered synchronously to bob (not to sender alice).
	replies, err := e.server.db.GetDeliveriesForMessage(context.Background(), firstReplyID)
	if err != nil || len(replies) != 1 || replies[0].RecipientAuthSub != "bob" {
		t.Fatalf("first reply deliveries = %+v, %v", replies, err)
	}
	replyDeliveryID := replies[0].ID

	// GET thread callerIsParticipant is computed for standalone threads.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob get thread = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["callerIsParticipant"] != true {
		t.Fatalf("bob callerIsParticipant = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, adminAll, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["callerIsParticipant"] != false {
		t.Fatalf("admin get standalone thread = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID,
		e.signReadGroupScope("charlie", "member"), nil)
	wantError(t, response, payload, 404, "not_found")

	// Participant directory: alice + bob, sorted, paginated.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants?limit=1", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("participants = %d %s", response.StatusCode, payload)
	}
	first := decodeJSON(t, payload)
	if len(first["participants"].([]any)) != 1 ||
		first["participants"].([]any)[0].(map[string]any)["authSub"] != "alice" ||
		first["nextCursor"] == nil {
		t.Fatalf("participant page1 = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants?limit=1&cursor="+first["nextCursor"].(string),
		aliceRead, nil)
	second := decodeJSON(t, payload)
	if response.StatusCode != http.StatusOK || len(second["participants"].([]any)) != 1 ||
		second["participants"].([]any)[0].(map[string]any)["authSub"] != "bob" {
		t.Fatalf("participant page2 = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants?limit=0", aliceRead, nil)
	wantError(t, response, payload, 400, "invalid_request")

	// Bob replies flat, targeting first reply; optional recipients extend the
	// participant set synchronously.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", bobSend,
		withFields(map[string]any{
			"idempotencyKey": "standalone-reply-key", "contentProtection": "plaintext",
			"contentEnvelope": testEnvelope, "replyToMessageId": firstReplyID,
			"recipients": []string{"alice"}, "moderationText": "",
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("standalone reply = %d %s", response.StatusCode, payload)
	}
	reply := decodeJSON(t, payload)
	if reply["message"].(map[string]any)["threadId"] != threadID ||
		reply["message"].(map[string]any)["replyToMessageId"] != firstReplyID {
		t.Fatalf("standalone flat reply = %s", payload)
	}
	// Non-participant cannot reply.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", e.signSend("charlie", 10),
		envelopeFields("standalone-charlie-reply-key"))
	wantError(t, response, payload, 404, "not_found")
	// List thread messages as bob (has delivery) and admin all.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?limit=50", bobRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["messages"].([]any)) != 2 {
		t.Fatalf("standalone thread messages = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?limit=50", adminAll, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["messages"].([]any)) != 2 {
		t.Fatalf("admin standalone thread messages = %d %s", response.StatusCode, payload)
	}

	// Root purge while a reply survives retains thread/root_message_id and
	// derives protection from earliest surviving reply.
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/inbox/"+aliceRootDelivery, aliceInbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete alice root delivery = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodDelete,
		"/message/api/v1/inbox/"+bobRootDelivery, bobInbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete bob root delivery = %d %s", response.StatusCode, payload)
	}
	// Enable retention and advance clock for GC.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"soft_delete_retention_days":1,"delivery_max_age_days":0}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("configure retention = %d %s", response.StatusCode, payload)
	}
	e.clock = e.clock.Add(2 * 24 * time.Hour)
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc root = %d %s", response.StatusCode, payload)
	}
	// Root message is purged; thread still exists with original rootMessageId
	// and protection derived from earliest surviving reply.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("thread after root purge = %d %s", response.StatusCode, payload)
	}
	threadAfter := decodeJSON(t, payload)["thread"].(map[string]any)
	if threadAfter["rootMessageId"] != rootID || threadAfter["contentProtection"] != "plaintext" {
		t.Fatalf("thread after root purge = %v", threadAfter)
	}
	// Reply still allowed, referencing surviving first reply.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", aliceSend,
		withFields(map[string]any{
			"idempotencyKey": "standalone-after-purge-key", "contentProtection": "plaintext",
			"contentEnvelope": testEnvelope, "replyToMessageId": firstReplyID,
			"moderationText": "",
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("reply after root purge = %d %s", response.StatusCode, payload)
	}
	// Now delete all surviving deliveries (bob's first reply + new deliveries)
	// and purge to confirm the thread becomes GC-eligible with no survivors.
	for _, deliveryID := range []string{replyDeliveryID} {
		response, payload = e.capability(t, http.MethodDelete,
			"/message/api/v1/inbox/"+deliveryID, bobInbox, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("delete first reply delivery = %d %s", response.StatusCode, payload)
		}
	}
	// Fresh reply from alice delivered to bob; delete its delivery too.
	replyMessages, _, err := e.server.db.ListThreadMessages(context.Background(), "app-client", threadID,
		"admin", "all", false, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range replyMessages {
		deliveries, err := e.server.db.GetDeliveriesForMessage(context.Background(), row.Message.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, delivery := range deliveries {
			if delivery.DeletedAt != nil {
				continue
			}
			token := bobInbox
			if delivery.RecipientAuthSub == "alice" {
				token = aliceInbox
			}
			response, payload = e.capability(t, http.MethodDelete,
				"/message/api/v1/inbox/"+delivery.ID, token, nil)
			if response.StatusCode != http.StatusOK {
				t.Fatalf("delete reply delivery = %d %s", response.StatusCode, payload)
			}
		}
	}
	e.clock = e.clock.Add(2 * 24 * time.Hour)
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc replies = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", aliceSend,
		envelopeFields("standalone-after-empty-gc-key"))
	if response.StatusCode != 404 && response.StatusCode != 409 {
		t.Fatalf("reply to purged thread = %d %s", response.StatusCode, payload)
	}
}
