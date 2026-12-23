package httpapi

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestResponseWireStructsHaveNoLegacyFields(t *testing.T) {
	raw, err := os.ReadFile("responses.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	for _, forbidden := range []string{
		`json:"contentDigest"`,
		`json:"senderDisplayName"`,
		`json:"senderAuthSub"` + "\n\tMessage",
		`json:"notifyByEmail"`,
		`json:"forwardToEmail"`,
		`json:"threadLabel"`,
		`json:"emailJobSummary"`,
		`json:"nextEmailJobsCursor"`,
		`json:"emailJobsHasMore"`,
	} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("responses.go contains forbidden wire field %q", forbidden)
		}
	}
}

func TestSenderRetryTreatsBearerAuthCaseInsensitivelyAsServiceToken(t *testing.T) {
	e := newGroupEnv(t)
	group := e.createGroup(t, e.signGroupManage("alice", "owned", 10),
		groupPayload("bearer", "room", "Bearer", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	sent := e.sendGroup(t, e.signSend("alice", 10), group["id"].(string), envelopeFields("bearer-retry-key"))
	messageID := sent["message"].(map[string]any)["id"].(string)
	retryPath := "/message/api/v1/outbox/" + messageID + "/fanout/retry"
	for _, header := range []string{"bearer " + testAPIToken, "BEARER " + testAPIToken, "Bearer " + testAPIToken} {
		response, payload := e.do(t, http.MethodPost, retryPath,
			map[string]string{"Authorization": header}, nil)
		wantError(t, response, payload, 404, "not_found")
	}
}
