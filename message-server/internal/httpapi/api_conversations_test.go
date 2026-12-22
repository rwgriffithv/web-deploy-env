package httpapi

import (
	"net/http"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	cursorcodec "github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
)

func TestGroupMessageSendReplayBudgetPolicyAndValidation(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceAll := e.signGroupManage("alice", "all", 1_000_000)
	group := e.createGroup(t, aliceOwned, "room", "room", "members", "members", 10)["group"].(map[string]any)
	groupID := group["id"].(string)
	e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"})

	aliceSend := e.signSend("alice", 2)
	body := messagePayload("group-message-key-1", func(p map[string]any) {
		p["threadLabel"] = "general"
		p["forwardToEmail"] = false
	})
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", aliceSend, body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group message = %d %s", response.StatusCode, payload)
	}
	if strings.Contains(string(payload), "deliveries") || strings.Contains(string(payload), "emailJobs") {
		t.Fatalf("conversation response leaked deliveries: %s", payload)
	}
	created := decodeJSON(t, payload)
	wantKeys(t, "conversation", created, "message", "thread", "fanout", "idempotentReplay")
	if created["idempotentReplay"] != false {
		t.Fatalf("idempotentReplay = %v", created["idempotentReplay"])
	}
	message := created["message"].(map[string]any)
	messageID := message["id"].(string)
	if message["groupId"] != groupID || message["threadId"] == nil ||
		message["senderAuthSub"] != "alice" || message["sourceApp"] != "app-client" {
		t.Fatalf("group message = %v", message)
	}
	if _, present := message["replyToMessageId"]; present {
		t.Fatalf("top-level group message has replyToMessageId: %v", message)
	}
	if _, present := message["deliveries"]; present {
		t.Fatalf("message has deliveries: %v", message)
	}
	thread := created["thread"].(map[string]any)
	wantKeys(t, "thread", thread, "id", "groupId", "label", "rootMessageId", "createdAt", "updatedAt")
	if thread["groupId"] != groupID || thread["label"] != "general" || thread["rootMessageId"] != messageID {
		t.Fatalf("group thread = %v", thread)
	}
	fanout := created["fanout"].(map[string]any)
	wantKeys(t, "fanout", fanout, "state", "audienceKind", "groupId", "membershipVersion",
		"recipientLimit", "targetCount", "deliveredCount", "attempts")
	if fanout["state"] != "pending" || fanout["audienceKind"] != "group" ||
		fanout["groupId"] != groupID || fanout["membershipVersion"] != float64(2) ||
		fanout["recipientLimit"] != float64(2) || fanout["targetCount"] != float64(2) ||
		fanout["deliveredCount"] != float64(0) || fanout["attempts"] != float64(0) {
		t.Fatalf("fanout = %v", fanout)
	}
	threadID := thread["id"].(string)

	// Replay after fanout returns stored message/thread and current fanout state.
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", aliceSend, body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("group replay = %d %s", response.StatusCode, payload)
	}
	replay := decodeJSON(t, payload)
	if replay["idempotentReplay"] != true ||
		replay["message"].(map[string]any)["id"] != messageID ||
		replay["thread"].(map[string]any)["id"] != threadID {
		t.Fatalf("group replay = %v", replay)
	}
	replayFanout := replay["fanout"].(map[string]any)
	if replayFanout["state"] != "complete" || replayFanout["deliveredCount"] != float64(2) ||
		replayFanout["attempts"] != float64(1) {
		t.Fatalf("replay fanout = %v", replayFanout)
	}

	// Same key with changed content or route conflicts.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		messagePayload("group-message-key-1", func(p map[string]any) {
			p["threadLabel"] = "general"
			p["body"] = "Changed body"
		}))
	wantError(t, response, payload, 409, "idempotency_conflict")
	threadCreateBody := messagePayload("group-message-key-1", func(p map[string]any) {
		p["rootMessageId"] = messageID
		p["label"] = "general"
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, threadCreateBody)
	wantError(t, response, payload, 409, "idempotency_conflict")

	// Strict body validation and recipients rejection on the group route.
	for _, raw := range []string{
		`{}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-key-a","sourceApp":"other"}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-key-b","recipients":["bob"]}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-key-c","threadLabel":"Bad"}`,
		`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"short"}`,
	} {
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", aliceSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		[]byte(`{"kind":"announcement","subject":"s","body":"b","idempotencyKey":"group-key-d","unknown":1}`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		e.signRead("alice", "outbox"),
		messagePayload("group-key-wrong-purpose"))
	wantError(t, response, payload, 401, "invalid_capability")

	// Non-member cannot send; owners-only post policy denies active member.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		e.signSend("erin", 10), messagePayload("group-key-erin"))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"postPolicy":"owners"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch owners = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		e.signSend("bob", 10), messagePayload("group-key-bob-denied"))
	wantError(t, response, payload, 403, "group_post_forbidden")

	// Validation limiter: unknown method -> 404; read box without group_scope -> 403.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID+"/messages",
		e.signRead("bob", "inbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID+"/messages",
		aliceSend, body)
	wantError(t, response, payload, 404, "not_found")

	// Runtime group recipient bound maps to recipient_limit; the claim bound
	// is checked first.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_group_recipients":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings max_group_recipients = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		messagePayload("group-key-runtime-cap"))
	wantError(t, response, payload, 409, "recipient_limit")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		e.signSend("alice", 1), messagePayload("group-key-grant-cap"))
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", aliceAll,
		messagePayload("group-key-grant-cap"))
	// aliceAll is a group_manage token, never accepted as a send capability.
	wantError(t, response, payload, 401, "invalid_capability")

	// Empty bidirectional group snapshot -> no_recipients (owner-only group).
	solo := e.createGroup(t, aliceOwned, "solo", "room", "members", "members", 5)["group"].(map[string]any)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+solo["id"].(string)+"/messages",
		e.signSend("alice", 10), messagePayload("solo-group-key"))
	wantError(t, response, payload, 400, "no_recipients")

	// Soft-deleted group rejects new messages.
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+solo["id"].(string),
		aliceOwned, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete solo = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+solo["id"].(string)+"/messages",
		e.signSend("alice", 10), messagePayload("solo-group-deleted-key"))
	wantError(t, response, payload, 404, "not_found")
}

func TestGroupThreadsStandaloneThreadsPrivacyAndParticipants(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceAll := e.signGroupManage("alice", "all", 1_000_000)
	group := e.createGroup(t, aliceOwned, "discussion", "room", "members", "members", 10)["group"].(map[string]any)
	groupID := group["id"].(string)
	e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"})
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)
	aliceGroupRead := e.signReadGroupScope("alice", "member")
	bobGroupRead := e.signReadGroupScope("bob", "member")
	carolGroupRead := e.signReadGroupScope("carol", "member")
	daveGroupRead := e.signReadGroupScope("dave", "member")

	// Root message sent before Dave joins.
	root := e.groupMessages(t, aliceSend, groupID, messagePayload("thread-root-msg-key"))
	rootID := root["message"].(map[string]any)["id"].(string)
	if _, present := root["fanout"].(map[string]any); !present {
		t.Fatalf("group send missing fanout: %v", root)
	}
	e.clock = e.clock.Add(time.Second)
	// Dave joins after root send; root snapshot stays bob+carol.
	e.addMembers(t, aliceOwned, groupID, []string{"dave"})
	e.runFanout(t)
	listResponse, listPayload := e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", bobGroupRead, nil)
	if listResponse.StatusCode != http.StatusOK {
		t.Fatalf("group messages bob = %d %s", listResponse.StatusCode, listPayload)
	}
	bobList := decodeJSON(t, listPayload)
	wantKeys(t, "groupMessages", bobList, "messages")
	bobMessages := bobList["messages"].([]any)
	if len(bobMessages) != 1 {
		t.Fatalf("bob group messages = %s", listPayload)
	}
	bobItem := bobMessages[0].(map[string]any)
	wantKeys(t, "groupMessageItem", bobItem, "message", "delivery")
	if _, leaked := bobItem["delivery"].(map[string]any)["recipientAuthSub"]; leaked {
		t.Fatalf("delivery has recipientAuthSub: %v", bobItem["delivery"])
	}
	authorResponse, authorPayload := e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", aliceGroupRead, nil)
	if authorResponse.StatusCode != http.StatusOK {
		t.Fatalf("group messages author = %d %s", authorResponse.StatusCode, authorPayload)
	}
	authorItem := decodeJSON(t, authorPayload)["messages"].([]any)[0].(map[string]any)
	wantKeys(t, "authorGroupMessageItem", authorItem, "message")
	_, davePayload := e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", daveGroupRead, nil)
	if len(decodeJSON(t, davePayload)["messages"].([]any)) != 0 {
		t.Fatalf("new member saw prior history: %s", davePayload)
	}
	_, outsiderPayload := e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", e.signReadGroupScope("erin", "all"), nil)
	// Group content scope=all never widens base access; erin has no base access.
	if string(outsiderPayload) != `{"error":"not_found"}` {
		t.Fatalf("outsider all-scope group messages = %s", outsiderPayload)
	}
	wrongCursor, err := e.server.cursors.SealCreated(cursorcodec.RouteThreadMessages,
		cursorcodec.CreatedPosition{CreatedAt: 1, ID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	response, payload := e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages?cursor="+wrongCursor, bobGroupRead, nil)
	wantError(t, response, payload, 400, "invalid_cursor")

	// Bob starts a group thread from the root with full-snapshot async fanout.
	createThread := messagePayload("group-thread-create-key", func(p map[string]any) {
		p["rootMessageId"] = rootID
		p["label"] = "topic"
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", bobSend, createThread)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create group thread = %d %s", response.StatusCode, payload)
	}
	threadRes := decodeJSON(t, payload)
	wantKeys(t, "groupThreadCreate", threadRes, "message", "thread", "fanout", "idempotentReplay")
	threadMap := threadRes["thread"].(map[string]any)
	threadID := threadMap["id"].(string)
	if threadMap["groupId"] != groupID || threadMap["label"] != "topic" ||
		threadMap["rootMessageId"] != rootID {
		t.Fatalf("group thread = %v", threadMap)
	}
	threadMessage := threadRes["message"].(map[string]any)
	threadMessageID := threadMessage["id"].(string)
	if threadMessage["groupId"] != groupID || threadMessage["threadId"] != threadID ||
		threadMessage["replyToMessageId"] != rootID {
		t.Fatalf("group thread message = %v", threadMessage)
	}
	groupThreadFanout := threadRes["fanout"].(map[string]any)
	if groupThreadFanout["targetCount"] != float64(3) ||
		groupThreadFanout["membershipVersion"] != float64(3) ||
		groupThreadFanout["recipientLimit"] != float64(10) {
		t.Fatalf("group thread fanout = %v", groupThreadFanout)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", bobSend, createThread)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("group thread replay = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["idempotentReplay"] != true ||
		decodeJSON(t, payload)["thread"].(map[string]any)["id"] != threadID {
		t.Fatalf("group thread replay = %s", payload)
	}
	secondThread := messagePayload("group-thread-second-key", func(p map[string]any) {
		p["rootMessageId"] = rootID
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", bobSend, secondThread)
	wantError(t, response, payload, 409, "thread_exists")

	// Root attach reflected in group message list thread summary.
	_, listPayload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages", bobGroupRead, nil)
	items := decodeJSON(t, listPayload)["messages"].([]any)
	var rootItem map[string]any
	for _, raw := range items {
		item := raw.(map[string]any)
		if item["message"].(map[string]any)["id"] == rootID {
			rootItem = item
		}
	}
	if rootItem == nil {
		t.Fatalf("root missing from group list: %s", listPayload)
	}
	rootThread := rootItem["thread"].(map[string]any)
	if rootThread["id"] != threadID || rootThread["label"] != "topic" ||
		rootThread["rootMessageId"] != rootID {
		t.Fatalf("root thread summary = %v", rootThread)
	}

	// Thread metadata access matrix.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, bobGroupRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob get thread = %d %s", response.StatusCode, payload)
	}
	threadMetaEnvelope := decodeJSON(t, payload)
	threadMeta := threadMetaEnvelope["thread"].(map[string]any)
	if threadMeta["id"] != threadID || threadMeta["groupId"] != groupID ||
		threadMeta["label"] != "topic" || threadMeta["rootMessageId"] != rootID {
		t.Fatalf("thread metadata = %v", threadMeta)
	}
	if _, present := threadMetaEnvelope["callerIsParticipant"]; present {
		t.Fatalf("group thread reported callerIsParticipant: %v", threadMetaEnvelope)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID,
		e.signReadGroupScope("erin", "member"), nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID,
		e.signReadGroupScope("erin", "all"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("all-scope get thread = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID,
		e.signRead("bob", "inbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")
	otherClientRead := e.auth.Sign("message_read", map[string]any{"box": "none", "group_scope": "member"},
		func(c *authkitjwt.Claims) {
			c.Subject = "user:bob"
			c.ClientID = "other-client"
		})
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID,
		otherClientRead, nil)
	wantError(t, response, payload, 404, "not_found")

	e.runFanout(t)
	// Thread history visibility: Dave sees thread message but not earlier root.
	_, daveThreadPayload := e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages", daveGroupRead, nil)
	daveThreadMessages := decodeJSON(t, daveThreadPayload)["messages"].([]any)
	if len(daveThreadMessages) != 1 ||
		daveThreadMessages[0].(map[string]any)["message"].(map[string]any)["id"] != threadMessageID {
		t.Fatalf("dave thread messages = %s", daveThreadPayload)
	}
	_, bobThreadPayload := e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages", bobGroupRead, nil)
	bobThreadMessages := decodeJSON(t, bobThreadPayload)["messages"].([]any)
	if len(bobThreadMessages) != 2 {
		t.Fatalf("bob thread messages = %s", bobThreadPayload)
	}
	if bobThreadMessages[0].(map[string]any)["message"].(map[string]any)["id"] != rootID ||
		bobThreadMessages[0].(map[string]any)["delivery"] == nil ||
		bobThreadMessages[1].(map[string]any)["delivery"] != nil {
		t.Fatalf("bob thread messages/order = %s", bobThreadPayload)
	}
	// Group-bound thread participants route is invalid_request for all scope
	// and not_found for outsiders under member scope.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants", bobGroupRead, nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants", e.signReadGroupScope("erin", "member"), nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/participants", e.signReadGroupScope("erin", "all"), nil)
	wantError(t, response, payload, 400, "invalid_request")

	// Specific-member subset reply is visible only to sender and recipients.
	subset := messagePayload("thread-subset-reply-key", func(p map[string]any) {
		p["replyToMessageId"] = threadMessageID
		p["recipients"] = []string{"carol"}
	})
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", bobSend, subset)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("subset reply = %d %s", response.StatusCode, payload)
	}
	subsetRes := decodeJSON(t, payload)
	wantKeys(t, "subsetReply", subsetRes, "message", "thread", "idempotentReplay")
	if _, present := subsetRes["fanout"]; present {
		t.Fatalf("subset reply has fanout: %v", subsetRes)
	}
	subsetID := subsetRes["message"].(map[string]any)["id"].(string)
	if subsetRes["message"].(map[string]any)["replyToMessageId"] != threadMessageID {
		t.Fatalf("subset reply target = %v", subsetRes["message"])
	}
	visibility := map[string]struct {
		token string
		want  bool
	}{
		"alice": {aliceGroupRead, false},
		"bob":   {bobGroupRead, true},
		"carol": {carolGroupRead, true},
		"dave":  {daveGroupRead, false},
	}
	for actor, tc := range visibility {
		_, page := e.capability(t, http.MethodGet,
			"/message/api/v1/threads/"+threadID+"/messages", tc.token, nil)
		found := false
		for _, raw := range decodeJSON(t, page)["messages"].([]any) {
			if raw.(map[string]any)["message"].(map[string]any)["id"] == subsetID {
				found = true
			}
		}
		if found != tc.want {
			t.Fatalf("%s sees subset reply = %v, want %v; page=%s", actor, found, tc.want, page)
		}
	}

	// Invalid reply targets and recipients validation.
	directBody := sendPayload(t, []string{"carol"}, "thread-direct-key")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", bobSend, directBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("direct seed = %d %s", response.StatusCode, payload)
	}
	directID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)
	for _, raw := range []string{
		`{"replyToMessageId":"` + directID + `","kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-bad-reply-1"}`,
		`{"replyToMessageId":"missing-id","kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-bad-reply-2"}`,
		`{"recipients":["bob"],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-bad-reply-3"}`,
		`{"recipients":["carol","carol"],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-bad-reply-4"}`,
		`{"recipients":[],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-bad-reply-5"}`,
		`{"sourceApp":"other","kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-bad-reply-6"}`,
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/threads/"+threadID+"/messages", bobSend, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads/"+threadID+"/messages", bobSend,
		[]byte(`{"recipients":["erin"],"kind":"announcement","subject":"s","body":"b","idempotencyKey":"thread-bad-reply-7"}`))
	wantError(t, response, payload, 403, "recipient_not_member")

	// Owners-only policy denies active member replies; group delete blocks
	// new writes while leaving history readable.
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"postPolicy":"owners"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch owners = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads/"+threadID+"/messages",
		bobSend, messagePayload("thread-owner-policy-key"))
	wantError(t, response, payload, 403, "group_post_forbidden")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		bobSend, messagePayload("group-owner-policy-key"))
	wantError(t, response, payload, 403, "group_post_forbidden")
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+groupID,
		aliceAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete group = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads/"+threadID+"/messages",
		aliceSend, messagePayload("thread-deleted-group-key"))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID,
		bobGroupRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deleted group read = %d %s", response.StatusCode, payload)
	}

	// Standalone thread: synchronous root, participant directory, privacy,
	// growth, explicit recipients, and sync-cap rejection.
	aliceSendStandalone := e.signSend("alice", 10)
	standaloneBody := messagePayload("standalone-thread-key", func(p map[string]any) {
		p["recipients"] = []string{"bob", "carol"}
		p["label"] = "dm"
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads",
		aliceSendStandalone, standaloneBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("standalone thread = %d %s", response.StatusCode, payload)
	}
	standaloneRes := decodeJSON(t, payload)
	wantKeys(t, "standaloneCreate", standaloneRes, "message", "thread", "idempotentReplay")
	standaloneThread := standaloneRes["thread"].(map[string]any)
	standaloneThreadID := standaloneThread["id"].(string)
	standaloneRootID := standaloneRes["message"].(map[string]any)["id"].(string)
	if _, present := standaloneThread["groupId"]; present {
		t.Fatalf("standalone thread has groupId: %v", standaloneThread)
	}
	if standaloneThread["label"] != "dm" || standaloneThread["rootMessageId"] != standaloneRootID {
		t.Fatalf("standalone thread = %v", standaloneThread)
	}
	if standaloneRes["message"].(map[string]any)["threadId"] != standaloneThreadID {
		t.Fatalf("standalone message = %v", standaloneRes["message"])
	}
	if _, present := standaloneRes["message"].(map[string]any)["replyToMessageId"]; present {
		t.Fatalf("standalone root has replyToMessageId: %v", standaloneRes["message"])
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID, bobGroupRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("standalone thread read = %d %s", response.StatusCode, payload)
	}
	standaloneRead := decodeJSON(t, payload)
	wantKeys(t, "standalone thread read", standaloneRead, "thread", "callerIsParticipant")
	if standaloneRead["callerIsParticipant"] != true {
		t.Fatalf("bob callerIsParticipant = %v", standaloneRead["callerIsParticipant"])
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID, e.signReadGroupScope("dave", "all"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("all-scope standalone thread read = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["callerIsParticipant"] != false {
		t.Fatalf("dave callerIsParticipant = %v", decodeJSON(t, payload)["callerIsParticipant"])
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/participants", bobGroupRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("participants = %d %s", response.StatusCode, payload)
	}
	participants := decodeJSON(t, payload)
	wantKeys(t, "participants", participants, "participants")
	participantEntries := participants["participants"].([]any)
	if len(participantEntries) != 3 ||
		participantEntries[0].(map[string]any)["authSub"] != "alice" ||
		participantEntries[1].(map[string]any)["authSub"] != "bob" ||
		participantEntries[2].(map[string]any)["authSub"] != "carol" {
		t.Fatalf("participants = %s", payload)
	}
	wantKeys(t, "participant", participantEntries[0].(map[string]any), "authSub", "addedAt")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/participants?limit=2", bobGroupRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("participants page1 = %d %s", response.StatusCode, payload)
	}
	page1 := decodeJSON(t, payload)
	if len(page1["participants"].([]any)) != 2 || page1["nextCursor"] == nil {
		t.Fatalf("participants page1 = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/participants?limit=2&cursor="+page1["nextCursor"].(string),
		bobGroupRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("participants page2 = %d %s", response.StatusCode, payload)
	}
	page2 := decodeJSON(t, payload)
	if len(page2["participants"].([]any)) != 1 || page2["nextCursor"] != nil {
		t.Fatalf("participants page2 = %s", payload)
	}
	if _, present := page2["nextCursor"]; present {
		t.Fatalf("participants page2 nextCursor = %v", page2["nextCursor"])
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/participants?limit=201", bobGroupRead, nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/participants?cursor="+wrongCursor, bobGroupRead, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/participants", daveGroupRead, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/participants", e.signReadGroupScope("dave", "all"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin participants = %d %s", response.StatusCode, payload)
	}

	// Bob replies to all current participants except himself.
	bobReply := messagePayload("standalone-bob-reply-key", func(p map[string]any) {
		p["replyToMessageId"] = standaloneRootID
	})
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages", bobSend, bobReply)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("standalone reply = %d %s", response.StatusCode, payload)
	}
	bobReplyRes := decodeJSON(t, payload)
	wantKeys(t, "standaloneReply", bobReplyRes, "message", "thread", "idempotentReplay")
	bobReplyID := bobReplyRes["message"].(map[string]any)["id"].(string)
	if bobReplyRes["message"].(map[string]any)["replyToMessageId"] != standaloneRootID {
		t.Fatalf("standalone reply target = %v", bobReplyRes["message"])
	}
	// Alice adds Dave as an explicit recipient: Dave joins and sees only the
	// new message, not earlier history.
	aliceToDave := messagePayload("standalone-alice-dave-key", func(p map[string]any) {
		p["recipients"] = []string{"dave"}
	})
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages", aliceSendStandalone, aliceToDave)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("add dave reply = %d %s", response.StatusCode, payload)
	}
	daveReplyID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages", daveGroupRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("dave standalone messages = %d %s", response.StatusCode, payload)
	}
	daveMessages := decodeJSON(t, payload)["messages"].([]any)
	if len(daveMessages) != 1 ||
		daveMessages[0].(map[string]any)["message"].(map[string]any)["id"] != daveReplyID {
		t.Fatalf("dave standalone history = %s", payload)
	}
	_, carolPayload := e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages", carolGroupRead, nil)
	carolIDs := map[string]bool{}
	for _, raw := range decodeJSON(t, carolPayload)["messages"].([]any) {
		carolIDs[raw.(map[string]any)["message"].(map[string]any)["id"].(string)] = true
	}
	if !carolIDs[standaloneRootID] || !carolIDs[bobReplyID] || carolIDs[daveReplyID] {
		t.Fatalf("carol standalone visibility = %s", carolPayload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages",
		e.signSend("erin", 10), messagePayload("standalone-erin-reply-key"))
	wantError(t, response, payload, 404, "not_found")

	// Sync recipient cap: 2 recipients on an omitted-recipient reply with
	// max_sync_recipients=1 maps to recipient_limit.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"max_sync_recipients":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings max_sync = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages", bobSend,
		messagePayload("standalone-sync-cap-key"))
	wantError(t, response, payload, 409, "recipient_limit")
	// Participant limit for adding a new subject with effective limit 1.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages", bobSend,
		messagePayload("standalone-growth-cap-key", func(p map[string]any) {
			p["recipients"] = []string{"erin"}
		}))
	wantError(t, response, payload, 409, "thread_participant_limit")
	// Empty explicit recipients is invalid_request even before caps.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+standaloneThreadID+"/messages", bobSend,
		messagePayload("standalone-empty-recipients", func(p map[string]any) {
			p["recipients"] = []string{}
		}))
	wantError(t, response, payload, 400, "invalid_request")
}

func TestGroupRateLimitIsolationAndReplyRouteMapping(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":              "10",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":       "20",
		"MESSAGE_RATE_LIMIT_READ":              "10",
		"MESSAGE_RATE_LIMIT_GROUP_MANAGE":      "2",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "2",
		"MESSAGE_RATE_LIMIT_WINDOW_SECONDS":    "60",
	})
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	created := e.createGroup(t, aliceOwned, "rl-room", "room", "members", "members", 10)
	groupID := created["group"].(map[string]any)["id"].(string)
	e.addMembers(t, aliceOwned, groupID, []string{"bob"})
	// Group manage bucket is exhausted (limit 2); direct sends unaffected.
	response, payload := e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID,
		aliceOwned, []byte(`{"memberLimit":20}`))
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("Retry-After") == "" {
		t.Fatalf("group manage 429 headers = %v", response.Header)
	}
	aliceSend := e.signSend("alice", 10)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", aliceSend,
		sendPayload(t, []string{"bob"}, "rl-direct-key"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("direct send under group manage limit = %d %s", response.StatusCode, payload)
	}
	// Group send bucket is separate from direct send and gets exhausted.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		aliceSend, messagePayload("rl-group-key-1"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group send 1 = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		aliceSend, messagePayload("rl-group-key-2"))
	wantError(t, response, payload, 429, "rate_limited")
	// Direct sends still succeed after group-send limit.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", aliceSend,
		sendPayload(t, []string{"bob"}, "rl-direct-key-2"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("direct send after group limit = %d %s", response.StatusCode, payload)
	}
	// Another principal shares the global group-send bucket (limit 2), not
	// the per-principal direct send bucket.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages",
		e.signSend("alice", 10), messagePayload("rl-group-key-3"))
	wantError(t, response, payload, 429, "rate_limited")
	// Bob (non-owner) receives 404 from group write, not scope leak; use bob's
	// own group-send bucket would hit global; reset clock to test error mapping.
	e.clock = e.clock.Add(61 * time.Second)
	bobOwned := e.signGroupManage("bob", "owned", 10)
	e.createGroup(t, bobOwned, "bob-room", "room", "members", "members", 10)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/members",
		bobOwned, []byte(`{"add":["carol"]}`))
	wantError(t, response, payload, 404, "not_found")
	// Group read bucket is shared with existing read routes.
	bobRead := e.signReadGroupScope("bob", "member")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob groups = %d %s", response.StatusCode, payload)
	}
}
