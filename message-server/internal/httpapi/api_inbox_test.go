package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestInboxTransitionsOwnershipAndSoftDelete(t *testing.T) {
	e := newEnv(t)
	sent := e.serviceSend(t, "sys-app", []string{"alice"}, "inbox-state-key-1")
	message := sent["message"].(map[string]any)
	delivery := sent["deliveries"].([]any)[0].(map[string]any)
	messageID := message["id"].(string)
	deliveryID := delivery["id"].(string)
	aliceRead := e.signRead("alice", "inbox")
	bobRead := e.signRead("bob", "inbox")

	// Empty inbox is an array, not null.
	response, payload := e.capability(t, http.MethodGet, "/message/api/v1/inbox", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("empty inbox = %d %s", response.StatusCode, payload)
	}
	if string(payload) != `{"items":[]}` {
		t.Fatalf("empty inbox body = %s", payload)
	}

	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox = %d %s", response.StatusCode, payload)
	}
	list := decodeJSON(t, payload)
	wantKeys(t, "inboxList", list, "items")
	items := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", items)
	}
	item := items[0].(map[string]any)
	wantKeys(t, "inboxItem", item, "delivery", "message")
	if item["delivery"].(map[string]any)["id"] != deliveryID ||
		item["message"].(map[string]any)["id"] != messageID {
		t.Fatalf("inbox item = %v", item)
	}
	if _, leaked := item["message"].(map[string]any)["requestHash"]; leaked {
		t.Fatal("requestHash leaked")
	}

	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+deliveryID, aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox detail = %d %s", response.StatusCode, payload)
	}
	detail := decodeJSON(t, payload)
	wantKeys(t, "inboxDetail", detail, "delivery", "message")
	if detail["delivery"].(map[string]any)["state"] != "unread" {
		t.Fatalf("detail = %s", payload)
	}

	// Missing and other-subject resources are indistinguishable 404s.
	for _, tc := range []struct {
		token string
		id    string
	}{
		{bobRead, deliveryID},
		{aliceRead, "00000000-0000-4000-8000-000000000000"},
	} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+tc.id, tc.token, nil)
		wantError(t, response, payload, 404, "not_found")
		response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+tc.id, tc.token,
			[]byte(`{"state":"read"}`))
		wantError(t, response, payload, 404, "not_found")
		response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+tc.id, tc.token, nil)
		wantError(t, response, payload, 404, "not_found")
	}

	patch := func(token, state string) (*http.Response, []byte) {
		return e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID, token,
			[]byte(`{"state":"`+state+`"}`))
	}
	response, payload = patch(aliceRead, "read")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch read = %d %s", response.StatusCode, payload)
	}
	updated := decodeJSON(t, payload)
	wantKeys(t, "deliveryResponse", updated, "delivery")
	d := updated["delivery"].(map[string]any)
	if d["state"] != "read" || d["readAt"] == nil {
		t.Fatalf("read delivery = %v", d)
	}
	if _, present := d["archivedAt"]; present {
		t.Fatalf("read delivery has archivedAt: %v", d)
	}
	response, payload = patch(aliceRead, "read")
	wantError(t, response, payload, 409, "invalid_state")
	response, payload = patch(aliceRead, "archived")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch archived = %d %s", response.StatusCode, payload)
	}
	d = decodeJSON(t, payload)["delivery"].(map[string]any)
	if d["state"] != "archived" || d["archivedAt"] == nil || d["readAt"] == nil {
		t.Fatalf("archived delivery = %v", d)
	}
	response, payload = patch(aliceRead, "bogus")
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID, aliceRead, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID, aliceRead, []byte(`{`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.do(t, http.MethodPatch, "/message/api/v1/inbox/"+deliveryID,
		map[string]string{"Authorization": "Capability " + aliceRead, "Content-Type": "text/plain"},
		[]byte(`{"state":"read"}`))
	wantError(t, response, payload, 415, "unsupported_media_type")

	// State filters: default active hides archived; archived and all show it.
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
	for _, query := range []string{"state=bogus", "limit=0", "limit=51", "limit=abc"} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?"+query, aliceRead, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	validCursor, err := e.server.encodeInboxCursor(1)
	if err != nil {
		t.Fatalf("encode inbox cursor: %v", err)
	}
	if len(validCursor) > 1024 {
		t.Fatalf("sealed inbox cursor length = %d, want <= 1024", len(validCursor))
	}
	badCursors := []string{
		"not-base64!",
		base64.RawURLEncoding.EncodeToString([]byte(`not-json`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"createdAt":1,"id":"x"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"outbox","createdAt":1,"id":"x"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","createdAt":1}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","createdAt":1,"id":""}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","createdAt":1,"id":"x","extra":true}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","createdAt":1,"id":"x"} {}`)),
		// Legacy unsealed payloads are never decoded.
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","createdAt":1,"id":"x"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","seq":1}`)),
		validCursor[:len(validCursor)-1] + "A",
	}
	for _, cursor := range badCursors {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?cursor="+cursor, aliceRead, nil)
		wantError(t, response, payload, 400, "invalid_cursor")
	}
	// A valid sealed cursor beyond the newest delivery simply yields no rows.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?cursor="+validCursor, aliceRead, nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["items"].([]any)) != 0 {
		t.Fatalf("stale cursor = %d %s", response.StatusCode, payload)
	}

	// Soft delete removes the row from every list and operation; repeat is 404.
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+deliveryID, aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["success"] != true {
		t.Fatalf("delete body = %s", payload)
	}
	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		var body []byte
		if method == http.MethodPatch {
			body = []byte(`{"state":"read"}`)
		}
		response, payload = e.capability(t, method, "/message/api/v1/inbox/"+deliveryID, aliceRead, body)
		wantError(t, response, payload, 404, "not_found")
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+deliveryID, aliceRead, nil)
	wantError(t, response, payload, 404, "not_found")
	for _, state := range []string{"", "?state=archived", "?state=all"} {
		_, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox"+state, aliceRead, nil)
		if len(decodeJSON(t, payload)["items"].([]any)) != 0 {
			t.Fatalf("deleted item visible in %s: %s", state, payload)
		}
	}
}

func TestOutboxListDetailAndOwnership(t *testing.T) {
	e := newEnv(t)
	aliceSend := e.signSend("alice", 2)
	body := sendPayload(t, []string{"bob", "carol"}, "outbox-key-1", func(p map[string]any) {
		p["data"] = map[string]any{"threadId": "t-1"}
	})
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/messages", aliceSend, body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("send = %d %s", response.StatusCode, payload)
	}
	sent := decodeJSON(t, payload)
	messageID := sent["message"].(map[string]any)["id"].(string)

	// Service sends are not in the user's outbox.
	e.serviceSend(t, "sys-app", []string{"alice"}, "outbox-service-key")

	aliceOutbox := e.signRead("alice", "outbox")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox", aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox = %d %s", response.StatusCode, payload)
	}
	list := decodeJSON(t, payload)
	wantKeys(t, "outboxList", list, "items")
	items := list["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != messageID {
		t.Fatalf("outbox items = %v", items)
	}

	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/"+messageID, aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox detail = %d %s", response.StatusCode, payload)
	}
	detail := decodeJSON(t, payload)
	wantKeys(t, "outboxDetail", detail, "message", "deliveries", "emailJobs",
		"recipientLimit", "deliverySummary", "emailJobSummary",
		"deliveriesHasMore", "emailJobsHasMore")
	if detail["recipientLimit"] != float64(2) || detail["deliveriesHasMore"] != false ||
		detail["emailJobsHasMore"] != false {
		t.Fatalf("outbox detail pagination = %v", detail)
	}
	if _, present := detail["group"]; present {
		t.Fatalf("direct outbox has group: %v", detail)
	}
	if _, present := detail["fanout"]; present {
		t.Fatalf("direct outbox has fanout: %v", detail)
	}
	if len(detail["deliveries"].([]any)) != 2 {
		t.Fatalf("outbox deliveries = %v", detail["deliveries"])
	}
	jobs, ok := detail["emailJobs"].([]any)
	if !ok || len(jobs) != 0 {
		t.Fatalf("outbox emailJobs = %v", detail["emailJobs"])
	}
	message := detail["message"].(map[string]any)
	if message["senderPrincipal"] != "user:alice" || message["id"] != messageID {
		t.Fatalf("outbox message = %v", message)
	}

	// Other subjects and missing IDs return 404.
	bobOutbox := e.signRead("bob", "outbox")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/"+messageID, bobOutbox, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox/missing-id", aliceOutbox, nil)
	wantError(t, response, payload, 404, "not_found")
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox", bobOutbox, nil)
	if len(decodeJSON(t, payload)["items"].([]any)) != 0 {
		t.Fatalf("bob outbox leaked alice message: %s", payload)
	}
	for _, query := range []string{"limit=0", "limit=51", "limit=x", "cursor=bad"} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox?"+query, aliceOutbox, nil)
		if query == "cursor=bad" {
			wantError(t, response, payload, 400, "invalid_cursor")
		} else {
			wantError(t, response, payload, 400, "invalid_request")
		}
	}
}

func TestInboxAndOutboxKeysetPaginationOverHTTP(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":        "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL": "1000",
		"MESSAGE_RATE_LIMIT_READ":        "1000",
	})
	aliceInbox := e.signRead("alice", "inbox")
	// 105 same-second deliveries.
	for i := 0; i < 105; i++ {
		body := sendPayload(t, []string{"alice"}, "page-key-"+string(rune('A'+i/26))+string(rune('a'+i%26)), func(p map[string]any) {
			p["sourceApp"] = "sys-app"
		})
		response, payload := e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("seed send %d = %d %s", i, response.StatusCode, payload)
		}
	}
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		path := "/message/api/v1/inbox?limit=50"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		response, payload := e.capability(t, http.MethodGet, path, aliceInbox, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("page %d = %d %s", pages, response.StatusCode, payload)
		}
		page := decodeJSON(t, payload)
		items := page["items"].([]any)
		pages++
		if pages < 3 && len(items) != 50 {
			t.Fatalf("page %d size = %d, want 50", pages, len(items))
		}
		if pages == 3 && len(items) != 5 {
			t.Fatalf("last page size = %d, want 5", len(items))
		}
		for _, raw := range items {
			id := raw.(map[string]any)["delivery"].(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate delivery %s on page %d", id, pages)
			}
			seen[id] = true
		}
		next, present := page["nextCursor"]
		if pages < 3 {
			if !present || next.(string) == "" {
				t.Fatalf("page %d missing nextCursor: %s", pages, payload)
			}
			cursor = next.(string)
		} else if present {
			t.Fatalf("last page has nextCursor: %s", payload)
		}
		if !present {
			break
		}
		if pages > 5 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 105 {
		t.Fatalf("seen = %d, want 105", len(seen))
	}

	// User outbox pagination across 3 sends.
	aliceOutbox := e.signRead("alice", "outbox")
	aliceSend := e.signSend("alice", 2)
	for i := 0; i < 3; i++ {
		response, payload := e.capability(t, http.MethodPost, "/message/api/v1/messages", aliceSend,
			sendPayload(t, []string{"bob"}, "outbox-page-"+string(rune('a'+i))))
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("outbox seed = %d %s", response.StatusCode, payload)
		}
	}
	response, payload := e.capability(t, http.MethodGet, "/message/api/v1/outbox?limit=2", aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox page 1 = %d %s", response.StatusCode, payload)
	}
	page1 := decodeJSON(t, payload)
	if len(page1["items"].([]any)) != 2 || page1["nextCursor"] == nil {
		t.Fatalf("outbox page 1 = %s", payload)
	}
	sealedCursor := page1["nextCursor"].(string)
	if len(sealedCursor) > 1024 {
		t.Fatalf("outbox cursor length = %d, want <= 1024", len(sealedCursor))
	}
	if sealedBytes, err := base64.RawURLEncoding.DecodeString(sealedCursor); err != nil ||
		strings.Contains(string(sealedBytes), `"route"`) ||
		strings.Contains(string(sealedBytes), `"seq"`) {
		t.Fatalf("outbox cursor leaked readable payload: %q, %v", sealedBytes, err)
	}
	_, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox?limit=2&cursor="+page1["nextCursor"].(string), aliceOutbox, nil)
	page2 := decodeJSON(t, payload)
	if len(page2["items"].([]any)) != 1 || page2["nextCursor"] != nil {
		if _, present := page2["nextCursor"]; present {
			t.Fatalf("outbox page 2 nextCursor = %v", page2["nextCursor"])
		}
		if len(page2["items"].([]any)) != 1 {
			t.Fatalf("outbox page 2 = %s", payload)
		}
	}
	// Same-second outbox page IDs are unique.
	seenOutbox := map[string]bool{}
	for _, page := range []map[string]any{page1, page2} {
		for _, raw := range page["items"].([]any) {
			id := raw.(map[string]any)["id"].(string)
			if seenOutbox[id] {
				t.Fatalf("duplicate outbox message %s", id)
			}
			seenOutbox[id] = true
		}
	}
	if len(seenOutbox) != 3 {
		t.Fatalf("outbox paging total = %d, want 3", len(seenOutbox))
	}
}

var _ = json.RawMessage(`{}`)
var _ = base64.RawURLEncoding
