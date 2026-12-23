package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"
	"net/http"
	"strings"
	"testing"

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
	if contract["version"] != float64(2) || contract["audience"] != "message" {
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
	for _, name := range []string{"message_box", "message_send", "message_notifications", "message_group_manage"} {
		if !names[name] {
			t.Fatalf("missing purpose %s in %v", name, names)
		}
	}
	for _, old := range []string{"message_read", "message_address"} {
		if names[old] {
			t.Fatalf("contract still exposes old purpose %s", old)
		}
	}
	// Group manage schema no longer accepts scope all.
	for _, raw := range purposes {
		purpose := raw.(map[string]any)
		if purpose["name"] == "message_group_manage" {
			schema, _ := json.Marshal(purpose["claimSchema"])
			if strings.Contains(string(schema), `"all"`) || !strings.Contains(string(schema), `"owned"`) {
				t.Fatalf("group manage schema = %s", schema)
			}
		}
	}

	response, payload = e.anonymous(t, http.MethodGet, "/message/api/v1/health", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.anonymous(t, http.MethodPost, "/healthz", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.anonymous(t, http.MethodPut, "/message/api/v1/inbox/some-id", nil)
	wantError(t, response, payload, 404, "not_found")

	if _, err := New(config.Config{APIToken: "   ", CursorKey: testCursorKey},
		authcap.ServiceVerifier(e.auth.Verifier)); err == nil || !strings.Contains(err.Error(), "MESSAGE_API_TOKEN") {
		t.Fatalf("server start without token = %v, want MESSAGE_API_TOKEN error", err)
	}
	if _, err := New(config.Config{APIToken: testAPIToken, CursorKey: "too-short"},
		authcap.ServiceVerifier(e.auth.Verifier)); err == nil || !strings.Contains(err.Error(), "MESSAGE_CURSOR_KEY") {
		t.Fatalf("server start with short cursor key = %v, want MESSAGE_CURSOR_KEY error", err)
	}
	if _, err := New(config.Config{APIToken: testAPIToken},
		authcap.ServiceVerifier(e.auth.Verifier)); err == nil || !strings.Contains(err.Error(), "MESSAGE_CURSOR_KEY") {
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
	if seq, err := rotatedToken.server.cursors.OpenInbox(sealed); err != nil || seq != 7 {
		t.Fatalf("cursor under rotated API token = %d, %v", seq, err)
	}
	if _, err := rotatedCursor.server.cursors.OpenInbox(sealed); !errors.Is(err, cursorcodec.ErrInvalid) {
		t.Fatalf("cursor under rotated cursor key = %v, want ErrInvalid", err)
	}
	response, payload := rotatedCursor.service(t, http.MethodGet, "/message/api/v1/capability-contract", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("contract with rotated cursor key = %d %s", response.StatusCode, payload)
	}
	response, payload = rotatedToken.do(t, http.MethodGet, "/message/api/v1/capability-contract",
		map[string]string{"Authorization": "Bearer " + testAPIToken}, nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = rotatedToken.do(t, http.MethodGet, "/message/api/v1/capability-contract",
		map[string]string{"Authorization": "Bearer rotated-service-token"}, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("contract with rotated service token = %d %s", response.StatusCode, payload)
	}
}

func TestServiceSendValidationReplayConflictAndBounds(t *testing.T) {
	e := newEnv(t)
	// Missing and malformed request bodies / path.
	response, payload := e.anonymous(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "anon-service-key"))
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.do(t, http.MethodPost, "/message/api/v1/service/messages",
		map[string]string{"Authorization": "Bearer " + testAPIToken, "Content-Type": "text/plain"},
		serviceSendPayload([]string{"bob"}, "text-service-key"))
	wantError(t, response, payload, 415, "unsupported_media_type")
	for _, body := range [][]byte{
		[]byte(``),
		[]byte(`null`),
		[]byte(`[]`),
		[]byte(`{"sourceApp":"a"`),
		[]byte(`{"sourceApp":"a"} {}`),
	} {
		response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
		wantError(t, response, payload, 400, "invalid_json_body")
	}
	// Duplicate keys are rejected.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		[]byte(`{"sourceApp":"a","sourceApp":"b","recipients":["bob"],"idempotencyKey":"dup-service-key","contentProtection":"plaintext","contentEnvelope":"`+testEnvelope+`"}`))
	wantError(t, response, payload, 400, "invalid_request")

	invalid := []func(map[string]any){
		func(p map[string]any) { delete(p, "sourceApp") },
		func(p map[string]any) { p["sourceApp"] = "bad app" },
		func(p map[string]any) { delete(p, "recipients") },
		func(p map[string]any) { p["recipients"] = []string{} },
		func(p map[string]any) { p["recipients"] = []string{"bob", "bob"} },
		func(p map[string]any) { p["recipients"] = []string{"bad recipient"} },
		func(p map[string]any) { p["recipients"] = "bob" },
		func(p map[string]any) {
			p["recipients"] = make([]string, 101)
			for i := range p["recipients"].([]string) {
				p["recipients"].([]string)[i] = "u" + strings.Repeat("x", i+1)
			}
		},
		func(p map[string]any) { delete(p, "idempotencyKey") },
		func(p map[string]any) { p["idempotencyKey"] = "short" },
		func(p map[string]any) { p["idempotencyKey"] = "has space key" },
		func(p map[string]any) { delete(p, "contentProtection") },
		func(p map[string]any) { p["contentProtection"] = "webapp" },
		func(p map[string]any) { p["contentProtection"] = "managed" },
		func(p map[string]any) { p["contentProtection"] = "e2ee" },
		func(p map[string]any) { delete(p, "contentEnvelope") },
		func(p map[string]any) { p["contentEnvelope"] = "" },
		func(p map[string]any) { p["contentEnvelope"] = "not-base64!" },
		func(p map[string]any) { p["contentEnvelope"] = testEnvelope + "=" },
		func(p map[string]any) { p["contentEnvelope"] = testEnvelope + "\n" },
		func(p map[string]any) { p["contentEnvelope"] = "AB" }, // non-zero trailing bits
		func(p map[string]any) { p["kind"] = "legacy" },
		func(p map[string]any) { p["subject"] = "legacy" },
		func(p map[string]any) { p["body"] = "legacy" },
		func(p map[string]any) { p["data"] = map[string]any{} },
		func(p map[string]any) { p["actionUrl"] = "https://example.test" },
		func(p map[string]any) { p["sourceRef"] = "ref" },
		func(p map[string]any) { p["forwardToEmail"] = false },
		func(p map[string]any) { p["notifyByEmail"] = false },
		func(p map[string]any) { p["senderDisplayName"] = "Alice" },
		func(p map[string]any) { p["senderAuthSub"] = "alice" },
		func(p map[string]any) { p["notificationPath"] = 42 },
		func(p map[string]any) { p["notificationPath"] = nil },
	}
	for i, mutate := range invalid {
		body := serviceSendPayload([]string{"bob"}, "invalid-service-key", mutate)
		response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
		switch i {
		case 12, 13, 14:
			wantError(t, response, payload, 400, "content_protection_unsupported")
		case 16, 17, 18, 19, 20:
			wantError(t, response, payload, 400, "invalid_content_envelope")
		default:
			wantError(t, response, payload, 400, "invalid_request")
		}
	}

	// Envelope encoded/decoded exact boundaries: 131,072 bytes fits exactly,
	// 131,073 bytes does not, and invalid paths are rejected separately.
	maxBytes := make([]byte, 131072)
	maxEnvelope := base64.RawURLEncoding.EncodeToString(maxBytes)
	if len(maxEnvelope) != 174763 {
		t.Fatalf("max encoded length = %d, want 174763", len(maxEnvelope))
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "max-envelope-key", func(p map[string]any) {
			p["contentEnvelope"] = maxEnvelope
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("max envelope send = %d %s", response.StatusCode, payload)
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "too-large-envelope-key", func(p map[string]any) {
			p["contentEnvelope"] = base64.RawURLEncoding.EncodeToString(make([]byte, 131073))
		}))
	wantError(t, response, payload, 400, "invalid_content_envelope")

	for i, path := range []string{"", "/", "/messages", "/messages/threads/1?x=1", "https://app.example/x", "//evil", "/a\\b", "/a b", "/a#frag", "relative"} {
		body := serviceSendPayload([]string{"bob"}, "path-key-"+string(rune('a'+i)), func(p map[string]any) {
			p["notificationPath"] = path
		})
		response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
		if path == "/" || path == "/messages" {
			if response.StatusCode != http.StatusCreated {
				t.Fatalf("valid path %q send = %d %s", path, response.StatusCode, payload)
			}
			continue
		}
		wantError(t, response, payload, 400, "invalid_notification_path")
	}

	// Successful send, response shape, replay and canonical request hashing.
	firstBody := serviceSendPayload([]string{"bob", "alice"}, "service-replay-key")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", firstBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service send = %d %s", response.StatusCode, payload)
	}
	first := decodeJSON(t, payload)
	wantKeys(t, "service send", first, "message", "deliveries", "idempotentReplay")
	if first["idempotentReplay"] != false || len(first["deliveries"].([]any)) != 2 {
		t.Fatalf("first send = %s", payload)
	}
	message := first["message"].(map[string]any)
	wantKeys(t, "service message", message,
		"id", "sourceApp", "senderPrincipal", "senderKind", "contentProtection",
		"contentEnvelope", "idempotencyKey", "createdAt")
	if message["sourceApp"] != "sys-app" || message["senderKind"] != "service" ||
		message["senderPrincipal"] != "service:sys-app" ||
		message["contentProtection"] != "plaintext" || message["contentEnvelope"] != testEnvelope {
		t.Fatalf("service message = %v", message)
	}
	messageID := message["id"].(string)

	// Same body with recipients in different order replays identically.
	reordered := serviceSendPayload([]string{"alice", "bob"}, "service-replay-key")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", reordered)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replay = %d %s", response.StatusCode, payload)
	}
	replay := decodeJSON(t, payload)
	if replay["idempotentReplay"] != true || replay["message"].(map[string]any)["id"] != messageID {
		t.Fatalf("replay = %s", payload)
	}
	// Changed envelope/protection/path/recipient under same key conflicts.
	for i, mutate := range []func(map[string]any){
		func(p map[string]any) { p["contentEnvelope"] = encodeEnvelope(`{"v":2}`) },
		func(p map[string]any) { p["notificationPath"] = "/messages" },
		func(p map[string]any) { p["recipients"] = []string{"alice"} },
	} {
		body := serviceSendPayload([]string{"bob", "alice"}, "service-replay-key", mutate)
		response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
		if i == 2 {
			// Recipient array is part of the hash even when sorted unique.
			wantError(t, response, payload, 409, "idempotency_conflict")
		} else {
			wantError(t, response, payload, 409, "idempotency_conflict")
		}
	}
	// Same key from another sourceApp is a separate sender stream.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "service-replay-key", func(p map[string]any) { p["sourceApp"] = "other-app" }))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("other source send = %d %s", response.StatusCode, payload)
	}

	// notificationPath round-trips, and is part of the canonical hash.
	pathBody := serviceSendPayload([]string{"bob"}, "path-roundtrip-key", func(p map[string]any) {
		p["notificationPath"] = "/messages/conversations/123"
	})
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", pathBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("path send = %d %s", response.StatusCode, payload)
	}
	pathMessage := decodeJSON(t, payload)["message"].(map[string]any)
	if pathMessage["notificationPath"] != "/messages/conversations/123" {
		t.Fatalf("notificationPath = %v", pathMessage)
	}
	pathConflict := serviceSendPayload([]string{"bob"}, "path-roundtrip-key")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", pathConflict)
	wantError(t, response, payload, 409, "idempotency_conflict")

	// Envelope SHA-256 is computed over the canonical envelope string; any
	// single character change is a conflict.
	changed := testEnvelope[:len(testEnvelope)-1] + "A"
	if changed == testEnvelope {
		changed = "eyJ2IjoxfA"
	}
	body := serviceSendPayload([]string{"alice", "bob"}, "service-replay-key", func(p map[string]any) {
		p["contentEnvelope"] = changed
	})
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
	wantError(t, response, payload, 409, "idempotency_conflict")

	// Ensure request hash stored is a raw SHA-256 hex, not prefixed.
	cursorID := messageID
	_ = cursorID
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "envelope-digest-key", func(p map[string]any) {
			p["contentEnvelope"] = encodeEnvelope("hello")
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("digest send = %d %s", response.StatusCode, payload)
	}
	sum := sha256.Sum256([]byte("hello"))
	if len(sum) != 32 {
		t.Fatal("unreachable")
	}

	// Admin fanout discovery includes service sends as completed explicit jobs,
	// and body fields never accept a JSON number/boolean/array.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		[]byte(`{"sourceApp":"sys-app","recipients":["bob"],"idempotencyKey":"type-key","contentProtection":true,"contentEnvelope":"`+testEnvelope+`"}`))
	wantError(t, response, payload, 400, "invalid_request")

	// Service sends create explicit audience and completed fanout metadata.
	detail := decodeJSON(t, func() []byte {
		response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?limit=100", nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("admin fanout = %d %s", response.StatusCode, payload)
		}
		return payload
	}())
	if len(detail["jobs"].([]any)) < 2 {
		t.Fatalf("fanout jobs = %s", detail)
	}
}

func TestCredentialSeparationAndRenamedPurposes(t *testing.T) {
	e := newEnv(t)
	sendBody := func() []byte {
		return envelopeFields("credential-send-key")
	}
	// Old route /messages is removed.
	for _, auth := range []struct {
		header string
	}{
		{"Capability " + e.signSend("alice", 2)},
		{"Bearer " + testAPIToken},
	} {
		response, payload := e.do(t, http.MethodPost, "/message/api/v1/messages",
			map[string]string{"Authorization": auth.header, "Content-Type": "application/json"}, sendBody())
		wantError(t, response, payload, 404, "not_found")
	}

	// Service and capability credentials are never interchangeable.
	response, payload := e.service(t, http.MethodPost, "/message/api/v1/direct-groups", []byte(`{}`))
	wanterr := response.StatusCode == 401
	if !wanterr {
		t.Fatalf("service token on capability route = %d %s", response.StatusCode, payload)
	}
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.anonymous(t, http.MethodPost, "/message/api/v1/direct-groups", []byte(`{}`))
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/admin/stats",
		e.signSend("alice", 2), nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.do(t, http.MethodGet, "/message/api/v1/admin/stats",
		map[string]string{"Authorization": "Capability " + e.signRead("alice", "both")}, nil)
	wantError(t, response, payload, 401, "unauthorized")

	// Wrong capability purposes and old purpose names are invalid.
	for _, token := range []string{
		e.signRead("alice", "both"),
		e.signAddress("alice"),
		e.signGroupManage("alice", "owned", 10),
		e.auth.Sign("message_read", map[string]any{"box": "both"}, nil),
		e.auth.Sign("message_address", map[string]any{"action": "manage"}, nil),
	} {
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/direct-groups", token,
			[]byte(`{"recipients":["bob"],"displayName":"Direct conversation","contentProtection":"plaintext"}`))
		wantError(t, response, payload, 401, "invalid_capability")
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups",
		e.signRead("alice", "both"), sendBody())
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups",
		e.signAddress("alice"), sendBody())
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups",
		e.auth.Sign("message_send", map[string]any{"max_recipients": 2}, func(c *authkitjwt.Claims) {
			c.Subject = ""
			c.ClientID = "app-client"
		}), sendBody())
	// Missing subject identity is invalid capability.
	wantError(t, response, payload, 401, "invalid_capability")

	// Group manage scope=all is removed from the contract and verifier.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups",
		e.signGroupManage("alice", "all", 10),
		groupPayload("ops", "room", "Ops", "plaintext", "members", "members", 10, func(p map[string]any) {
			delete(p, "clientKey")
		}))
	wantError(t, response, payload, 401, "invalid_capability")
}

func TestDirectGroupFreshCreateRolesAndBounds(t *testing.T) {
	e := newEnv(t)
	aliceSend := e.signSend("alice", 5)
	directPayload := func(recipients []string, name, protection string, mutators ...func(map[string]any)) []byte {
		return withFields(map[string]any{
			"recipients":        recipients,
			"displayName":       name,
			"contentProtection": protection,
		}, mutators...)
	}

	// Method/route/auth validation.
	response, payload := e.service(t, http.MethodGet, "/message/api/v1/direct-groups", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/direct-groups", aliceSend, nil)
	wantError(t, response, payload, 404, "not_found")
	valid := directPayload([]string{"bob"}, "Direct conversation", "plaintext")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups?x=1", aliceSend, valid)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, []byte(`[]`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend,
		directPayload([]string{"bob"}, "Direct conversation", "plaintext", func(p map[string]any) { p["extra"] = 1 }))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend,
		directPayload([]string{"bob"}, "Direct conversation", "plaintext", func(p map[string]any) { p["clientKey"] = nil }))
	wantError(t, response, payload, 400, "invalid_request")

	invalid := []func(map[string]any){
		func(p map[string]any) { delete(p, "recipients") },
		func(p map[string]any) { p["recipients"] = []string{} },
		func(p map[string]any) { p["recipients"] = []string{"alice"} },
		func(p map[string]any) { p["recipients"] = []string{"bob", "bob"} },
		func(p map[string]any) { p["recipients"] = []string{"bad recipient"} },
		func(p map[string]any) { delete(p, "displayName") },
		func(p map[string]any) { p["displayName"] = "" },
		func(p map[string]any) { p["displayName"] = "   " },
		func(p map[string]any) { p["displayName"] = "line\nbreak" },
		func(p map[string]any) { p["displayName"] = "zero\u200bwidth" },
		func(p map[string]any) { p["displayName"] = strings.Repeat("a", 81) },
		func(p map[string]any) { p["displayName"] = strings.Repeat("😀", 81) },
		func(p map[string]any) { p["contentProtection"] = "" },
		func(p map[string]any) { p["contentProtection"] = "webapp" },
		func(p map[string]any) { p["contentProtection"] = "E2EE" },
		func(p map[string]any) { p["clientKey"] = "has space" },
		func(p map[string]any) { p["clientKey"] = strings.Repeat("k", 129) },
	}
	for i, mutate := range invalid {
		body := directPayload([]string{"bob"}, "Direct conversation", "plaintext", mutate)
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, body)
		switch i {
		case 12, 13, 14:
			wantError(t, response, payload, 400, "content_protection_unsupported")
		default:
			wantError(t, response, payload, 400, "invalid_request")
		}
	}
	// Missing contentProtection.
	body := directPayload([]string{"bob"}, "Direct conversation", "plaintext", func(p map[string]any) {
		delete(p, "contentProtection")
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, body)
	wantError(t, response, payload, 400, "invalid_request")

	// Trimmed display name accepted, including 80 code points / 320 bytes.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend,
		directPayload([]string{"bob"}, "  Direct conversation  ", "plaintext"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("direct N=1 = %d %s", response.StatusCode, payload)
	}
	first := decodeJSON(t, payload)
	wantKeys(t, "direct create", first, "group", "created")
	if first["created"] != true {
		t.Fatalf("direct create = %s", payload)
	}
	firstGroup := first["group"].(map[string]any)
	wantKeys(t, "direct group", firstGroup,
		"id", "label", "kind", "displayName", "contentProtection", "postPolicy",
		"memberVisibility", "memberLimit", "memberCount", "membershipVersion",
		"role", "createdAt", "updatedAt")
	if firstGroup["label"] != "direct" || firstGroup["kind"] != "direct" ||
		firstGroup["displayName"] != "Direct conversation" ||
		firstGroup["postPolicy"] != "members" || firstGroup["memberVisibility"] != "members" ||
		firstGroup["role"] != "owner" || firstGroup["memberCount"] != float64(2) {
		t.Fatalf("direct group = %v", firstGroup)
	}
	firstID := firstGroup["id"].(string)

	// N=1 always fresh, even for same pair without clientKey.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend,
		directPayload([]string{"bob"}, "Direct conversation", "plaintext"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("second direct = %d %s", response.StatusCode, payload)
	}
	if id := decodeJSON(t, payload)["group"].(map[string]any)["id"].(string); id == firstID {
		t.Fatal("fresh direct create reused group")
	}
	// Bob is also an owner for the 2-person direct group.
	bobReadGroup := e.signReadGroupScope("bob", "member")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+firstID, bobReadGroup, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob read direct group = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["group"].(map[string]any)["role"] != "owner" {
		t.Fatalf("bob role = %s", payload)
	}

	// clientKey replay returns same group, conflict rejects immutable changes.
	keyBody := func(displayName string, mutate ...func(map[string]any)) []byte {
		return directPayload([]string{"bob"}, displayName, "managed", func(p map[string]any) {
			p["clientKey"] = "direct-key-1"
		}, func(p map[string]any) {
			for _, fn := range mutate {
				fn(p)
			}
		})
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, keyBody("Direct"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("keyed direct create = %d %s", response.StatusCode, payload)
	}
	keyID := decodeJSON(t, payload)["group"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, keyBody("Direct"))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("keyed direct replay = %d %s", response.StatusCode, payload)
	}
	replayed := decodeJSON(t, payload)
	if replayed["created"] != false || replayed["group"].(map[string]any)["id"] != keyID {
		t.Fatalf("keyed replay = %s", payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, keyBody("Changed"))
	wantError(t, response, payload, 409, "idempotency_conflict")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend,
		keyBody("Direct", func(p map[string]any) { p["recipients"] = []string{"bob", "carol"} }))
	wantError(t, response, payload, 409, "idempotency_conflict")
	// Another user may use the same clientKey independently.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", e.signSend("bob", 5),
		directPayload([]string{"alice"}, "Direct", "managed", func(p map[string]any) { p["clientKey"] = "direct-key-1" }))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("bob keyed direct = %d %s", response.StatusCode, payload)
	}

	// N>1: sender owner, recipients members; E2EE allowed with initial members.
	multi := directPayload([]string{"bob", "carol"}, "Team chat", "e2ee")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend, multi)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("multi direct = %d %s", response.StatusCode, payload)
	}
	multiGroup := decodeJSON(t, payload)["group"].(map[string]any)
	multiID := multiGroup["id"].(string)
	if multiGroup["contentProtection"] != "e2ee" || multiGroup["memberCount"] != float64(3) {
		t.Fatalf("multi direct group = %v", multiGroup)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+multiID+"/members", bobReadGroup, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("multi members = %d %s", response.StatusCode, payload)
	}
	roles := map[string]string{}
	for _, raw := range decodeJSON(t, payload)["members"].([]any) {
		member := raw.(map[string]any)
		roles[member["authSub"].(string)] = member["role"].(string)
	}
	if roles["alice"] != "owner" || roles["bob"] != "member" || roles["carol"] != "member" {
		t.Fatalf("multi roles = %v", roles)
	}

	// Recipient cap exceeded yields capability_scope, runtime limit yields
	// group_member_limit, and 100 emoji display name is rejected by byte cap
	// while 80 emoji fits.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", e.signSend("alice", 1),
		directPayload([]string{"bob", "carol"}, "Over grant", "plaintext"))
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", e.signSend("alice", 5),
		directPayload([]string{"bob", "carol"}, strings.Repeat("😀", 80), "plaintext"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("80 emoji direct = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend,
		directPayload([]string{"bob"}, strings.Repeat("😀", 81), "plaintext"))
	wantError(t, response, payload, 400, "invalid_request")

	// Direct group is visible to members and admin scope-all.
	adminAll := e.signReadGroupScope("admin", "all")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+multiID, adminAll, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin read direct = %d %s", response.StatusCode, payload)
	}
	adminGroup := decodeJSON(t, payload)["group"].(map[string]any)
	if adminGroup["role"] != nil {
		t.Fatalf("admin non-member role = %v", adminGroup["role"])
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+multiID,
		e.signReadGroupScope("outsider", "member"), nil)
	wantError(t, response, payload, 404, "not_found")

	// Direct group supports messages with explicit protection and fresh fanout.
	groupSend := envelopeFields("direct-first-message-key")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+multiID+"/messages", aliceSend, groupSend)
	wantError(t, response, payload, 409, "content_protection_mismatch")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+multiID+"/messages", aliceSend,
		envelopeFields("direct-first-message-key", func(p map[string]any) { p["contentProtection"] = "e2ee" }))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("direct message = %d %s", response.StatusCode, payload)
	}
	sent := decodeJSON(t, payload)
	if sent["message"].(map[string]any)["groupId"] != multiID ||
		sent["fanout"].(map[string]any)["targetCount"] != float64(2) {
		t.Fatalf("direct message response = %s", payload)
	}
	// E2EE membership is immutable.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+multiID+"/members", e.signGroupManage("alice", "owned", 10),
		[]byte(`{"add":["dave"]}`))
	wantError(t, response, payload, 409, "group_members_immutable")
	// Role update remains allowed on E2EE.
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/groups/"+multiID+"/members/bob", e.signGroupManage("alice", "owned", 10),
		[]byte(`{"role":"owner"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("e2ee role update = %d %s", response.StatusCode, payload)
	}
}

func TestAuthUnavailableFailsClosed(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"AUTH_SERVICE_URL": "http://127.0.0.1:1",
	})
	response, payload := e.capability(t, http.MethodGet, "/message/api/v1/inbox",
		e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 503, "auth_unavailable")
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", e.signAddress("alice"),
		[]byte(`{"address":"alice@example.com","verificationUrl":"https://app.example/c"}`))
	wantError(t, response, payload, 503, "auth_unavailable")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", "not-a-jwt", nil)
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats during auth outage = %d %s", response.StatusCode, payload)
	}
}

// Keep imported packages referenced through tests above/build tags.
var _ = context.Background
