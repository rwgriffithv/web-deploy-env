package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func rateLimitInt(t *testing.T, header http.Header, name string) int {
	t.Helper()
	raw := header.Get(name)
	if raw == "" {
		t.Fatalf("missing %s header", name)
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatalf("%s = %q, not an integer", name, raw)
	}
	if value < 1 {
		t.Fatalf("%s = %d, want >= 1", name, value)
	}
	return value
}

func rateLimitedCounter(t *testing.T, e *env) int {
	t.Helper()
	response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d %s", response.StatusCode, payload)
	}
	counters := decodeJSON(t, payload)["counters"].(map[string]any)
	return int(counters["rateLimited"].(float64))
}

func TestRateLimitsSendGlobalReadAddressAndGC(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":           "2",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":    "3",
		"MESSAGE_RATE_LIMIT_READ":           "2",
		"MESSAGE_RATE_LIMIT_ADDRESS":        "2",
		"MESSAGE_RATE_LIMIT_GC":             "1",
		"MESSAGE_RATE_LIMIT_SETTINGS_WRITE": "50",
		"MESSAGE_RATE_LIMIT_WINDOW_SECONDS": "60",
	})
	aliceSend := e.signSend("alice", 2)
	bobSend := e.signSend("bob", 2)
	carolSend := e.signSend("carol", 2)
	send := func(token, key, ip string) (*http.Response, []byte) {
		headers := map[string]string{
			"Authorization":    "Capability " + token,
			"Content-Type":     "application/json",
			"X-Forwarded-For":  ip,
			"CF-Connecting-IP": ip,
			"X-Client-IP":      ip,
		}
		return e.do(t, http.MethodPost, "/message/api/v1/messages", headers,
			sendPayload(t, []string{"bob"}, key))
	}

	response, payload := send(aliceSend, "rl-alice-key-1", "203.0.113.1")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("alice send 1 = %d %s", response.StatusCode, payload)
	}
	if limit := rateLimitInt(t, response.Header, "RateLimit-Limit"); limit != 2 {
		t.Fatalf("send limit = %d, want 2", limit)
	}
	if got := response.Header.Get("RateLimit-Remaining"); got != "1" {
		t.Fatalf("send remaining = %q, want 1", got)
	}
	if reset := rateLimitInt(t, response.Header, "RateLimit-Reset"); reset > 60 {
		t.Fatalf("reset = %d", reset)
	}
	response, payload = send(aliceSend, "rl-alice-key-2", "203.0.113.2")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("alice send 2 = %d %s", response.StatusCode, payload)
	}
	if got := response.Header.Get("RateLimit-Remaining"); got != "0" {
		t.Fatalf("send 2 remaining = %q, want 0", got)
	}
	// Varying client-IP headers never create a new bucket.
	response, payload = send(aliceSend, "rl-alice-key-3", "198.51.100.99")
	wantError(t, response, payload, 429, "rate_limited")
	if got := response.Header.Get("RateLimit-Limit"); got != "2" || response.Header.Get("RateLimit-Remaining") != "0" {
		t.Fatalf("send 429 headers = %v", response.Header)
	}
	retryAfter := rateLimitInt(t, response.Header, "Retry-After")
	if retryAfter > 60 {
		t.Fatalf("Retry-After = %d", retryAfter)
	}

	// Another principal has its own send bucket until the shared global bucket fills.
	response, payload = send(bobSend, "rl-bob-key-1", "203.0.113.1")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("bob send = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("RateLimit-Limit") != "2" || response.Header.Get("RateLimit-Remaining") != "1" {
		t.Fatalf("bob headers = %v", response.Header)
	}
	response, payload = send(carolSend, "rl-carol-key-1", "203.0.113.1")
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("RateLimit-Limit") != "3" || response.Header.Get("RateLimit-Remaining") != "0" {
		t.Fatalf("global limit headers = %v", response.Header)
	}
	rateLimitInt(t, response.Header, "Retry-After")

	if count := rateLimitedCounter(t, e); count != 2 {
		t.Fatalf("rateLimited = %d, want 2", count)
	}

	// Window reset restores the send buckets.
	e.clock = e.clock.Add(61 * time.Second)
	response, payload = send(aliceSend, "rl-alice-key-4", "203.0.113.1")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("alice send after reset = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("RateLimit-Remaining") != "1" {
		t.Fatalf("post-reset remaining = %v", response.Header)
	}

	// Read class keyed by principal; healthz remains exempt.
	aliceRead := e.signRead("alice", "both")
	bobRead := e.signRead("bob", "both")
	for i := 0; i < 2; i++ {
		response, payload = e.do(t, http.MethodGet, "/message/api/v1/inbox",
			map[string]string{
				"Authorization":   "Capability " + aliceRead,
				"X-Forwarded-For": "198.51.100." + strconv.Itoa(i+1),
			}, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("read %d = %d %s", i, response.StatusCode, payload)
		}
		if response.Header.Get("RateLimit-Limit") != "2" {
			t.Fatalf("read limit = %v", response.Header)
		}
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", aliceRead, nil)
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("RateLimit-Remaining") != "0" {
		t.Fatalf("read 429 headers = %v", response.Header)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob read = %d %s", response.StatusCode, payload)
	}
	for i := 0; i < 5; i++ {
		response, _ = e.anonymous(t, http.MethodGet, "/healthz", nil)
		if response.StatusCode != http.StatusOK || response.Header.Get("RateLimit-Limit") != "" {
			t.Fatalf("healthz %d = %d headers %v", i, response.StatusCode, response.Header)
		}
	}

	// Address class shares one bucket across address/preference writes and confirm.
	daveAddr := e.signAddress("dave")
	erinAddr := e.signAddress("erin")
	for i := 0; i < 2; i++ {
		value := i%2 == 0
		body, _ := json.Marshal(map[string]any{"forwardToEmail": value})
		response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/preferences", daveAddr, body)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("address write %d = %d %s", i, response.StatusCode, payload)
		}
		if response.Header.Get("RateLimit-Limit") != "2" {
			t.Fatalf("address limit header = %v", response.Header)
		}
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/preferences", daveAddr, []byte(`{"forwardToEmail":true}`))
	wantError(t, response, payload, 429, "rate_limited")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/preferences", erinAddr, []byte(`{"forwardToEmail":true}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("other principal address write = %d %s", response.StatusCode, payload)
	}

	// GC class with limit 1.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc 1 = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("RateLimit-Limit") != "1" {
		t.Fatalf("gc limit header = %v", response.Header)
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 429, "rate_limited")
	rateLimitInt(t, response.Header, "Retry-After")

	if count := rateLimitedCounter(t, e); count != 5 {
		t.Fatalf("rateLimited = %d, want 5", count)
	}
}

func TestSettingsWriteRateLimitAndGlobalSharedBucket(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SETTINGS_WRITE": "1",
		"MESSAGE_RATE_LIMIT_WINDOW_SECONDS": "60",
	})
	response, payload := e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_send":40}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings patch 1 = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("RateLimit-Limit") != "1" || response.Header.Get("RateLimit-Remaining") != "0" {
		t.Fatalf("settings write headers = %v", response.Header)
	}
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_send":41}`))
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("Retry-After") == "" {
		t.Fatalf("settings 429 headers = %v", response.Header)
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/settings", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings GET after write limit = %d %s", response.StatusCode, payload)
	}
	if rateLimitedCounter(t, e) != 1 {
		t.Fatal("settings write 429 not counted")
	}
	e.clock = e.clock.Add(61 * time.Second)
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_send":42}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings patch after window = %d %s", response.StatusCode, payload)
	}

	// Service and user sends share the send_global bucket.
	shared := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SEND":        "100",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL": "1",
	})
	response, payload = shared.service(t, http.MethodPost, "/message/api/v1/service/messages",
		sendPayload(t, []string{"alice"}, "global-shared-service", func(p map[string]any) { p["sourceApp"] = "sys-app" }))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service send global = %d %s", response.StatusCode, payload)
	}
	response, payload = shared.capability(t, http.MethodPost, "/message/api/v1/messages",
		shared.signSend("alice", 2), sendPayload(t, []string{"bob"}, "global-shared-user"))
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("RateLimit-Limit") != "1" {
		t.Fatalf("global 429 headers = %v", response.Header)
	}
}
