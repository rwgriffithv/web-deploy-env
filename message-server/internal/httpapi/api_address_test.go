package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

func TestAddressWorkflowValidationCooldownConfirmAndPreferences(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_ADDRESS": "1000"})
	alice := e.signAddress("alice")
	bob := e.signAddress("bob")

	response, payload := e.capability(t, http.MethodGet, "/message/api/v1/addresses", alice, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get addresses = %d %s", response.StatusCode, payload)
	}
	initial := decodeJSON(t, payload)
	wantKeys(t, "addressResponse", initial, "address", "verified", "forwardToEmail")
	if initial["address"] != nil || initial["verified"] != false || initial["forwardToEmail"] != false {
		t.Fatalf("initial addresses = %s", payload)
	}

	put := func(token, address, verificationURL string) (*http.Response, []byte, []byte) {
		encoded, err := json.Marshal(map[string]any{"address": address, "verificationUrl": verificationURL})
		if err != nil {
			t.Fatal(err)
		}
		response, payload := e.capability(t, http.MethodPut, "/message/api/v1/addresses", token, encoded)
		return response, payload, encoded
	}

	invalidBodies := []string{
		`{`,
		`{"address":"alice@example.com","verificationUrl":"https://app.example/confirm","extra":true}`,
		`{"address":"alice@example.com","verificationUrl":"https://app.example/confirm"} {}`,
		`[]`,
	}
	for _, body := range invalidBodies {
		response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", alice, []byte(body))
		wantError(t, response, payload, 400, "invalid_json_body")
	}
	// Content type and body limit.
	response, payload = e.do(t, http.MethodPut, "/message/api/v1/addresses",
		map[string]string{"Authorization": "Capability " + alice, "Content-Type": "text/plain"},
		[]byte(`{"address":"alice@example.com","verificationUrl":"https://app.example/confirm"}`))
	wantError(t, response, payload, 415, "unsupported_media_type")
	huge := []byte(`{"address":"alice@example.com","verificationUrl":"https://app.example/confirm","pad":"` +
		strings.Repeat("a", 1024*1024) + `"}`)
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", alice, huge)
	wantError(t, response, payload, 413, "payload_too_large")

	invalidAddresses := []string{
		"", "not-an-email", "Alice <alice@example.com>", "alice@example.com ",
		"alice@", "@example.com", "alice@example.com\r\nBcc: x@example.com",
		strings.Repeat("a", 60) + "@" + strings.Repeat("b", 200) + ".com",
	}
	for _, address := range invalidAddresses {
		response, payload, _ = put(alice, address, "https://app.example/confirm")
		wantError(t, response, payload, 400, "invalid_request")
	}
	invalidURLs := []string{
		"", "/relative", "ftp://app.example/confirm", "https://evil.example/confirm",
		"https://app.example.evil.com/confirm", "https://app.example:8443/confirm",
		"http://app.example/confirm", "https://user:pass@app.example/confirm",
		"https://app.example/" + strings.Repeat("a", 2050), "https://app.example/conf irm",
	}
	for _, verificationURL := range invalidURLs {
		response, payload, _ = put(alice, "alice@example.com", verificationURL)
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Missing fields/null.
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", alice,
		[]byte(`{"address":"alice@example.com"}`))
	wantError(t, response, payload, 400, "invalid_request")

	// Valid write preserves query params, stores a hash (never the token), and
	// records a pending verification job.
	response, payload, _ = put(alice, "alice@example.com", "https://app.example/confirm?source=qa")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put address = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["success"] != true {
		t.Fatalf("put address body = %s", payload)
	}
	address, err := e.server.db.GetAddress(context.Background(), "alice")
	if err != nil || address == nil {
		t.Fatalf("stored address = %+v, %v", address, err)
	}
	if address.Address != "alice@example.com" || address.VerifiedAt != nil ||
		address.VerificationHash == nil || len(*address.VerificationHash) != 64 {
		t.Fatalf("address row = %+v", address)
	}
	jobs, err := e.server.db.ListEmailJobs(context.Background())
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	firstJob := jobs[0]
	if firstJob.Purpose != store.EmailPurposeVerification || firstJob.State != store.EmailStatePending ||
		firstJob.VerificationURL == nil {
		t.Fatalf("verification job = %+v", firstJob)
	}
	parsedJobURL, err := url.Parse(*firstJob.VerificationURL)
	if err != nil {
		t.Fatal(err)
	}
	if parsedJobURL.Scheme != "https" || parsedJobURL.Host != "app.example" ||
		parsedJobURL.Path != "/confirm" || parsedJobURL.Query().Get("source") != "qa" {
		t.Fatalf("verification URL = %s", *firstJob.VerificationURL)
	}
	firstToken := parsedJobURL.Query().Get("token")
	if len(firstToken) < 32 {
		t.Fatalf("verification token = %q", firstToken)
	}
	sum := sha256.Sum256([]byte(firstToken))
	if *address.VerificationHash != hex.EncodeToString(sum[:]) {
		t.Fatal("stored verification hash is not sha256(token)")
	}

	// Immediate resend hits the 60s cooldown and leaves the row unchanged.
	response, payload, _ = put(alice, "alice2@example.com", "https://app.example/confirm")
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("Retry-After") == "" {
		t.Fatal("cooldown 429 missing Retry-After")
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if value := response.Header.Get(header); value != "" {
			t.Fatalf("cooldown 429 set %s=%q", header, value)
		}
	}
	unchanged, _ := e.server.db.GetAddress(context.Background(), "alice")
	if unchanged == nil || unchanged.Address != "alice@example.com" || unchanged.VerificationHash == nil ||
		*unchanged.VerificationHash != *address.VerificationHash {
		t.Fatalf("cooldown changed address: %+v", unchanged)
	}
	statsResponse, statsPayload := e.service(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	if statsResponse.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d %s", statsResponse.StatusCode, statsPayload)
	}
	if decodeJSON(t, statsPayload)["counters"].(map[string]any)["rateLimited"].(float64) < 1 {
		t.Fatalf("cooldown did not increment rateLimited: %s", statsPayload)
	}

	// Confirm validation and binding.
	confirm := func(token, capability string) (*http.Response, []byte) {
		encoded, err := json.Marshal(map[string]any{"token": token})
		if err != nil {
			t.Fatal(err)
		}
		return e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", capability, encoded)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", alice, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", alice, []byte(`{`))
	wantError(t, response, payload, 400, "invalid_json_body")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/addresses/confirm", alice,
		[]byte(`{"token":""}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = confirm(firstToken, bob)
	wantError(t, response, payload, 400, "invalid_verification")
	response, payload = confirm("wrong-token", alice)
	wantError(t, response, payload, 400, "invalid_verification")
	response, payload = confirm(firstToken, alice)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("confirm = %d %s", response.StatusCode, payload)
	}
	response, payload = confirm(firstToken, alice)
	wantError(t, response, payload, 400, "invalid_verification")
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", alice, nil)
	verified := decodeJSON(t, payload)
	if verified["address"] != "alice@example.com" || verified["verified"] != true {
		t.Fatalf("verified addresses = %s", payload)
	}
	confirmed, _ := e.server.db.GetAddress(context.Background(), "alice")
	if confirmed == nil || confirmed.VerifiedAt == nil || confirmed.VerificationHash != nil {
		t.Fatalf("confirmed address row = %+v", confirmed)
	}

	// After cooldown, replacement resets verification and enqueues a new job;
	// the old pending confirmation link stops working.
	e.clock = e.clock.Add(61 * time.Second)
	response, payload, _ = put(alice, "alice2@example.com", "https://app.example/confirm")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace address = %d %s", response.StatusCode, payload)
	}
	jobs, err = e.server.db.ListEmailJobs(context.Background())
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs after replace = %+v, %v", jobs, err)
	}
	oldJob, _ := e.server.db.GetEmailJob(context.Background(), firstJob.ID)
	if oldJob.State != store.EmailStateSkipped || oldJob.SkipReason == nil || *oldJob.SkipReason != "address_changed" {
		t.Fatalf("old verification job = %+v", oldJob)
	}
	var secondJob store.EmailJob
	for _, job := range jobs {
		if job.ID != firstJob.ID {
			secondJob = job
		}
	}
	if secondJob.State != store.EmailStatePending || secondJob.VerificationURL == nil {
		t.Fatalf("new verification job = %+v", secondJob)
	}
	secondURL, err := url.Parse(*secondJob.VerificationURL)
	if err != nil {
		t.Fatal(err)
	}
	secondToken := secondURL.Query().Get("token")
	response, payload = confirm(firstToken, alice)
	wantError(t, response, payload, 400, "invalid_verification")
	replaced, _ := e.server.db.GetAddress(context.Background(), "alice")
	if replaced == nil || replaced.Address != "alice2@example.com" || replaced.VerifiedAt != nil {
		t.Fatalf("replaced address row = %+v", replaced)
	}

	// Token expiry after one hour.
	e.clock = e.clock.Add(3601 * time.Second)
	response, payload = confirm(secondToken, alice)
	wantError(t, response, payload, 400, "invalid_verification")

	// Preferences: strict boolean and uniform response.
	pref := func(body string) (*http.Response, []byte) {
		return e.capability(t, http.MethodPatch, "/message/api/v1/preferences", alice, []byte(body))
	}
	for _, body := range []string{`{}`, `{"forwardToEmail":null}`} {
		response, payload = pref(body)
		wantError(t, response, payload, 400, "invalid_request")
	}
	for _, body := range []string{`{`, `{"forwardToEmail":"true"}`, `{"forwardToEmail":true,"extra":1}`} {
		response, payload = pref(body)
		wantError(t, response, payload, 400, "invalid_json_body")
	}
	response, payload = pref(`{"forwardToEmail":true}`)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("preferences true = %d %s", response.StatusCode, payload)
	}
	prefs := decodeJSON(t, payload)
	wantKeys(t, "preferencesResponse", prefs, "success", "forwardToEmail")
	if prefs["success"] != true || prefs["forwardToEmail"] != true {
		t.Fatalf("preferences = %s", payload)
	}
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", alice, nil)
	if decodeJSON(t, payload)["forwardToEmail"] != true {
		t.Fatalf("preferences not reflected: %s", payload)
	}
	_, payload = pref(`{"forwardToEmail":false}`)
	if decodeJSON(t, payload)["forwardToEmail"] != false {
		t.Fatalf("preferences false = %s", payload)
	}

	// Delete is uniform and idempotent; address disappears.
	for i := 0; i < 2; i++ {
		response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/addresses", alice, nil)
		if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["success"] != true {
			t.Fatalf("delete %d = %d %s", i, response.StatusCode, payload)
		}
	}
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", alice, nil)
	afterDelete := decodeJSON(t, payload)
	if afterDelete["address"] != nil || afterDelete["verified"] != false {
		t.Fatalf("address after delete = %s", payload)
	}
}

func TestAddressEmailDisabledAndForwardStates(t *testing.T) {
	disabled := newEnvWith(t, map[string]string{
		"MESSAGE_SMTP_HOST": "<unset>",
		"MESSAGE_SMTP_FROM": "<unset>",
	})
	alice := disabled.signAddress("alice")
	response, payload := disabled.capability(t, http.MethodPut, "/message/api/v1/addresses", alice,
		[]byte(`{"address":"alice@example.com","verificationUrl":"https://app.example/confirm"}`))
	wantError(t, response, payload, 409, "email_disabled")
	if address, err := disabled.server.db.GetAddress(context.Background(), "alice"); err != nil || address != nil {
		t.Fatalf("address written while SMTP disabled: %+v %v", address, err)
	}
	// Invalid fields still fail validation before the disabled check.
	response, payload = disabled.capability(t, http.MethodPut, "/message/api/v1/addresses", alice,
		[]byte(`{"address":"not-an-email","verificationUrl":"https://app.example/confirm"}`))
	wantError(t, response, payload, 400, "invalid_request")
	// Preferences remain usable without SMTP.
	response, payload = disabled.capability(t, http.MethodPatch, "/message/api/v1/preferences", alice,
		[]byte(`{"forwardToEmail":true}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("preferences without SMTP = %d %s", response.StatusCode, payload)
	}

	// A verified address + preference with SMTP disabled records forward jobs as
	// skipped(email_disabled); inbox delivery still succeeds.
	now := disabled.clock.Unix()
	if _, _, err := disabled.server.db.UpsertAddressAndEnqueueVerification(context.Background(), store.AddressUpsertInput{
		AuthSub: "bob", Address: "bob@example.com", VerificationHash: "bob-hash",
		VerificationURL: "https://app.example/confirm?token=x", Now: now, ExpiresAt: now + 3600,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := disabled.server.db.ConfirmAddress(context.Background(), "bob", "bob-hash", now+1); err != nil || !ok {
		t.Fatalf("seed confirm = %v %v", ok, err)
	}
	if err := disabled.server.db.SetPreference(context.Background(), "bob", true, now+1); err != nil {
		t.Fatal(err)
	}
	disabledSend := disabled.signSend("alice", 2)
	body := sendPayload(t, []string{"bob"}, "forward-disabled-key", func(p map[string]any) {
		p["forwardToEmail"] = true
	})
	response, payload = disabled.capability(t, http.MethodPost, "/message/api/v1/messages", disabledSend, body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("send with email disabled = %d %s", response.StatusCode, payload)
	}
	sent := decodeJSON(t, payload)
	messageID := sent["message"].(map[string]any)["id"].(string)
	response, payload = disabled.capability(t, http.MethodGet, "/message/api/v1/outbox/"+messageID,
		disabled.signRead("alice", "outbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox detail = %d %s", response.StatusCode, payload)
	}
	detail := decodeJSON(t, payload)
	jobs := detail["emailJobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("forward jobs = %v", detail["emailJobs"])
	}
	job := jobs[0].(map[string]any)
	if job["state"] != "skipped" || job["skipReason"] != "email_disabled" {
		t.Fatalf("skipped job = %v", job)
	}
	for _, hidden := range []string{"toAddress", "verificationUrl", "claimToken"} {
		if _, present := job[hidden]; present {
			t.Fatalf("email job leaked %s: %v", hidden, job)
		}
	}
	// Bob can still read the inbox item.
	response, payload = disabled.capability(t, http.MethodGet, "/message/api/v1/inbox",
		disabled.signRead("bob", "inbox"), nil)
	if response.StatusCode != http.StatusOK || len(decodeJSON(t, payload)["items"].([]any)) != 1 {
		t.Fatalf("inbox after skipped email = %d %s", response.StatusCode, payload)
	}

	// With SMTP configured, forward jobs are pending and still hide internals.
	enabled := newEnv(t)
	now = enabled.clock.Unix()
	if _, _, err := enabled.server.db.UpsertAddressAndEnqueueVerification(context.Background(), store.AddressUpsertInput{
		AuthSub: "bob", Address: "bob@example.com", VerificationHash: "bob-hash",
		VerificationURL: "https://app.example/confirm?token=x", Now: now, ExpiresAt: now + 3600,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := enabled.server.db.ConfirmAddress(context.Background(), "bob", "bob-hash", now+1); err != nil || !ok {
		t.Fatalf("seed confirm = %v %v", ok, err)
	}
	if err := enabled.server.db.SetPreference(context.Background(), "bob", true, now+1); err != nil {
		t.Fatal(err)
	}
	body = sendPayload(t, []string{"bob"}, "forward-pending-key", func(p map[string]any) {
		p["forwardToEmail"] = true
		p["subject"] = "Forwarded subject"
		p["body"] = "Forwarded body"
	})
	response, payload = enabled.capability(t, http.MethodPost, "/message/api/v1/messages", enabled.signSend("alice", 2), body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("send forward pending = %d %s", response.StatusCode, payload)
	}
	messageID = decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)
	response, payload = enabled.capability(t, http.MethodGet, "/message/api/v1/outbox/"+messageID,
		enabled.signRead("alice", "outbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox detail = %d %s", response.StatusCode, payload)
	}
	job = decodeJSON(t, payload)["emailJobs"].([]any)[0].(map[string]any)
	if job["state"] != "pending" || job["purpose"] != "forward" {
		t.Fatalf("pending forward job = %v", job)
	}
	for _, hidden := range []string{"toAddress", "verificationUrl", "claimToken"} {
		if _, present := job[hidden]; present {
			t.Fatalf("pending email job leaked %s: %v", hidden, job)
		}
	}
}

var _ = time.Second
