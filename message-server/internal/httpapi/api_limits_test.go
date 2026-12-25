package httpapi

import (
	"net/http"
	"testing"
)

func TestRateLimitsPerPrincipalGlobalAndRetryAfter(t *testing.T) {
	// Per-principal send bucket.
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":        "1",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL": "100",
	})
	e.serviceSend(t, "app-a", []string{"bob"}, "limit-send-key-1")
	response, payload := e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "limit-send-key-2", func(p map[string]any) {
			p["sourceApp"] = "app-a"
		}))
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("Retry-After") == "" {
		t.Fatalf("send rate refusal missing Retry-After: %v", response.Header)
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := response.Header.Get(header); got != "" {
			t.Fatalf("send rate refusal returned legacy %s: %q", header, got)
		}
	}
	// Another principal has its own per-principal bucket.
	e.serviceSend(t, "app-b", []string{"bob"}, "limit-send-key-3")

	// Shared global send bucket across principals.
	eGlobal := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":        "100",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL": "1",
	})
	eGlobal.serviceSend(t, "app-a", []string{"bob"}, "limit-global-key-1")
	response, payload = eGlobal.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "limit-global-key-2", func(p map[string]any) {
			p["sourceApp"] = "app-b"
		}))
	wantError(t, response, payload, 429, "rate_limited")

	// Read bucket is per principal.
	r := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_READ": "1", "MESSAGE_RATE_LIMIT_ADDRESS": "1"})
	aliceRead := r.signRead("alice", "inbox")
	response, payload = r.capability(t, http.MethodGet, "/message/api/v1/inbox", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("first read = %d %s", response.StatusCode, payload)
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := response.Header.Get(header); got != "" {
			t.Fatalf("successful read returned legacy %s: %q", header, got)
		}
	}
	response, payload = r.capability(t, http.MethodGet, "/message/api/v1/inbox", aliceRead, nil)
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("Retry-After") == "" {
		t.Fatalf("read refusal missing Retry-After: %v", response.Header)
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := response.Header.Get(header); got != "" {
			t.Fatalf("read refusal returned legacy %s: %q", header, got)
		}
	}
	response, payload = r.capability(t, http.MethodGet, "/message/api/v1/inbox", r.signRead("bob", "inbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("other principal read = %d %s", response.StatusCode, payload)
	}
	// Preferences write uses the address bucket; address GET uses read.
	response, payload = r.capability(t, http.MethodPut, "/message/api/v1/preferences", r.signAddress("alice"),
		mustJSON(map[string]any{
			"direct": true, "group": true, "thread": true,
			"mutedDirect": []string{}, "mutedGroup": []string{}, "mutedThread": []string{},
		}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("first prefs write = %d %s", response.StatusCode, payload)
	}
	response, payload = r.capability(t, http.MethodPut, "/message/api/v1/preferences", r.signAddress("alice"),
		mustJSON(map[string]any{
			"direct": true, "group": true, "thread": true,
			"mutedDirect": []string{}, "mutedGroup": []string{}, "mutedThread": []string{},
		}))
	wantError(t, response, payload, 429, "rate_limited")

	// Group send uses the separate group-send bucket and sender retry uses the
	// send bucket.
	g := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":              "100",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":       "100",
		"MESSAGE_RATE_LIMIT_GROUP_MANAGE":      "100",
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "100",
	})
	group := g.createGroup(t, g.signGroupManage("alice", "owned", 10),
		groupPayload("limited", "room", "Limited", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	aliceSend := g.signSend("alice", 10)
	g.sendGroup(t, aliceSend, group["id"].(string), envelopeFields("group-limit-key-1"))
	response, payload = g.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+group["id"].(string)+"/messages", aliceSend,
		envelopeFields("group-limit-key-2"))
	wantError(t, response, payload, 429, "rate_limited")

	// Settings writes and GC use their own service-token buckets.
	s := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SETTINGS_WRITE": "1",
		"MESSAGE_RATE_LIMIT_GC":             "1",
	})
	response, payload = s.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_read":100}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("first settings write = %d %s", response.StatusCode, payload)
	}
	response, payload = s.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_read":101}`))
	wantError(t, response, payload, 429, "rate_limited")
	response, payload = s.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("first gc = %d %s", response.StatusCode, payload)
	}
	response, payload = s.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 429, "rate_limited")
}

func TestFanoutAdmissionErrorSplit(t *testing.T) {
	// Per-principal pending-job cap is a terminal caller quota.
	perPrincipal := newEnvWith(t, map[string]string{
		"MESSAGE_FANOUT_MAX_PENDING_JOBS_PER_PRINCIPAL": "1",
		"MESSAGE_FANOUT_MAX_PENDING_DELIVERIES":         "1000",
	})
	group := perPrincipal.createGroup(t, perPrincipal.signGroupManage("alice", "owned", 10),
		groupPayload("perprincipal", "room", "Per principal", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	aliceSend := perPrincipal.signSend("alice", 10)
	perPrincipal.sendGroup(t, aliceSend, group["id"].(string), envelopeFields("fanout-principal-key-1"))
	response, payload := perPrincipal.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+group["id"].(string)+"/messages", aliceSend,
		envelopeFields("fanout-principal-key-2"))
	wantError(t, response, payload, 429, "fanout_backlog_full")
	if response.Header.Get("Retry-After") != "" {
		t.Fatalf("terminal per-principal backlog returned Retry-After: %v", response.Header)
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := response.Header.Get(header); got != "" {
			t.Fatalf("fanout refusal returned legacy %s: %q", header, got)
		}
	}

	// Shared pending-delivery capacity is a retryable service condition without
	// a misleading bounded delay.
	shared := newEnvWith(t, map[string]string{
		"MESSAGE_FANOUT_MAX_PENDING_JOBS_PER_PRINCIPAL": "10",
		"MESSAGE_FANOUT_MAX_PENDING_DELIVERIES":         "1",
	})
	sharedGroup := shared.createGroup(t, shared.signGroupManage("alice", "owned", 10),
		groupPayload("shared", "room", "Shared", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob", "carol"}
		}))["group"].(map[string]any)
	response, payload = shared.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+sharedGroup["id"].(string)+"/messages", shared.signSend("alice", 10),
		envelopeFields("fanout-shared-key-1"))
	wantError(t, response, payload, 503, "fanout_capacity_exhausted")
	if response.Header.Get("Retry-After") != "" {
		t.Fatalf("unbounded shared capacity returned Retry-After: %v", response.Header)
	}
}
