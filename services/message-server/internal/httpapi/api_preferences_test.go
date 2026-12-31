package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func TestNotificationPreferencesStrictApiAndDefaults(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_ADDRESS": "1000", "MESSAGE_RATE_LIMIT_READ": "1000"})
	aliceAddr := e.signAddress("alice")

	// Auth/method/purpose checks.
	response, payload := e.anonymous(t, http.MethodGet, "/message/api/v1/preferences", nil)
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences",
		e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/preferences", aliceAddr, []byte(`{}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences?x=1", aliceAddr, nil)
	wantError(t, response, payload, 400, "invalid_request")

	// Absent row defaults: all enabled, empty canonical arrays.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get preferences = %d %s", response.StatusCode, payload)
	}
	result := decodeJSON(t, payload)
	wantKeys(t, "preferences", result, "success", "preferences")
	if result["success"] != true {
		t.Fatalf("preferences success = %s", payload)
	}
	prefs := result["preferences"].(map[string]any)
	wantKeys(t, "preferences object", prefs,
		"direct", "group", "thread", "mutedDirect", "mutedGroup", "mutedThread")
	if prefs["direct"] != true || prefs["group"] != true || prefs["thread"] != true {
		t.Fatalf("default toggles = %v", prefs)
	}
	for _, key := range []string{"mutedDirect", "mutedGroup", "mutedThread"} {
		if list, ok := prefs[key].([]any); !ok || len(list) != 0 {
			t.Fatalf("%s = %v, want []", key, prefs[key])
		}
	}

	// PUT requires all six fields, exact types, no null/unknown/duplicates.
	valid := func() map[string]any {
		return map[string]any{
			"direct": false, "group": true, "thread": false,
			"mutedDirect": []string{"zoe", "alice", "bob"},
			"mutedGroup":  []string{},
			"mutedThread": []string{"carol"},
		}
	}
	jsonBad := func(v any) string { return string(mustJSON(v)) }
	badBodies := []string{
		`{}`,
		jsonBad(map[string]any{"direct": true, "group": true, "thread": true}),
		jsonBad(func() map[string]any { p := valid(); delete(p, "mutedThread"); return p }()),
		jsonBad(func() map[string]any { p := valid(); p["extra"] = 1; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["direct"] = nil; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["direct"] = "true"; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = nil; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = "bob"; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = []any{1}; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = []string{"bob", "bob"}; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = []string{""}; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = []string{"bad sender"}; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = []string{"bad\nsender"}; return p }()),
		jsonBad(func() map[string]any { p := valid(); p["mutedDirect"] = []string{strings.Repeat("a", 129)}; return p }()),
		jsonBad(func() map[string]any {
			p := valid()
			list := make([]string, 501)
			for i := range list {
				list[i] = "user" + strings.Repeat("x", 4) + string(rune('a'+i%26)) + strings.Repeat("y", 4-i/26%5)
			}
			// Ensure unique entries.
			for i := range list {
				list[i] = "u" + strings.Repeat("x", 3) + string(rune('A'+i/26)) + string(rune('a'+i%26))
			}
			p["mutedDirect"] = list
			return p
		}()),
		`{"direct":true,"direct":false,"group":true,"thread":true,"mutedDirect":[],"mutedGroup":[],"mutedThread":[]}`,
		`{`,
	}
	for i, raw := range badBodies {
		response, payload = e.capability(t, http.MethodPut, "/message/api/v1/preferences", aliceAddr, []byte(raw))
		if raw == `{` {
			wantError(t, response, payload, 400, "invalid_json_body")
		} else {
			if response.StatusCode != 400 {
				t.Fatalf("bad prefs %d = %d %s", i, response.StatusCode, payload)
			}
			wantError(t, response, payload, 400, "invalid_request")
		}
	}

	// PUT canonicalizes arrays by UTF-8 byte sort and returns stored shape.
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/preferences", aliceAddr,
		mustJSON(valid()))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put preferences = %d %s", response.StatusCode, payload)
	}
	stored := decodeJSON(t, payload)["preferences"].(map[string]any)
	if stored["direct"] != false || stored["group"] != true || stored["thread"] != false {
		t.Fatalf("stored toggles = %v", stored)
	}
	wantOrder := []string{"alice", "bob", "zoe"}
	for i, raw := range stored["mutedDirect"].([]any) {
		if raw != wantOrder[i] {
			t.Fatalf("canonical mutedDirect = %v", stored["mutedDirect"])
		}
	}
	if stuck := stored["mutedThread"].([]any); len(stuck) != 1 || stuck[0] != "carol" {
		t.Fatalf("mutedThread = %v", stored["mutedThread"])
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get preferences = %d %s", response.StatusCode, payload)
	}
	got := decodeJSON(t, payload)["preferences"].(map[string]any)
	if got["direct"] != false || got["mutedDirect"].([]any)[0] != "alice" {
		t.Fatalf("get stored preferences = %v", got)
	}

	// Full replacement (not merge) and last-write-wins.
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/preferences", aliceAddr,
		mustJSON(map[string]any{
			"direct": true, "group": false, "thread": false,
			"mutedDirect": []string{"bob"}, "mutedGroup": []string{"zoe"}, "mutedThread": []string{"bob"},
		}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace preferences = %d %s", response.StatusCode, payload)
	}
	replaced := decodeJSON(t, payload)["preferences"].(map[string]any)
	if replaced["direct"] != true || replaced["group"] != false ||
		len(replaced["mutedDirect"].([]any)) != 1 ||
		len(replaced["mutedGroup"].([]any)) != 1 ||
		replaced["mutedDirect"].([]any)[0] != "bob" ||
		replaced["mutedGroup"].([]any)[0] != "zoe" {
		t.Fatalf("replacement = %v", replaced)
	}
	// 500 valid entries and max 128 rune entries accepted.
	entries := make([]string, 500)
	for i := range entries {
		entries[i] = "u" + string(rune('A'+i/26)) + string(rune('a'+i%26)) + strings.Repeat("x", 2)
	}
	entries[499] = strings.Repeat("é", 128)
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/preferences", aliceAddr,
		mustJSON(map[string]any{
			"direct": true, "group": true, "thread": true,
			"mutedDirect": entries, "mutedGroup": []string{}, "mutedThread": []string{},
		}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("max preferences = %d %s", response.StatusCode, payload)
	}
	if len(decodeJSON(t, payload)["preferences"].(map[string]any)["mutedDirect"].([]any)) != 500 {
		t.Fatal("max mute entries not stored")
	}

	// No user existence lookup: arbitrary/nonexistent subjects can store/get.
	nobodyAddr := e.signAddress("never-seen-before")
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/preferences", nobodyAddr,
		mustJSON(map[string]any{
			"direct": true, "group": true, "thread": true,
			"mutedDirect": []string{}, "mutedGroup": []string{}, "mutedThread": []string{},
		}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("nonexistent subject prefs = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences", nobodyAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("nonexistent subject get = %d %s", response.StatusCode, payload)
	}
}

func TestAddressLifecycleCooldownConfirmAndPreferencePreservation(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_ADDRESS": "1000", "MESSAGE_RATE_LIMIT_READ": "1000"})
	aliceAddr := e.signAddress("alice")

	response, payload := e.capability(t, http.MethodGet, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get address = %d %s", response.StatusCode, payload)
	}
	empty := decodeJSON(t, payload)
	wantKeys(t, "empty address", empty, "address", "verified")
	if empty["address"] != nil || empty["verified"] != false {
		t.Fatalf("empty address = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses?x=1", aliceAddr, nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.anonymous(t, http.MethodGet, "/message/api/v1/addresses", nil)
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses",
		e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/addresses", aliceAddr, []byte(`{}`))
	wantError(t, response, payload, 404, "not_found")

	// Store recipient preferences before address setup.
	prefsBody := mustJSON(map[string]any{
		"direct": false, "group": true, "thread": false,
		"mutedDirect": []string{"zoe", "bob"}, "mutedGroup": []string{"carol"}, "mutedThread": []string{},
	})
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/preferences", aliceAddr, prefsBody)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put prefs = %d %s", response.StatusCode, payload)
	}

	// PUT validation.
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", aliceAddr, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	invalidBodies := []string{
		`{"address":"alice@example.com","verificationUrl":"https://app.example/verify","extra":1}`,
		`{"address":null,"verificationUrl":"https://app.example/verify"}`,
		`{"address":"not-an-email","verificationUrl":"https://app.example/verify"}`,
		`{"address":"a@example.com","verificationUrl":"not-a-url"}`,
		`{"address":"a@example.com","verificationUrl":"https://evil.example/verify"}`,
		`{"address":"a@example.com","verificationUrl":"https://user@app.example/verify"}`,
		`{"address":"a@example.com","verificationUrl":"http://app.example/verify"}`,
		`{"address":"` + strings.Repeat("a", 250) + `@example.com","verificationUrl":"https://app.example/verify"}`,
		`{"address":"a@example.com","verificationUrl":"https://app.example/` + strings.Repeat("a", 2049) + `"}`,
	}
	for _, raw := range invalidBodies {
		response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", aliceAddr, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Verification URL with query is valid (existing token param replaced).
	urlWithQuery := "https://app.example/verify?source=profile"
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", aliceAddr,
		mustJSON(map[string]any{"address": "alice@example.com", "verificationUrl": urlWithQuery}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put address = %d %s", response.StatusCode, payload)
	}
	// Immediate resend hits cooldown.
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", aliceAddr,
		mustJSON(map[string]any{"address": "alice@example.com", "verificationUrl": urlWithQuery}))
	if response.StatusCode != 429 {
		t.Fatalf("cooldown upsert = %d %s", response.StatusCode, payload)
	}
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("Retry-After") == "" {
		t.Fatalf("cooldown missing Retry-After: %v", response.Header)
	}
	// Address stored (unverified) and verification job queued.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("pending address = %d %s", response.StatusCode, payload)
	}
	gotAddr := decodeJSON(t, payload)
	if gotAddr["address"] != "alice@example.com" || gotAddr["verified"] != false {
		t.Fatalf("pending address = %v", gotAddr)
	}
	jobs, _, err := e.server.db.ListEmailJobs(context.Background(), store.EmailJobListFilter{State: "all", Limit: 100})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("verification jobs = %+v, %v", jobs, err)
	}
	verificationURL := ""
	if jobs[0].VerificationURL != nil {
		verificationURL = *jobs[0].VerificationURL
	}
	parsedURL, err := url.Parse(verificationURL)
	if err != nil {
		t.Fatalf("verification url %q: %v", verificationURL, err)
	}
	token := parsedURL.Query().Get("token")
	source := parsedURL.Query().Get("source")
	if token == "" || source != "profile" || parsedURL.Host != "app.example" {
		t.Fatalf("verification url = %q", verificationURL)
	}

	// Confirm body validation.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", aliceAddr, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	for _, raw := range []string{
		`{"token":null}`, `{"token":1}`, `{"token":""}`,
		`{"token":"` + token + `","extra":1}`, `{"token":"` + strings.Repeat("a", 1025) + `"}`,
	} {
		response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", aliceAddr, []byte(raw))
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", aliceAddr,
		[]byte(`{"token":"wrong-token"}`))
	wantError(t, response, payload, 400, "invalid_verification")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", aliceAddr,
		mustJSON(map[string]any{"token": token}))
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["success"] != true {
		t.Fatalf("confirm = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", aliceAddr,
		mustJSON(map[string]any{"token": token}))
	wantError(t, response, payload, 400, "invalid_verification")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["verified"] != true {
		t.Fatalf("verified address = %d %s", response.StatusCode, payload)
	}

	// Preferences preserved across verification, replacement, removal, reverify.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("prefs get = %d %s", response.StatusCode, payload)
	}
	gotPrefs := decodeJSON(t, payload)["preferences"].(map[string]any)
	if gotPrefs["direct"] != false || gotPrefs["thread"] != false ||
		len(gotPrefs["mutedDirect"].([]any)) != 2 ||
		gotPrefs["mutedDirect"].([]any)[0] != "bob" ||
		gotPrefs["mutedDirect"].([]any)[1] != "zoe" {
		t.Fatalf("prefs after verify = %v", gotPrefs)
	}

	// Advance past cooldown and replace address; old pending job skipped and
	// preferences persist.
	e.clock = e.clock.Add(61 * time.Second)
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", aliceAddr,
		mustJSON(map[string]any{"address": "alice2@example.com", "verificationUrl": "https://app.example/verify"}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace address = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replaced address = %d %s", response.StatusCode, payload)
	}
	replaced := decodeJSON(t, payload)
	if replaced["address"] != "alice2@example.com" || replaced["verified"] != false {
		t.Fatalf("replaced address = %v", replaced)
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["success"] != true {
		t.Fatalf("delete address = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("repeat delete = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("removed address = %d %s", response.StatusCode, payload)
	}
	removed := decodeJSON(t, payload)
	if removed["address"] != nil || removed["verified"] != false {
		t.Fatalf("removed address = %v", removed)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("prefs after removal = %d %s", response.StatusCode, payload)
	}
	after := decodeJSON(t, payload)["preferences"].(map[string]any)
	if after["direct"] != false || after["thread"] != false ||
		len(after["mutedDirect"].([]any)) != 2 ||
		after["mutedGroup"].([]any)[0] != "carol" {
		t.Fatalf("prefs after removal = %v", after)
	}
	// Re-verify new address after cooldown; preferences still preserved.
	e.clock = e.clock.Add(61 * time.Second)
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", aliceAddr,
		mustJSON(map[string]any{"address": "alice3@example.com", "verificationUrl": "https://app.example/verify"}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("reverify address = %d %s", response.StatusCode, payload)
	}
	jobs, _, _ = e.server.db.ListEmailJobs(context.Background(), store.EmailJobListFilter{State: "all", Limit: 100})
	var pendingJobID, newToken string
	for _, job := range jobs {
		if job.AuthSub == "alice" && job.State == "pending" && job.Purpose == "verification" {
			pendingJobID = job.ID
			parsed, _ := url.Parse(*job.VerificationURL)
			newToken = parsed.Query().Get("token")
		}
	}
	if pendingJobID == "" || newToken == "" {
		t.Fatalf("reverify pending job missing: %+v", jobs)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", aliceAddr,
		mustJSON(map[string]any{"token": newToken}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("reconfirm = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/preferences", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("prefs after reverify = %d %s", response.StatusCode, payload)
	}
	finalPrefs := decodeJSON(t, payload)["preferences"].(map[string]any)
	if finalPrefs["direct"] != false || finalPrefs["mutedGroup"].([]any)[0] != "carol" {
		t.Fatalf("prefs after reverify = %v", finalPrefs)
	}
}

func TestAddressDisabledAndEmailOff(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_SMTP_HOST":          "<unset>",
		"MESSAGE_SMTP_PORT":          "<unset>",
		"MESSAGE_SMTP_FROM":          "<unset>",
		"MESSAGE_SMTP_TLS":           "<unset>",
		"MESSAGE_RATE_LIMIT_ADDRESS": "1000",
	})
	aliceAddr := e.signAddress("alice")
	response, payload := e.capability(t, http.MethodPut, "/message/api/v1/addresses", aliceAddr,
		mustJSON(map[string]any{"address": "alice@example.com", "verificationUrl": "https://app.example/verify"}))
	wantError(t, response, payload, 409, "email_disabled")
	// GET still works and reports empty; delete works.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("address get with email disabled = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/addresses", aliceAddr, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("address delete with email disabled = %d %s", response.StatusCode, payload)
	}
}
