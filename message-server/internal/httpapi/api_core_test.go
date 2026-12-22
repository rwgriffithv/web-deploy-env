package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
	cursorcodec "github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
)

func TestHealthContractServiceTokenAndNotFound(t *testing.T) {
	e := newEnv(t)
	response, payload := e.anonymous(t, http.MethodGet, "/healthz", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d %s", response.StatusCode, payload)
	}
	health := decodeJSON(t, payload)
	wantKeys(t, "health", health, "status")
	if health["status"] != "ok" {
		t.Fatalf("health = %s", payload)
	}
	if response.Header.Get("RateLimit-Limit") != "" {
		t.Fatalf("healthz was rate limited: %q", response.Header.Get("RateLimit-Limit"))
	}

	response, payload = e.anonymous(t, http.MethodGet, "/message/api/v1/capability-contract", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.do(t, http.MethodGet, "/message/api/v1/capability-contract",
		map[string]string{"Authorization": "Bearer wrong"}, nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/capability-contract", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("contract = %d %s", response.StatusCode, payload)
	}
	contract := decodeJSON(t, payload)
	wantKeys(t, "contract", contract, "version", "audience", "purposes")
	if contract["version"] != float64(1) || contract["audience"] != "message" {
		t.Fatalf("contract header = %s", payload)
	}
	purposes, ok := contract["purposes"].([]any)
	if !ok || len(purposes) != 4 {
		t.Fatalf("purposes = %v", contract["purposes"])
	}
	names := map[string]bool{}
	for _, raw := range purposes {
		purpose, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("purpose = %v", raw)
		}
		names[purpose["name"].(string)] = true
		if purpose["audience"] != "message" || purpose["claimSchema"] == nil {
			t.Fatalf("purpose fields = %v", purpose)
		}
		if purpose["requireIntrospection"] != false {
			t.Fatalf("requireIntrospection = %v", purpose["requireIntrospection"])
		}
	}
	for _, name := range []string{"message_read", "message_send", "message_address", "message_group_manage"} {
		if !names[name] {
			t.Fatalf("missing purpose %s in %v", name, names)
		}
	}
	response, payload = e.anonymous(t, http.MethodGet, "/message/api/v1/health", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.anonymous(t, http.MethodPost, "/healthz", nil)
	wantError(t, response, payload, 404, "not_found")
	// Unsupported method on a known path is still the uniform 404.
	response, payload = e.anonymous(t, http.MethodPut, "/message/api/v1/inbox/some-id", nil)
	wantError(t, response, payload, 404, "not_found")

	// A server cannot start without its independent service and cursor
	// secrets. Each failure names the missing variable.
	if _, err := New(config.Config{APIToken: "   ", CursorKey: testCursorKey},
		authcap.ServiceVerifier(e.auth.Verifier)); err == nil ||
		!strings.Contains(err.Error(), "MESSAGE_API_TOKEN") {
		t.Fatalf("server start without token = %v, want MESSAGE_API_TOKEN error", err)
	}
	if _, err := New(config.Config{APIToken: testAPIToken, CursorKey: "too-short"},
		authcap.ServiceVerifier(e.auth.Verifier)); err == nil ||
		!strings.Contains(err.Error(), "MESSAGE_CURSOR_KEY") {
		t.Fatalf("server start with short cursor key = %v, want MESSAGE_CURSOR_KEY error", err)
	}
	if _, err := New(config.Config{APIToken: testAPIToken},
		authcap.ServiceVerifier(e.auth.Verifier)); err == nil ||
		!strings.Contains(err.Error(), "MESSAGE_CURSOR_KEY") {
		t.Fatalf("server start without cursor key = %v, want MESSAGE_CURSOR_KEY error", err)
	}
}

func TestCursorKeyAndAPITokenRotationAreIndependent(t *testing.T) {
	base := newEnvWith(t, nil)
	rotatedToken := newEnvWith(t, map[string]string{"MESSAGE_API_TOKEN": "rotated-service-token"})
	rotatedCursor := newEnvWith(t, map[string]string{"MESSAGE_CURSOR_KEY": strings.Repeat("f", 32)})

	sealed, err := base.server.cursors.SealInbox(7)
	if err != nil {
		t.Fatal(err)
	}
	// Changing only the service token leaves cursor encryption/decryption intact.
	if seq, err := rotatedToken.server.cursors.OpenInbox(sealed); err != nil || seq != 7 {
		t.Fatalf("cursor under rotated API token = %d, %v", seq, err)
	}
	// Changing only the cursor key invalidates old cursors.
	if _, err := rotatedCursor.server.cursors.OpenInbox(sealed); !errors.Is(err, cursorcodec.ErrInvalid) {
		t.Fatalf("cursor under rotated cursor key = %v, want ErrInvalid", err)
	}
	// The service token remains valid when only the cursor key changes.
	response, payload := rotatedCursor.service(t, http.MethodGet,
		"/message/api/v1/capability-contract", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("contract with rotated cursor key = %d %s", response.StatusCode, payload)
	}
	// The old service token fails against the server whose API token rotated.
	response, payload = rotatedToken.do(t, http.MethodGet, "/message/api/v1/capability-contract",
		map[string]string{"Authorization": "Bearer " + testAPIToken}, nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = rotatedToken.do(t, http.MethodGet, "/message/api/v1/capability-contract",
		map[string]string{"Authorization": "Bearer rotated-service-token"}, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("contract with rotated service token = %d %s", response.StatusCode, payload)
	}
}

func TestServiceSendAndCredentialSeparation(t *testing.T) {
	e := newEnv(t)
	// Service sends require sourceApp.
	response, payload := e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		sendPayload(t, []string{"bob"}, "service-no-source-app"))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		sendPayload(t, []string{"bob"}, "service-empty-source-app", func(p map[string]any) { p["sourceApp"] = "" }))
	wantError(t, response, payload, 400, "invalid_request")

	body := sendPayload(t, []string{"bob"}, "service-send-key", func(p map[string]any) { p["sourceApp"] = "sys-app" })
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service send = %d %s", response.StatusCode, payload)
	}
	sent := decodeJSON(t, payload)
	wantKeys(t, "send", sent, "message", "deliveries", "idempotentReplay")
	message := sent["message"].(map[string]any)
	if message["sourceApp"] != "sys-app" || message["senderKind"] != "service" ||
		message["senderPrincipal"] != "service:sys-app" {
		t.Fatalf("service message = %v", message)
	}
	if _, present := message["senderAuthSub"]; present {
		t.Fatalf("service message has senderAuthSub: %v", message)
	}

	// Service and capability credentials are never interchangeable.
	capSend := e.signSend("alice", 2)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/service/messages", capSend, body)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.anonymous(t, http.MethodPost, "/message/api/v1/service/messages", body)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.do(t, http.MethodPost, "/message/api/v1/service/messages",
		map[string]string{"Authorization": "Bearer wrong", "Content-Type": "application/json"}, body)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/messages",
		sendPayload(t, []string{"bob"}, "service-on-user-route"))
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.anonymous(t, http.MethodPost, "/message/api/v1/messages",
		sendPayload(t, []string{"bob"}, "anon-on-user-route"))
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.do(t, http.MethodPost, "/message/api/v1/messages",
		map[string]string{"Authorization": "Capability not-a-jwt", "Content-Type": "application/json"},
		sendPayload(t, []string{"bob"}, "junk-capability"))
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages",
		e.signRead("alice", "both"), sendPayload(t, []string{"bob"}, "wrong-purpose-send"))
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages",
		e.signAddress("alice"), sendPayload(t, []string{"bob"}, "address-purpose-send"))
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/admin/stats", capSend, nil)
	wantError(t, response, payload, 401, "unauthorized")
}

func TestCapabilitySendReplayConflictAndScope(t *testing.T) {
	e := newEnv(t)
	aliceSend := e.signSend("alice", 2)
	rawBody := []byte(`{
		"recipients": ["bob", "carol"],
		"kind": "qa_reply",
		"subject": "Your question was answered",
		"body": "An admin replied in the app.",
		"data": { "b": { "z": 1, "a": true }, "a": [1, 2] },
		"actionUrl": "https://app.example/threads/42",
		"sourceRef": "thread-42",
		"idempotencyKey": "send-replay-key-1",
		"forwardToEmail": false
	}`)
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/messages", aliceSend, rawBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("send = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("RateLimit-Limit") == "" || response.Header.Get("RateLimit-Remaining") == "" ||
		response.Header.Get("RateLimit-Reset") == "" {
		t.Fatalf("send missing rate limit headers: %v", response.Header)
	}
	first := decodeJSON(t, payload)
	wantKeys(t, "send", first, "message", "deliveries", "idempotentReplay")
	if first["idempotentReplay"] != false {
		t.Fatalf("idempotentReplay = %v", first["idempotentReplay"])
	}
	message := first["message"].(map[string]any)
	wantKeys(t, "message", message,
		"id", "sourceApp", "senderPrincipal", "senderAuthSub", "senderKind", "kind",
		"subject", "body", "data", "actionUrl", "sourceRef", "idempotencyKey", "createdAt")
	if message["sourceApp"] != "app-client" || message["senderPrincipal"] != "user:alice" ||
		message["senderAuthSub"] != "alice" || message["senderKind"] != "user" ||
		message["idempotencyKey"] != "send-replay-key-1" {
		t.Fatalf("message = %v", message)
	}
	deliveries := first["deliveries"].([]any)
	if len(deliveries) != 2 {
		t.Fatalf("deliveries = %v", deliveries)
	}
	firstDeliveryIDs := map[string]bool{}
	for _, raw := range deliveries {
		delivery := raw.(map[string]any)
		if delivery["state"] != "unread" || delivery["recipientAuthSub"] != "bob" && delivery["recipientAuthSub"] != "carol" {
			t.Fatalf("delivery = %v", delivery)
		}
		firstDeliveryIDs[delivery["id"].(string)] = true
	}

	// Equivalent payload: recipients reordered, data key order/whitespace
	// changed, optional defaults explicit, same key -> 200 replay.
	equivalent := []byte(`{
		"recipients": ["carol", "bob"],
		"kind": "qa_reply",
		"subject": "Your question was answered",
		"body": "An admin replied in the app.",
		"data": {"a":[1,2],"b":{"a":true,"z":1}},
		"actionUrl": "https://app.example/threads/42",
		"sourceRef": "thread-42",
		"idempotencyKey": "send-replay-key-1",
		"forwardToEmail": false
	}`)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", aliceSend, equivalent)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replay = %d %s", response.StatusCode, payload)
	}
	replay := decodeJSON(t, payload)
	if replay["idempotentReplay"] != true {
		t.Fatalf("replay flag = %v", replay["idempotentReplay"])
	}
	if replay["message"].(map[string]any)["id"] != message["id"] {
		t.Fatalf("replay message id changed")
	}
	replayDeliveries := replay["deliveries"].([]any)
	if len(replayDeliveries) != 2 {
		t.Fatalf("replay deliveries = %v", replayDeliveries)
	}
	for _, raw := range replayDeliveries {
		if !firstDeliveryIDs[raw.(map[string]any)["id"].(string)] {
			t.Fatalf("replay delivery mismatch: %v", raw)
		}
	}

	// Conflict: same key, changed payload, no data leak.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", aliceSend,
		sendPayload(t, []string{"bob", "carol"}, "send-replay-key-1", func(p map[string]any) {
			p["body"] = "Different body"
			p["data"] = map[string]any{"a": 1, "b": map[string]any{"a": true, "z": 1}}
			p["actionUrl"] = "https://app.example/threads/42"
			p["sourceRef"] = "thread-42"
		}))
	wantError(t, response, payload, 409, "idempotency_conflict")

	// Cross-principal same key does not collide or replay the first sender's data.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages",
		e.signSend("bob", 2), rawBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("cross-principal send = %d %s", response.StatusCode, payload)
	}
	bobResult := decodeJSON(t, payload)
	if bobResult["message"].(map[string]any)["id"] == message["id"] ||
		bobResult["message"].(map[string]any)["senderPrincipal"] != "user:bob" {
		t.Fatalf("cross-principal replay leaked: %v", bobResult)
	}

	// Different client_id (sourceApp) is its own namespace.
	otherClient := e.auth.Sign("message_send", map[string]any{"max_recipients": 2}, func(c *authkitjwt.Claims) {
		c.Subject = "user:alice"
		c.ClientID = "other-client"
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", otherClient, rawBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("other-client send = %d %s", response.StatusCode, payload)
	}
	other := decodeJSON(t, payload)
	if other["message"].(map[string]any)["id"] == message["id"] ||
		other["message"].(map[string]any)["sourceApp"] != "other-client" {
		t.Fatalf("other client namespace wrong: %v", other)
	}

	// Optional defaults normalize: absent, null, and empty optional fields hash
	// the same with the same key.
	bodyA := []byte(`{"recipients":["alice"],"kind":"notice","subject":"Hi","body":"Body","idempotencyKey":"normalize-key-1"}`)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", e.signSend("alice", 2), bodyA)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("minimal send = %d %s", response.StatusCode, payload)
	}
	minimal := decodeJSON(t, payload)
	if _, present := minimal["message"].(map[string]any)["data"]; present {
		t.Fatalf("absent data was emitted: %v", minimal["message"])
	}
	bodyB := []byte(`{
		"recipients":["alice"],"kind":"notice","subject":"Hi","body":"Body",
		"actionUrl":"","sourceRef":"","data":null,"forwardToEmail":false,"idempotencyKey":"normalize-key-1"
	}`)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", e.signSend("alice", 2), bodyB)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("normalized replay = %d %s", response.StatusCode, payload)
	}
	normalized := decodeJSON(t, payload)
	if normalized["idempotentReplay"] != true ||
		normalized["message"].(map[string]any)["id"] != minimal["message"].(map[string]any)["id"] {
		t.Fatalf("normalized replay = %v", normalized)
	}

	// Narrowing claims: max_recipients and read box scope are 403 capability_scope.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages",
		e.signSend("alice", 1), sendPayload(t, []string{"bob", "carol"}, "scope-limit-key"))
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox?box=both", e.signRead("alice", "outbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox", e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", e.signRead("alice", "inbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox read = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox", e.signRead("alice", "outbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox read = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox", e.signRead("alice", "both"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("both outbox read = %d %s", response.StatusCode, payload)
	}
}

func TestCapabilitySendValidationAndBodyHardening(t *testing.T) {
	e := newEnv(t)
	token := e.signSend("alice", 100)
	post := func(body []byte) (*http.Response, []byte) {
		return e.capability(t, http.MethodPost, "/message/api/v1/messages", token, body)
	}
	wantInvalidRequest := func(t *testing.T, body []byte) {
		t.Helper()
		response, payload := post(body)
		wantError(t, response, payload, 400, "invalid_request")
	}
	wantInvalidJSON := func(t *testing.T, body []byte) {
		t.Helper()
		response, payload := post(body)
		wantError(t, response, payload, 400, "invalid_json_body")
	}

	t.Run("content type", func(t *testing.T) {
		body := sendPayload(t, []string{"bob"}, "content-type-key")
		for _, contentType := range []string{"", "text/plain", "application/jsonp", "application/x-www-form-urlencoded"} {
			headers := map[string]string{"Authorization": "Capability " + token}
			if contentType != "" {
				headers["Content-Type"] = contentType
			}
			response, payload := e.do(t, http.MethodPost, "/message/api/v1/messages", headers, body)
			wantError(t, response, payload, 415, "unsupported_media_type")
		}
		headers := map[string]string{"Authorization": "Capability " + token, "Content-Type": "application/json; charset=utf-8"}
		response, payload := e.do(t, http.MethodPost, "/message/api/v1/messages", headers, body)
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("charset content type = %d %s", response.StatusCode, payload)
		}
	})

	t.Run("payload limit", func(t *testing.T) {
		huge := bytes.Repeat([]byte("a"), 1024*1024+1)
		response, payload := post(huge)
		wantError(t, response, payload, 413, "payload_too_large")
	})

	t.Run("strict JSON", func(t *testing.T) {
		for _, body := range [][]byte{
			[]byte(``),
			[]byte(`   `),
			[]byte(`{`),
			[]byte(`[]`),
			[]byte(`"string"`),
			[]byte(`null`),
			append(sendPayload(t, []string{"bob"}, "trailing-key"), []byte(` {}`)...),
			[]byte(`{"recipients":["bob"],"kind":"k","subject":"s","body":"b","idempotencyKey":"key-12345","unknown":true}`),
			[]byte(`{"recipients":"bob","kind":"k","subject":"s","body":"b","idempotencyKey":"key-12345"}`),
			[]byte(`{"recipients":["bob"],"kind":"k","subject":"s","body":"b","idempotencyKey":"key-12345","forwardToEmail":"yes"}`),
			append([]byte(`{"recipients":["`), append([]byte("alice"), 0xff)...),
		} {
			wantInvalidJSON(t, body)
		}
	})

	t.Run("field validation", func(t *testing.T) {
		base := func() map[string]any {
			return map[string]any{
				"recipients":     []string{"bob"},
				"kind":           "qa_reply",
				"subject":        "Subject",
				"body":           "Body",
				"idempotencyKey": "valid-key-123",
			}
		}
		marshal := func(payload map[string]any) []byte {
			encoded, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			return encoded
		}
		cases := []struct {
			name   string
			mutate func(map[string]any)
		}{
			{"missing recipients", func(p map[string]any) { delete(p, "recipients") }},
			{"null recipients", func(p map[string]any) { p["recipients"] = nil }},
			{"empty recipients", func(p map[string]any) { p["recipients"] = []string{} }},
			{"too many recipients", func(p map[string]any) {
				list := make([]string, 101)
				for i := range list {
					list[i] = "user-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
				}
				p["recipients"] = list
			}},
			{"duplicate recipients", func(p map[string]any) { p["recipients"] = []string{"bob", "bob"} }},
			{"empty recipient", func(p map[string]any) { p["recipients"] = []string{""} }},
			{"whitespace recipient", func(p map[string]any) { p["recipients"] = []string{"bad recipient"} }},
			{"long recipient", func(p map[string]any) { p["recipients"] = []string{strings.Repeat("a", 129)} }},
			{"missing kind", func(p map[string]any) { delete(p, "kind") }},
			{"null kind", func(p map[string]any) { p["kind"] = nil }},
			{"empty kind", func(p map[string]any) { p["kind"] = "" }},
			{"uppercase kind", func(p map[string]any) { p["kind"] = "Kind" }},
			{"leading digit kind", func(p map[string]any) { p["kind"] = "1kind" }},
			{"long kind", func(p map[string]any) { p["kind"] = "k" + strings.Repeat("a", 32) }},
			{"missing subject", func(p map[string]any) { delete(p, "subject") }},
			{"empty subject", func(p map[string]any) { p["subject"] = "" }},
			{"long subject", func(p map[string]any) { p["subject"] = strings.Repeat("é", 201) }},
			{"missing body", func(p map[string]any) { delete(p, "body") }},
			{"empty body", func(p map[string]any) { p["body"] = "" }},
			{"long body", func(p map[string]any) { p["body"] = strings.Repeat("a", 65537) }},
			{"missing key", func(p map[string]any) { delete(p, "idempotencyKey") }},
			{"null key", func(p map[string]any) { p["idempotencyKey"] = nil }},
			{"short key", func(p map[string]any) { p["idempotencyKey"] = "1234567" }},
			{"long key", func(p map[string]any) { p["idempotencyKey"] = strings.Repeat("k", 129) }},
			{"space key", func(p map[string]any) { p["idempotencyKey"] = "has space key" }},
			{"relative action url", func(p map[string]any) { p["actionUrl"] = "/relative" }},
			{"ftp action url", func(p map[string]any) { p["actionUrl"] = "ftp://app.example/file" }},
			{"userinfo action url", func(p map[string]any) { p["actionUrl"] = "https://user:pass@app.example/x" }},
			{"no host action url", func(p map[string]any) { p["actionUrl"] = "https:///path" }},
			{"long action url", func(p map[string]any) { p["actionUrl"] = "https://app.example/" + strings.Repeat("a", 2048) }},
			{"long source ref", func(p map[string]any) { p["sourceRef"] = strings.Repeat("r", 129) }},
			{"array data", func(p map[string]any) { p["data"] = []int{1, 2} }},
			{"string data", func(p map[string]any) { p["data"] = "not-an-object" }},
			{"oversized data", func(p map[string]any) { p["data"] = map[string]any{"x": strings.Repeat("a", 17000)} }},
			{"sourceApp on capability send", func(p map[string]any) { p["sourceApp"] = "spoofed-app" }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				payload := base()
				tc.mutate(payload)
				wantInvalidRequest(t, marshal(payload))
			})
		}
	})

	t.Run("boundary values accepted", func(t *testing.T) {
		payload := map[string]any{
			"recipients":     []string{strings.Repeat("r", 128)},
			"kind":           "k" + strings.Repeat("a", 31),
			"subject":        strings.Repeat("é", 200),
			"body":           strings.Repeat("b", 65536),
			"actionUrl":      "https://app.example/" + strings.Repeat("a", 2027),
			"sourceRef":      strings.Repeat("r", 128),
			"data":           map[string]any{"x": "y"},
			"idempotencyKey": strings.Repeat("k", 128),
			"forwardToEmail": false,
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		response, responsePayload := post(encoded)
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("boundary payload = %d %s", response.StatusCode, responsePayload)
		}
	})
}
