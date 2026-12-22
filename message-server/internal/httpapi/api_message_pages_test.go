package httpapi

import (
	"net/http"
	"strings"
	"testing"

	cursorcodec "github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
)

func TestGroupAndThreadMessagePagesStayByteBounded(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	aliceGroupRead := e.signReadGroupScope("alice", "member")
	bobSend := e.signSend("bob", 10)
	bobGroupRead := e.signReadGroupScope("bob", "member")

	response, payload := e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"fanout_max_pending_jobs_per_principal":100}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("raise fanout pending cap = %d %s", response.StatusCode, payload)
	}
	group := e.createGroup(t, aliceOwned, "big-pages", "room", "members", "members", 10)["group"].(map[string]any)
	groupID := group["id"].(string)
	e.addMembers(t, aliceOwned, groupID, []string{"bob"})

	body := strings.Repeat("x", 65000)
	for i := 0; i < 18; i++ {
		key := "page-group-key-" + string(rune('a'+i/10)) + string(rune('0'+i%10))
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
			messagePayload(key, func(p map[string]any) { p["body"] = body }))
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("seed group message %d = %d %s", i, response.StatusCode, payload)
		}
	}

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	firstPageCount := 0
	for {
		path := "/message/api/v1/groups/" + groupID + "/messages?limit=50"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		response, payload = e.capability(t, http.MethodGet, path, aliceGroupRead, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("group page %d = %d %s", pages, response.StatusCode, payload)
		}
		if len(payload) > maxMessagePageBytes {
			t.Fatalf("group page %d bytes = %d, max %d", pages, len(payload), maxMessagePageBytes)
		}
		page := decodeJSON(t, payload)
		messages := page["messages"].([]any)
		if len(messages) == 0 {
			t.Fatalf("group page %d empty: %s", pages, payload)
		}
		if pages == 0 {
			firstPageCount = len(messages)
			if firstPageCount >= 18 {
				t.Fatalf("first page was not byte-truncated: %d items, %d bytes", firstPageCount, len(payload))
			}
		}
		for _, raw := range messages {
			id := raw.(map[string]any)["message"].(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate group message %s", id)
			}
			seen[id] = true
		}
		next, present := page["nextCursor"].(string)
		if !present || next == "" {
			if _, has := page["nextCursor"]; has {
				t.Fatalf("group page %d empty nextCursor: %s", pages, payload)
			}
			break
		}
		cursor = next
		pages++
		if pages > 5 {
			t.Fatal("group message page loop did not terminate")
		}
	}
	if pages == 0 || len(seen) != 18 {
		t.Fatalf("group paged messages = %d across %d continuation pages", len(seen), pages)
	}
	// Single max-body message page remains valid and under the byte cap.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages?limit=1", aliceGroupRead, nil)
	if response.StatusCode != http.StatusOK || len(payload) > maxMessagePageBytes {
		t.Fatalf("single group message page = %d bytes=%d %s", response.StatusCode, len(payload), payload)
	}
	single := decodeJSON(t, payload)
	if len(single["messages"].([]any)) != 1 || single["nextCursor"] == nil {
		t.Fatalf("single group message page = %s", payload)
	}

	// Byte-bounded standalone thread messages (ascending cursor order).
	threadBody := messagePayload("page-thread-root-key", func(p map[string]any) {
		p["recipients"] = []string{"bob"}
		p["body"] = body
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, threadBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("seed thread = %d %s", response.StatusCode, payload)
	}
	threadRes := decodeJSON(t, payload)
	threadID := threadRes["thread"].(map[string]any)["id"].(string)
	for i := 0; i < 17; i++ {
		key := "page-thread-key-" + string(rune('a'+i/10)) + string(rune('0'+i%10))
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/threads/"+threadID+"/messages", bobSend,
			messagePayload(key, func(p map[string]any) { p["body"] = body }))
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("seed thread reply %d = %d %s", i, response.StatusCode, payload)
		}
	}
	seenThread := map[string]bool{}
	threadCursor := ""
	threadPages := 0
	for {
		path := "/message/api/v1/threads/" + threadID + "/messages?limit=50"
		if threadCursor != "" {
			path += "&cursor=" + threadCursor
		}
		response, payload = e.capability(t, http.MethodGet, path, bobGroupRead, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("thread page %d = %d %s", threadPages, response.StatusCode, payload)
		}
		if len(payload) > maxMessagePageBytes {
			t.Fatalf("thread page %d bytes = %d, max %d", threadPages, len(payload), maxMessagePageBytes)
		}
		page := decodeJSON(t, payload)
		messages := page["messages"].([]any)
		if len(messages) == 0 {
			t.Fatalf("thread page %d empty: %s", threadPages, payload)
		}
		for _, raw := range messages {
			id := raw.(map[string]any)["message"].(map[string]any)["id"].(string)
			if seenThread[id] {
				t.Fatalf("duplicate thread message %s", id)
			}
			seenThread[id] = true
		}
		next, present := page["nextCursor"].(string)
		if !present || next == "" {
			if _, has := page["nextCursor"]; has {
				t.Fatalf("thread page %d empty nextCursor: %s", threadPages, payload)
			}
			break
		}
		threadCursor = next
		threadPages++
		if threadPages > 5 {
			t.Fatal("thread message page loop did not terminate")
		}
	}
	if threadPages == 0 || len(seenThread) != 18 {
		t.Fatalf("thread paged messages = %d across %d continuation pages", len(seenThread), threadPages)
	}
	// Thread cursor route discriminator rejects a sealed group cursor.
	groupCursor, err := e.server.cursors.SealCreated(cursorcodec.RouteGroupMessages,
		cursorcodec.CreatedPosition{CreatedAt: 1, ID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/threads/"+threadID+"/messages?cursor="+groupCursor, bobGroupRead, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
}
