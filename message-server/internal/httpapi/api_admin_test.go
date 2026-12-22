package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

func TestAdminStatsSettingsAndEmailRetry(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_SETTINGS_WRITE": "1000",
	})
	response, payload := e.anonymous(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.do(t, http.MethodGet, "/message/api/v1/admin/stats",
		map[string]string{"Authorization": "Bearer wrong"}, nil)
	wantError(t, response, payload, 401, "unauthorized")

	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d %s", response.StatusCode, payload)
	}
	stats := decodeJSON(t, payload)
	wantKeys(t, "stats", stats, "uptimeSeconds", "counters", "storage", "emailJobs")
	counters := stats["counters"].(map[string]any)
	wantKeys(t, "counters", counters, "requests", "rateLimited")
	if counters["requests"].(float64) < 1 {
		t.Fatalf("requests counter = %v", counters["requests"])
	}
	storage := stats["storage"].(map[string]any)
	wantKeys(t, "storage", storage,
		"messages", "deliveries", "unread", "read", "archived", "softDeleted",
		"addresses", "tombstones", "preferences")
	emailJobs := stats["emailJobs"].(map[string]any)
	wantKeys(t, "emailJobs", emailJobs, "pending", "sending", "sent", "failed", "skipped")
	if stats["uptimeSeconds"].(float64) < 0 {
		t.Fatalf("uptime = %v", stats["uptimeSeconds"])
	}

	// Settings GET exposes values and definitions.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/settings", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get settings = %d %s", response.StatusCode, payload)
	}
	list := decodeJSON(t, payload)
	wantKeys(t, "settingsList", list, "settings", "definitions")
	values := list["settings"].(map[string]any)
	if values["rate_limit_send"] != float64(30) || values["delivery_max_age_days"] != float64(0) {
		t.Fatalf("default settings = %v", values)
	}
	defs := list["definitions"].([]any)
	if len(defs) != 36 {
		t.Fatalf("definitions = %d, want 36", len(defs))
	}
	def := defs[0].(map[string]any)
	for _, key := range []string{"key", "label", "default", "min", "max"} {
		if _, ok := def[key]; !ok {
			t.Fatalf("definition missing %s: %v", key, def)
		}
	}

	// Valid settings PATCH persists to SQLite and memory.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_send":"45","delivery_max_age_days":3}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch settings = %d %s", response.StatusCode, payload)
	}
	updated := decodeJSON(t, payload)
	wantKeys(t, "settingsUpdate", updated, "settings")
	if updated["settings"].(map[string]any)["rate_limit_send"] != float64(45) ||
		updated["settings"].(map[string]any)["delivery_max_age_days"] != float64(3) {
		t.Fatalf("updated settings = %s", payload)
	}
	if e.server.settings.Get("rate_limit_send") != 45 {
		t.Fatalf("live setting = %d", e.server.settings.Get("rate_limit_send"))
	}
	reloaded, err := settings.New(context.Background(), e.server.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Get("rate_limit_send") != 45 || reloaded.Get("delivery_max_age_days") != 3 {
		t.Fatal("settings update did not persist in SQLite")
	}

	// invalid_setting cases.
	invalidSettings := []string{
		`{}`,
		`{"unknown_key":1}`,
		`{"rate_limit_send":0}`,
		`{"rate_limit_send":100001}`,
		`{"rate_limit_send":true}`,
		`{"rate_limit_send":"nope"}`,
		`{"rate_limit_send":20,"unknown_key":1}`,
	}
	for _, body := range invalidSettings {
		response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings", []byte(body))
		wantError(t, response, payload, 400, "invalid_setting")
	}
	if e.server.settings.Get("rate_limit_send") != 45 {
		t.Fatalf("invalid patch changed live setting: %d", e.server.settings.Get("rate_limit_send"))
	}
	for _, body := range []string{`{`, `[]`, `null`, `{"rate_limit_send":1} {}`} {
		response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings", []byte(body))
		wantError(t, response, payload, 400, "invalid_json_body")
	}
	response, payload = e.do(t, http.MethodPatch, "/message/api/v1/admin/settings",
		map[string]string{"Authorization": "Bearer " + testAPIToken, "Content-Type": "text/plain"},
		[]byte(`{"rate_limit_send":50}`))
	wantError(t, response, payload, 415, "unsupported_media_type")
	huge := `{"rate_limit_send":50,"pad":"` + strings.Repeat("a", 1024*1024) + `"}`
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings", []byte(huge))
	wantError(t, response, payload, 413, "payload_too_large")

	// Admin email retry: pending -> invalid_email_state; failed -> pending reset.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/missing-job/retry", nil)
	wantError(t, response, payload, 404, "not_found")
	now := e.clock.Unix()
	if _, _, err := e.server.db.UpsertAddressAndEnqueueVerification(context.Background(), store.AddressUpsertInput{
		AuthSub: "bob", Address: "bob@example.com", VerificationHash: "bob-hash",
		VerificationURL: "https://app.example/confirm?token=x", Now: now, ExpiresAt: now + 3600,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.server.db.ConfirmAddress(context.Background(), "bob", "bob-hash", now+1); err != nil || !ok {
		t.Fatalf("confirm seed = %v %v", ok, err)
	}
	if err := e.server.db.SetPreference(context.Background(), "bob", true, now+1); err != nil {
		t.Fatal(err)
	}
	sent := e.capabilitySend(t, "alice", []string{"bob"}, "admin-retry-send-key", func(p map[string]any) {
		p["forwardToEmail"] = true
	})
	messageID := sent["message"].(map[string]any)["id"].(string)
	jobs, err := e.server.db.GetEmailJobsForMessage(context.Background(), messageID)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	jobID := jobs[0].ID
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+jobID+"/retry", nil)
	wantError(t, response, payload, 409, "invalid_email_state")

	claimed, err := e.server.db.ClaimNextEmailJob(context.Background(), now+2,
		store.EmailLimits{LeaseSeconds: 120}, true)
	if err != nil || claimed == nil || claimed.ID != jobID {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if _, err := e.server.db.RetryOrFailEmailJob(context.Background(), jobID, *claimed.ClaimToken,
		"smtp_550", claimed.Attempts, claimed.Attempts, 0, now+3); err != nil {
		t.Fatal(err)
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+jobID+"/retry", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("retry = %d %s", response.StatusCode, payload)
	}
	retried := decodeJSON(t, payload)
	wantKeys(t, "retryEmail", retried, "success", "emailJob")
	if retried["success"] != true {
		t.Fatalf("retry success = %s", payload)
	}
	job := retried["emailJob"].(map[string]any)
	if job["state"] != "pending" || job["attempts"] != float64(0) {
		t.Fatalf("retried job = %v", job)
	}
	if _, present := job["lastError"]; present {
		t.Fatalf("lastError not cleared: %v", job)
	}
	for _, hidden := range []string{"toAddress", "verificationUrl", "claimToken"} {
		if _, present := job[hidden]; present {
			t.Fatalf("retry response leaked %s: %v", hidden, job)
		}
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+jobID+"/retry", nil)
	wantError(t, response, payload, 409, "invalid_email_state")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email/"+jobID+"/retry", nil)
	wantError(t, response, payload, 404, "not_found")
}

func TestAdminGCRetentionTombstoneAndMaxAge(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_GC":             "100",
		"MESSAGE_RATE_LIMIT_SETTINGS_WRITE": "100",
		"MESSAGE_RATE_LIMIT_SEND":           "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":    "1000",
		"MESSAGE_RATE_LIMIT_READ":           "1000",
	})
	// Auth and method checks.
	response, payload := e.anonymous(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 404, "not_found")

	// Default delivery_max_age_days=0 disables automatic expiry.
	sent := e.serviceSend(t, "sys-app", []string{"alice"}, "gc-max-age-key")
	messageID := sent["message"].(map[string]any)["id"].(string)
	deliveryID := sent["deliveries"].([]any)[0].(map[string]any)["id"].(string)
	e.clock = e.clock.Add(100 * 24 * time.Hour)
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc = %d %s", response.StatusCode, payload)
	}
	firstGC := decodeJSON(t, payload)
	wantKeys(t, "gcResponse", firstGC, "result")
	result := firstGC["result"].(map[string]any)
	wantKeys(t, "gcResult", result,
		"deliveriesPurged", "messagesPurged", "emailJobsPurged", "audiencesPurged",
		"tombstonesCreated", "tombstonesPurged", "verificationHashesCleared")
	if result["deliveriesPurged"] != float64(0) {
		t.Fatalf("disabled max age purged: %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+deliveryID,
		e.signRead("alice", "inbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delivery gone with max age disabled: %d %s", response.StatusCode, payload)
	}

	// Enabling delivery_max_age_days purges and writes an idempotency tombstone.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"delivery_max_age_days":30}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("enable max age = %d %s", response.StatusCode, payload)
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc max age = %d %s", response.StatusCode, payload)
	}
	result = decodeJSON(t, payload)["result"].(map[string]any)
	if result["deliveriesPurged"].(float64) < 1 || result["messagesPurged"].(float64) < 1 ||
		result["tombstonesCreated"].(float64) < 1 {
		t.Fatalf("max age gc = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+deliveryID,
		e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 404, "not_found")

	// Replays after purge hit the live tombstone: same hash 410, changed 409.
	replayBody := sendPayload(t, []string{"alice"}, "gc-max-age-key", func(p map[string]any) {
		p["sourceApp"] = "sys-app"
	})
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", replayBody)
	wantError(t, response, payload, 410, "idempotency_expired")
	conflictBody := sendPayload(t, []string{"alice"}, "gc-max-age-key", func(p map[string]any) {
		p["sourceApp"] = "sys-app"
		p["body"] = "Changed body"
	})
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", conflictBody)
	wantError(t, response, payload, 409, "idempotency_conflict")

	// After tombstone expiry GC removes it and a new send with the key succeeds.
	e.clock = e.clock.Add(31 * 24 * time.Hour)
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc tombstone cleanup = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["result"].(map[string]any)["tombstonesPurged"].(float64) < 1 {
		t.Fatalf("expired tombstone not purged: %s", payload)
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", replayBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("send after tombstone expiry = %d %s", response.StatusCode, payload)
	}
	if decodeJSON(t, payload)["message"].(map[string]any)["id"] == messageID {
		t.Fatal("re-created send reused purged message id")
	}

	// Soft-delete retention purges after soft_delete_retention_days.
	softSent := e.serviceSend(t, "sys-app", []string{"bob"}, "gc-soft-delete-key")
	softDelivery := softSent["deliveries"].([]any)[0].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+softDelivery,
		e.signRead("bob", "inbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("soft delete = %d %s", response.StatusCode, payload)
	}
	e.clock = e.clock.Add(91 * 24 * time.Hour)
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc soft delete = %d %s", response.StatusCode, payload)
	}
	result = decodeJSON(t, payload)["result"].(map[string]any)
	if result["deliveriesPurged"].(float64) < 1 || result["messagesPurged"].(float64) < 1 {
		t.Fatalf("soft delete gc = %s", payload)
	}
	if rows, err := e.server.db.GetDeliveriesForMessage(context.Background(),
		softSent["message"].(map[string]any)["id"].(string)); err != nil || len(rows) != 0 {
		t.Fatalf("soft-deleted delivery remains: %+v %v", rows, err)
	}
}

func TestAuthUnavailableFailsClosed(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"AUTH_SERVICE_URL": "http://127.0.0.1:1",
	})
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/messages", e.signSend("alice", 2),
		sendPayload(t, []string{"bob"}, "auth-unavailable-key"))
	wantError(t, response, payload, 503, "auth_unavailable")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 503, "auth_unavailable")
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", e.signAddress("alice"),
		[]byte(`{"address":"alice@example.com","verificationUrl":"https://app.example/c"}`))
	wantError(t, response, payload, 503, "auth_unavailable")
	// Malformed tokens still fail validation before any auth network call.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox", "not-a-jwt", nil)
	wantError(t, response, payload, 401, "invalid_capability")
	// Service-token routes remain available when auth discovery is down.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats during auth outage = %d %s", response.StatusCode, payload)
	}
}

func TestHttpLogsNeverContainPayloads(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_ADDRESS": "1000"})
	var logs strings.Builder
	e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	const (
		secretSubject = "SECRET_SUBJECT_SENTINEL_923"
		secretBody    = "SECRET_BODY_SENTINEL_923"
		secretData    = "SECRET_DATA_SENTINEL_923"
		secretRef     = "SECRET_REF_SENTINEL_923"
		secretURL     = "https://app.example/secret-path-SENTINEL_923"
		secretEmail   = "secret-sentinel-923@example.com"
		secretIP      = "203.0.113.250"
	)
	encoded, err := json.Marshal(map[string]any{
		"recipients":     []string{"bob"},
		"kind":           "qa_reply",
		"subject":        secretSubject,
		"body":           secretBody,
		"data":           map[string]any{"hidden": secretData},
		"actionUrl":      secretURL,
		"sourceRef":      secretRef,
		"idempotencyKey": "secret-log-key-923",
	})
	if err != nil {
		t.Fatal(err)
	}
	response, payload := e.do(t, http.MethodPost, "/message/api/v1/messages",
		map[string]string{
			"Authorization":    "Capability " + e.signSend("alice", 2),
			"Content-Type":     "application/json",
			"CF-Connecting-IP": secretIP,
			"X-Forwarded-For":  secretIP,
			"X-Client-IP":      secretIP,
		}, encoded)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("send = %d %s", response.StatusCode, payload)
	}
	addressBody, _ := json.Marshal(map[string]any{
		"address": secretEmail, "verificationUrl": "https://app.example/confirm",
	})
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses",
		e.signAddress("alice"), addressBody)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put address = %d %s", response.StatusCode, payload)
	}
	// Trigger an internal error path after closing the DB; logs must include
	// only method/path/error, not the payload sentinels.
	_ = e.server.CloseDB()
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages",
		e.signSend("alice", 2), sendPayload(t, []string{"bob"}, "log-error-key-923", func(p map[string]any) {
			p["subject"] = secretSubject
			p["body"] = secretBody
		}))
	wantError(t, response, payload, 500, "internal_error")
	for _, secret := range []string{secretSubject, secretBody, secretData, secretRef, secretURL, secretEmail, secretIP, "secret-log-key-923"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs leaked %q:\n%s", secret, logs.String())
		}
	}
}
