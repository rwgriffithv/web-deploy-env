package httpapi

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/worker"
)

func newGroupEnv(t *testing.T) *env {
	return newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":              "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":       "1000",
		"MESSAGE_RATE_LIMIT_READ":              "1000",
		"MESSAGE_RATE_LIMIT_GROUP_MANAGE":      "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "1000",
		"MESSAGE_RATE_LIMIT_MODERATION_WRITE":  "1000",
	})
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

func (e *env) addMembers(t *testing.T, token, groupID string, add []string, remove []string) map[string]any {
	t.Helper()
	payload := map[string]any{}
	if add != nil {
		payload["add"] = add
	}
	if remove != nil {
		payload["remove"] = remove
	}
	body, _ := jsonMarshal(payload)
	response, raw := e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/members", token, body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("batch members = %d %s", response.StatusCode, raw)
	}
	return decodeJSON(t, raw)
}

func TestInboxTransitionsOwnershipAndMetadataProjection(t *testing.T) {
	e := newEnv(t)
	sent := e.serviceSend(t, "sys-app", []string{"alice"}, "inbox-state-key-1")
	messageID := sent["message"].(map[string]any)["id"].(string)
	deliveryID := sent["deliveries"].([]any)[0].(map[string]any)["id"].(string)
	aliceRead := e.signRead("alice", "inbox")
	bobRead := e.signRead("bob", "inbox")

	// Empty inbox is an array.
	response, payload := e.capability(t, http.MethodGet, "/message/api/v1/inbox", bobRead, nil)
	if response.StatusCode != http.StatusOK || string(payload) != `{"items":[]}` {
		t.Fatalf("empty inbox = %d %s", response.StatusCode, payload)
	}

	// Default list projection omits envelope but retains protection metadata.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox = %d %s", response.StatusCode, payload)
	}
	list := decodeJSON(t, payload)
	wantKeys(t, "inboxList", list, "items")
	item := list["items"].([]any)[0].(map[string]any)
	wantKeys(t, "inboxItem", item, "delivery", "message")
	message := item["message"].(map[string]any)
	if _, present := message["contentEnvelope"]; present {
		t.Fatalf("metadata-only list leaked envelope: %v", message)
	}
	if message["contentProtection"] != "plaintext" ||
		message["senderPrincipal"] != "service:sys-app" {
		t.Fatalf("inbox message metadata = %v", message)
	}
	for _, hidden := range []string{"requestHash", "senderDisplayName", "recipientLimit"} {
		if _, present := message[hidden]; present {
			t.Fatalf("inbox message leaked %s: %v", hidden, message)
		}
	}
	// includeContent=true is strict and returns the exact opaque envelope.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/inbox?includeContent=true", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox with content = %d %s", response.StatusCode, payload)
	}
	full := decodeJSON(t, payload)["items"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if full["contentEnvelope"] != testEnvelope {
		t.Fatalf("includeContent envelope = %v", full)
	}
	for _, query := range []string{"includeContent=1", "state=bogus", "limit=0", "limit=51", "limit=x", "extra=1", "limit=1&limit=2"} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?"+query, aliceRead, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Box scope enforced.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", e.signRead("alice", "outbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox",
		e.signReadGroupScope("alice", "member"), nil)
	wantError(t, response, payload, 403, "capability_scope")

	// Detail returns envelope and caller-only ownership.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+deliveryID, aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox detail = %d %s", response.StatusCode, payload)
	}
	detail := decodeJSON(t, payload)
	wantKeys(t, "inboxDetail", detail, "delivery", "message")
	if detail["message"].(map[string]any)["id"] != messageID ||
		detail["message"].(map[string]any)["contentEnvelope"] != testEnvelope {
		t.Fatalf("detail = %s", payload)
	}
	for _, tc := range []struct{ token, id string }{
		{bobRead, deliveryID},
		{aliceRead, "00000000-0000-4000-8000-000000000000"},
		{aliceRead, "bad id"},
	} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+tc.id, tc.token, nil)
		wantError(t, response, payload, 404, "not_found")
		response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+tc.id, tc.token,
			[]byte(`{"state":"read"}`))
		wantError(t, response, payload, 404, "not_found")
		response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+tc.id, tc.token, nil)
		wantError(t, response, payload, 404, "not_found")
	}

	patch := func(state string) (*http.Response, []byte) {
		return e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID, aliceRead,
			[]byte(`{"state":"`+state+`"}`))
	}
	response, payload = patch("read")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch read = %d %s", response.StatusCode, payload)
	}
	updated := decodeJSON(t, payload)
	wantKeys(t, "deliveryResponse", updated, "delivery")
	if updated["delivery"].(map[string]any)["state"] != "read" ||
		updated["delivery"].(map[string]any)["readAt"] == nil {
		t.Fatalf("read delivery = %s", payload)
	}
	response, payload = patch("read")
	wantError(t, response, payload, 409, "invalid_state")
	response, payload = patch("archived")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch archived = %d %s", response.StatusCode, payload)
	}
	if d := decodeJSON(t, payload)["delivery"].(map[string]any); d["state"] != "archived" ||
		d["archivedAt"] == nil || d["readAt"] == nil {
		t.Fatalf("archived delivery = %v", d)
	}
	response, payload = patch("unread")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch unread = %d %s", response.StatusCode, payload)
	}
	if d := decodeJSON(t, payload)["delivery"].(map[string]any); d["state"] != "unread" ||
		d["readAt"] != nil || d["archivedAt"] != nil {
		t.Fatalf("unread delivery = %v", d)
	}
	response, payload = patch("bogus")
	wantError(t, response, payload, 400, "invalid_request")
	for _, raw := range []string{`{}`, `{"state":null}`, `{"state":true}`, `{"state":"read","extra":1}`, `{"state":"read","state":"read"}`} {
		response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID, aliceRead, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID, aliceRead, []byte(`{`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.do(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID,
		map[string]string{"Authorization": "Capability " + aliceRead, "Content-Type": "text/plain"},
		[]byte(`{"state":"read"}`))
	wantError(t, response, payload, 415, "unsupported_media_type")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+deliveryID+"?x=1", aliceRead, nil)
	wantError(t, response, payload, 400, "invalid_request")

	// Filters.
	response, payload = patch("archived")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("archive failed = %d %s", response.StatusCode, payload)
	}
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", aliceRead, nil)
	if len(decodeJSON(t, payload)["items"].([]any)) != 0 {
		t.Fatalf("archived item in active inbox: %s", payload)
	}
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?state=archived", aliceRead, nil)
	if len(decodeJSON(t, payload)["items"].([]any)) != 1 {
		t.Fatalf("archived inbox = %s", payload)
	}
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?state=all&limit=1", aliceRead, nil)
	if len(decodeJSON(t, payload)["items"].([]any)) != 1 {
		t.Fatalf("all inbox = %s", payload)
	}

	// Cursor validation.
	validCursor, err := e.server.encodeInboxCursor(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(validCursor) > 1024 {
		t.Fatalf("sealed inbox cursor length = %d", len(validCursor))
	}
	tamperedCursor := []byte(validCursor)
	if tamperedCursor[0] == 'A' {
		tamperedCursor[0] = 'B'
	} else {
		tamperedCursor[0] = 'A'
	}
	sealedBytes, err := base64.RawURLEncoding.DecodeString(validCursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealedBytes)%3 == 0 {
		t.Fatalf("inbox cursor has no trailing base64 bits: %d bytes", len(sealedBytes))
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	lastIndex := strings.IndexByte(alphabet, validCursor[len(validCursor)-1])
	if lastIndex < 0 || lastIndex+1 >= len(alphabet) {
		t.Fatalf("unexpected cursor final character %q", validCursor[len(validCursor)-1])
	}
	nonCanonicalCursor := validCursor[:len(validCursor)-1] + string(alphabet[lastIndex+1])
	badCursors := []string{
		"not-base64!",
		base64.RawURLEncoding.EncodeToString([]byte(`not-json`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","createdAt":1,"id":"x"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","seq":1,"extra":1}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"outbox","seq":1}`)),
		string(tamperedCursor),
		nonCanonicalCursor,
	}
	for _, cursor := range badCursors {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?cursor="+cursor, aliceRead, nil)
		wantError(t, response, payload, 400, "invalid_cursor")
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?cursor="+validCursor, aliceRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["items"].([]any)) != 0 {
		t.Fatalf("stale cursor = %d %s", response.StatusCode, payload)
	}

	// Soft delete hides from every view and operation.
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+deliveryID, aliceRead, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["success"] != true {
		t.Fatalf("delete = %d %s", response.StatusCode, payload)
	}
	for _, state := range []string{"", "?state=archived", "?state=all"} {
		_, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox"+state, aliceRead, nil)
		if len(decodeJSON(t, payload)["items"].([]any)) != 0 {
			t.Fatalf("deleted item visible in %s: %s", state, payload)
		}
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+deliveryID, aliceRead, nil)
	wantError(t, response, payload, 404, "not_found")
}

func TestInboxAndOutboxPaginationSameSecondAndOutboxDetail(t *testing.T) {
	e := newGroupEnv(t)
	aliceRead := e.signRead("alice", "inbox")
	for i := 0; i < 5; i++ {
		e.serviceSend(t, "sys-app", []string{"alice"}, "inbox-page-key-"+string(rune('a'+i)))
	}
	var seen []string
	cursor := ""
	for {
		path := "/message/api/v1/inbox?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		response, payload := e.capability(t, http.MethodGet, path, aliceRead, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("inbox page = %d %s", response.StatusCode, payload)
		}
		page := decodeJSON(t, payload)
		for _, raw := range page["items"].([]any) {
			seen = append(seen, raw.(map[string]any)["message"].(map[string]any)["id"].(string))
		}
		next, ok := page["nextCursor"].(string)
		if !ok {
			break
		}
		cursor = next
	}
	if len(seen) != 5 {
		t.Fatalf("inbox paged = %v", seen)
	}
	// Newest-first ordering.
	if seen[0] == seen[len(seen)-1] {
		t.Fatalf("unexpected order %v", seen)
	}

	// Group send creates sender outbox + fanout metadata.
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	group := e.createGroup(t, aliceOwned,
		groupPayload("team", "room", "Team", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)
	sent := e.sendGroup(t, aliceSend, groupID, envelopeFields("outbox-send-key-1"))
	messageID := sent["message"].(map[string]any)["id"].(string)
	// Service send is not in alice's outbox.
	e.serviceSend(t, "sys-app", []string{"alice"}, "outbox-service-key")

	aliceOutbox := e.signRead("alice", "outbox")
	response, payload := e.capability(t, http.MethodGet, "/message/api/v1/outbox", aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox = %d %s", response.StatusCode, payload)
	}
	list := decodeJSON(t, payload)
	wantKeys(t, "outboxList", list, "items")
	items := list["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != messageID {
		t.Fatalf("outbox items = %v", items)
	}
	if _, present := items[0].(map[string]any)["contentEnvelope"]; present {
		t.Fatalf("outbox metadata list leaked envelope: %v", items[0])
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox?includeContent=true", aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox includeContent = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["items"].([]any)[0].(map[string]any)["contentEnvelope"] != testEnvelope {
		t.Fatalf("outbox includeContent = %s", payload)
	}
	for _, query := range []string{"limit=0", "limit=51", "limit=x", "includeContent=yes", "state=all"} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox?"+query, aliceOutbox, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox?cursor=bad", aliceOutbox, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox", e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")

	// Run fanout to create deliveries, then inspect paged outbox detail.
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/"+messageID, aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox detail = %d %s", response.StatusCode, payload)
	}
	detail := decodeJSON(t, payload)
	wantKeys(t, "outboxDetail", detail,
		"message", "deliveries", "group", "fanout", "recipientLimit",
		"deliverySummary", "deliveriesHasMore")
	for _, forbidden := range []string{"emailJobs", "emailJobSummary", "nextEmailJobsCursor", "emailJobsHasMore"} {
		if _, present := detail[forbidden]; present {
			t.Fatalf("outbox detail leaked %s: %v", forbidden, detail)
		}
	}
	if detail["recipientLimit"] != float64(10) || detail["deliveriesHasMore"] != false ||
		len(detail["deliveries"].([]any)) != 1 {
		t.Fatalf("outbox detail = %s", payload)
	}
	if _, present := detail["thread"]; present {
		t.Fatalf("top-level group message unexpectedly has thread: %s", payload)
	}
	groupRef := detail["group"].(map[string]any)
	wantKeys(t, "groupRef", groupRef,
		"id", "label", "kind", "displayName", "contentProtection", "postPolicy", "memberVisibility")
	fanout := detail["fanout"].(map[string]any)
	wantKeys(t, "outbox fanout", fanout,
		"state", "audienceKind", "groupId", "membershipVersion", "recipientLimit",
		"targetCount", "deliveredCount", "attempts")
	if fanout["state"] != "complete" || fanout["deliveredCount"] != float64(1) {
		t.Fatalf("outbox fanout = %v", fanout)
	}
	summary := detail["deliverySummary"].(map[string]any)
	wantKeys(t, "deliverySummary", summary, "unread", "read", "archived", "deleted", "total")
	if summary["unread"] != float64(1) || summary["total"] != float64(1) {
		t.Fatalf("delivery summary = %v", summary)
	}
	// Delivery pagination: add a second message to another two-member group.
	group2 := e.createGroup(t, aliceOwned,
		groupPayload("team2", "room", "Team 2", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob", "carol"}
		}))["group"].(map[string]any)
	multi := e.sendGroup(t, aliceSend, group2["id"].(string), envelopeFields("outbox-multi-key"))
	multiID := multi["message"].(map[string]any)["id"].(string)
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/"+multiID+"?deliveriesLimit=1", aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("paged outbox = %d %s", response.StatusCode, payload)
	}
	page1 := decodeJSON(t, payload)
	if page1["deliveriesHasMore"] != true || page1["nextDeliveriesCursor"] == nil ||
		len(page1["deliveries"].([]any)) != 1 {
		t.Fatalf("paged outbox = %s", payload)
	}
	next := page1["nextDeliveriesCursor"].(string)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+multiID+"?deliveriesLimit=1&deliveriesCursor="+next, aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox page 2 = %d %s", response.StatusCode, payload)
	}
	page2 := decodeJSON(t, payload)
	if page2["deliveriesHasMore"] != false || page2["nextDeliveriesCursor"] != nil ||
		len(page2["deliveries"].([]any)) != 1 {
		t.Fatalf("outbox page 2 = %s", payload)
	}
	for _, query := range []string{"deliveriesLimit=0", "deliveriesLimit=101", "deliveriesLimit=x", "x=1"} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/"+multiID+"?"+query, aliceOutbox, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Cross-cursor mismatch and other sender's ids are rejected.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID+"?deliveriesCursor="+next, aliceOutbox, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/"+messageID,
		e.signRead("bob", "outbox"), nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/missing-id", aliceOutbox, nil)
	wantError(t, response, payload, 404, "not_found")
}

func TestSenderRetryAdminReadOnlyAndFanoutDiscovery(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	group := e.createGroup(t, aliceOwned,
		groupPayload("ops", "room", "Ops", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)
	sent := e.sendGroup(t, aliceSend, groupID, envelopeFields("retry-fanout-key-1"))
	messageID := sent["message"].(map[string]any)["id"].(string)

	now := e.clock.Unix()
	claim, err := e.server.db.ClaimNextFanoutJob(context.Background(), now, 1)
	if err != nil || claim == nil || claim.MessageID != messageID {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if state, err := e.server.db.RetryOrFailFanoutJob(context.Background(), messageID,
		*claim.ClaimToken, "db_error", 1, 1, 0, now); err != nil || state != "failed" {
		t.Fatalf("fail job = %q, %v", state, err)
	}

	// Service-token-only admin retry routes are 404.
	for _, path := range []string{
		"/message/api/v1/admin/fanout/" + messageID + "/retry",
		"/message/api/v1/outbox/" + messageID + "/fanout/retry",
	} {
		response, payload := e.service(t, http.MethodPost, path, nil)
		wantError(t, response, payload, 404, "not_found")
	}
	// Sender retry requires capability and outbox scope.
	retryPath := "/message/api/v1/outbox/" + messageID + "/fanout/retry"
	response, payload := e.anonymous(t, http.MethodPost, retryPath, nil)
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.capability(t, http.MethodPost, retryPath, e.signSend("alice", 10), nil)
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodPost, retryPath, e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodPost, retryPath, e.signRead("bob", "outbox"), nil)
	wantError(t, response, payload, 404, "not_found")
	// Wrong sourceApp / client identity cannot retry.
	otherApp := e.auth.Sign("message_box", map[string]any{"box": "outbox"}, func(c *authkitjwt.Claims) {
		c.Subject = "user:alice"
		c.ClientID = "other-client"
	})
	response, payload = e.capability(t, http.MethodPost, retryPath, otherApp, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/outbox/missing-id/fanout/retry", e.signRead("alice", "both"), nil)
	wantError(t, response, payload, 404, "not_found")
	// Non-empty body is rejected.
	response, payload = e.capability(t, http.MethodPost, retryPath, e.signRead("alice", "both"), []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, retryPath+"?x=1", e.signRead("alice", "both"), nil)
	wantError(t, response, payload, 400, "invalid_request")

	// Original sender retries; attempts reset and state becomes pending.
	response, payload = e.capability(t, http.MethodPost, retryPath, e.signRead("alice", "both"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("sender retry = %d %s", response.StatusCode, payload)
	}
	retried := decodeJSON(t, payload)
	wantKeys(t, "retry response", retried, "success", "job")
	job := retried["job"].(map[string]any)
	if retried["success"] != true || job["messageId"] != messageID || job["state"] != "pending" ||
		job["attempts"] != float64(0) || job["audienceKind"] != "group" ||
		job["groupId"] != groupID || job["membershipVersion"] != float64(1) ||
		job["targetCount"] != float64(1) || job["deliveredCount"] != float64(0) {
		t.Fatalf("retried job = %s", payload)
	}
	if _, present := job["lastError"]; present {
		t.Fatalf("retried job retained lastError: %v", job)
	}
	if _, present := job["failedAt"]; present {
		t.Fatalf("retried job retained failedAt: %v", job)
	}
	// Already queued is idempotent success.
	response, payload = e.capability(t, http.MethodPost, retryPath, e.signRead("alice", "both"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("pending retry replay = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["job"].(map[string]any)["state"] != "pending" {
		t.Fatalf("pending retry replay = %s", payload)
	}
	// Run fanout -> complete; retry is not retryable.
	e.runFanout(t)
	response, payload = e.capability(t, http.MethodPost, retryPath, e.signRead("alice", "both"), nil)
	wantError(t, response, payload, 409, "fanout_not_retryable")

	// Admin fanout discovery is read-only and includes group/service jobs.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?limit=100", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin fanout = %d %s", response.StatusCode, payload)
	}
	list := decodeJSON(t, payload)
	wantKeys(t, "fanout list", list, "jobs")
	found := false
	for _, raw := range list["jobs"].([]any) {
		entry := raw.(map[string]any)
		if entry["messageId"] == messageID {
			found = true
			wantKeys(t, "fanoutAdminJob", entry,
				"messageId", "audienceKind", "groupId", "state", "membershipVersion",
				"targetCount", "deliveredCount", "attempts", "createdAt", "updatedAt")
		}
	}
	if !found {
		t.Fatalf("admin fanout missing job: %s", payload)
	}
	for _, query := range []string{"limit=0", "limit=101", "state=bogus", "cursor=bad", "x=1"} {
		response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?"+query, nil)
		if query == "cursor=bad" {
			wantError(t, response, payload, 400, "invalid_cursor")
		} else {
			wantError(t, response, payload, 400, "invalid_request")
		}
	}
	// Filter by state and paginate.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?state=complete&limit=1", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("fanout filtered = %d %s", response.StatusCode, payload)
	}
	filtered := decodeJSON(t, payload)
	if len(filtered["jobs"].([]any)) != 1 {
		t.Fatalf("fanout filtered = %s", payload)
	}
	if cursor, ok := filtered["nextCursor"].(string); ok {
		response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?state=complete&limit=1&cursor="+cursor, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("fanout page 2 = %d %s", response.StatusCode, payload)
		}
	}

	// Failed fanout older than retention cannot be retried by sender.
	second := e.sendGroup(t, aliceSend, groupID, envelopeFields("retry-expired-key-1"))
	secondID := second["message"].(map[string]any)["id"].(string)
	claim, err = e.server.db.ClaimNextFanoutJob(context.Background(), e.clock.Unix(), 1)
	if err != nil || claim == nil {
		t.Fatalf("claim second = %+v, %v", claim, err)
	}
	// There may be pending retry job first; claim loop until second.
	for claim != nil && claim.MessageID != secondID {
		if _, err := e.server.db.RetryOrFailFanoutJob(context.Background(), claim.MessageID,
			*claim.ClaimToken, "db_error", 1, 1, 0, e.clock.Unix()); err != nil {
			t.Fatal(err)
		}
		claim, err = e.server.db.ClaimNextFanoutJob(context.Background(), e.clock.Unix(), 1)
		if err != nil {
			t.Fatal(err)
		}
	}
	if claim == nil {
		t.Fatal("second job not claimed")
	}
	if _, err := e.server.db.RetryOrFailFanoutJob(context.Background(), secondID,
		*claim.ClaimToken, "db_error", 1, 1, 0, e.clock.Unix()); err != nil {
		t.Fatal(err)
	}
	e.clock = e.clock.Add(8 * 24 * time.Hour)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/outbox/"+secondID+"/fanout/retry", e.signRead("alice", "both"), nil)
	wantError(t, response, payload, 409, "fanout_not_retryable")
}

func TestSenderRetryServiceSenderIsNotRetryable(t *testing.T) {
	e := newEnv(t)
	sent := e.serviceSend(t, "sys-app", []string{"alice"}, "service-retry-key")
	messageID := sent["message"].(map[string]any)["id"].(string)
	// Service sends are complete explicit fanout jobs; even though no sender
	// capability can match sender_principal service:sys-app, a capability for
	// alice must get 404, and the admin retry route is absent.
	response, payload := e.capability(t, http.MethodPost,
		"/message/api/v1/outbox/"+messageID+"/fanout/retry", e.signRead("alice", "both"), nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/outbox/"+messageID+"/fanout/retry", e.signRead("sys-app", "both"), nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/outbox/"+messageID+"/fanout/retry", nil)
	wantError(t, response, payload, 404, "not_found")
}

func TestServiceSendFanoutDiscoveryIsCompleteExplicit(t *testing.T) {
	e := newEnv(t)
	sent := e.serviceSend(t, "sys-app", []string{"alice", "bob"}, "service-discovery-key")
	messageID := sent["message"].(map[string]any)["id"].(string)
	job, err := e.server.db.GetFanoutJob(context.Background(), messageID)
	if err != nil || job == nil || job.State != store.FanoutStateComplete ||
		job.AudienceKind != store.AudienceKindExplicit || job.TargetCount != 2 ||
		job.DeliveredCount != 2 || job.GroupID != "" || job.MembershipVersion != 0 {
		t.Fatalf("service job = %+v, %v", job, err)
	}
	response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?state=complete", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin fanout = %d %s", response.StatusCode, payload)
	}
	if !strings.Contains(string(payload), messageID) {
		t.Fatalf("service job absent from admin discovery: %s", payload)
	}
	for _, raw := range decodeJSON(t, payload)["jobs"].([]any) {
		entry := raw.(map[string]any)
		if entry["messageId"] == messageID {
			if _, present := entry["groupId"]; present {
				t.Fatalf("explicit job included groupId: %v", entry)
			}
			if _, present := entry["membershipVersion"]; present {
				t.Fatalf("explicit job included membershipVersion: %v", entry)
			}
		}
	}
}
