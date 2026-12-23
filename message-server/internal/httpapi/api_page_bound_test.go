package httpapi

import (
	"encoding/base64"
	"net/http"
	"testing"
)

func TestMessagePageBoundOneMiBAndCursorContinuation(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":              "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":       "1000",
		"MESSAGE_RATE_LIMIT_GROUP_MANAGE":      "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1000",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "1000",
		"MESSAGE_RATE_LIMIT_READ":              "1000",
	})
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	adminAll := e.signReadGroupScope("admin", "all")
	group := e.createGroup(t, aliceOwned,
		groupPayload("pages", "room", "Pages", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)

	maxEnvelope := base64.RawURLEncoding.EncodeToString(make([]byte, 131072))
	if len(maxEnvelope) != 174763 {
		t.Fatalf("max envelope length = %d", len(maxEnvelope))
	}
	const count = 7
	for i := 0; i < count; i++ {
		body := envelopeFields("page-bound-key-"+string(rune('a'+i)), func(p map[string]any) {
			p["contentEnvelope"] = maxEnvelope
		})
		e.sendGroup(t, aliceSend, groupID, body)
	}

	path := "/message/api/v1/groups/" + groupID + "/messages?includeContent=true&limit=50"
	seen := map[string]bool{}
	pages := 0
	for {
		response, payload := e.capability(t, http.MethodGet, path, adminAll, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("page = %d %s", response.StatusCode, payload)
		}
		if len(payload) > 1024*1024 {
			t.Fatalf("page bytes = %d exceeds 1 MiB", len(payload))
		}
		page := decodeJSON(t, payload)
		items := page["messages"].([]any)
		if len(items) == 0 {
			t.Fatalf("empty page before all messages: %s", payload)
		}
		pages++
		for _, raw := range items {
			message := raw.(map[string]any)["message"].(map[string]any)
			if seen[message["id"].(string)] {
				t.Fatalf("duplicate message across pages: %s", message["id"])
			}
			seen[message["id"].(string)] = true
		}
		next, ok := page["nextCursor"].(string)
		if !ok {
			break
		}
		path = "/message/api/v1/groups/" + groupID + "/messages?includeContent=true&limit=50&cursor=" + next
		if pages > count {
			t.Fatal("cursor pagination did not terminate")
		}
	}
	if len(seen) != count || pages < 2 {
		t.Fatalf("seen=%d pages=%d, want %d messages and >=2 pages", len(seen), pages, count)
	}
}
