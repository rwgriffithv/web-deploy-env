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
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_SETTINGS_WRITE": "1000"})
	response, payload := e.anonymous(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.do(t, http.MethodGet, "/message/api/v1/admin/stats",
		map[string]string{"Authorization": "Bearer wrong"}, nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/stats?x=1", nil)
	wantError(t, response, payload, 400, "invalid_request")

	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d %s", response.StatusCode, payload)
	}
	stats := decodeJSON(t, payload)
	wantKeys(t, "stats", stats, "uptimeSeconds", "counters", "storage", "emailJobs")
	wantKeys(t, "counters", stats["counters"].(map[string]any), "requests", "rateLimited")
	wantKeys(t, "storage", stats["storage"].(map[string]any),
		"messages", "deliveries", "unread", "read", "archived", "softDeleted",
		"addresses", "tombstones", "preferences")
	wantKeys(t, "emailJobs", stats["emailJobs"].(map[string]any),
		"pending", "sending", "sent", "failed", "skipped")
	if stats["uptimeSeconds"].(float64) < 0 {
		t.Fatalf("uptime = %v", stats["uptimeSeconds"])
	}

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
	if len(list["definitions"].([]any)) != 38 {
		t.Fatalf("definitions = %d, want 38", len(list["definitions"].([]any)))
	}
	for _, key := range []string{"key", "label", "default", "min", "max"} {
		if _, ok := list["definitions"].([]any)[0].(map[string]any)[key]; !ok {
			t.Fatalf("definition missing %s", key)
		}
	}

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
		t.Fatal("settings update did not persist")
	}
	for _, body := range []string{
		`{}`, `{"unknown_key":1}`, `{"rate_limit_send":0}`, `{"rate_limit_send":100001}`,
		`{"rate_limit_send":true}`, `{"rate_limit_send":"nope"}`, `{"rate_limit_send":20,"unknown_key":1}`,
	} {
		response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings", []byte(body))
		wantError(t, response, payload, 400, "invalid_setting")
	}
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_send":1.5}`))
	wantError(t, response, payload, 400, "invalid_setting")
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

	// Admin email retry.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/missing-job/retry", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/missing-job/retry", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email/any/retry", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.anonymous(t, http.MethodPost, "/message/api/v1/admin/email/any/retry", nil)
	wantError(t, response, payload, 401, "unauthorized")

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
	sent := e.serviceSend(t, "sys-app", []string{"bob"}, "admin-retry-send-key")
	messageID := sent["message"].(map[string]any)["id"].(string)
	if messageID == "" {
		t.Fatal("missing message")
	}
	jobs, err := e.server.db.ListEmailJobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var job *store.EmailJob
	for i := range jobs {
		if jobs[i].Purpose == store.EmailPurposeNotification && jobs[i].AuthSub == "bob" {
			job = &jobs[i]
		}
	}
	if job == nil {
		t.Fatalf("notification job missing: %+v", jobs)
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+job.ID+"/retry", nil)
	wantError(t, response, payload, 409, "invalid_email_state")
	claimed, err := e.server.db.ClaimNextEmailJob(context.Background(), now+2,
		store.EmailLimits{LeaseSeconds: 120}, true)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	// Claim could have picked the verification job for another subject; claim
	// until the notification job is reached.
	for claimed != nil && claimed.ID != job.ID {
		if _, err := e.server.db.CompleteEmailJobSent(context.Background(), claimed.ID, *claimed.ClaimToken, now+2); err != nil {
			t.Fatal(err)
		}
		claimed, err = e.server.db.ClaimNextEmailJob(context.Background(), now+2,
			store.EmailLimits{LeaseSeconds: 120}, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	if claimed == nil || claimed.ID != job.ID {
		t.Fatalf("notification claim = %+v", claimed)
	}
	if _, err := e.server.db.RetryOrFailEmailJob(context.Background(), job.ID, *claimed.ClaimToken,
		"smtp_550", claimed.Attempts, claimed.Attempts, 0, now+3); err != nil {
		t.Fatal(err)
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+job.ID+"/retry", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("retry = %d %s", response.StatusCode, payload)
	}
	retried := decodeJSON(t, payload)
	wantKeys(t, "retryEmail", retried, "success", "emailJob")
	jobObject := retried["emailJob"].(map[string]any)
	if jobObject["state"] != "pending" || jobObject["attempts"] != float64(0) {
		t.Fatalf("retried job = %v", jobObject)
	}
	for _, hidden := range []string{"toAddress", "verificationUrl", "claimToken", "lastError"} {
		if _, present := jobObject[hidden]; present {
			t.Fatalf("retry response leaked %s: %v", hidden, jobObject)
		}
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+job.ID+"/retry", nil)
	wantError(t, response, payload, 409, "invalid_email_state")
}

func TestAdminGCRetentionTombstoneAndMaxAge(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_GC":             "100",
		"MESSAGE_RATE_LIMIT_SETTINGS_WRITE": "100",
		"MESSAGE_RATE_LIMIT_SEND":           "1000",
		"MESSAGE_RATE_LIMIT_SEND_GLOBAL":    "1000",
		"MESSAGE_RATE_LIMIT_READ":           "1000",
	})
	response, payload := e.anonymous(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc?x=1", nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")

	sent := e.serviceSend(t, "sys-app", []string{"alice"}, "gc-max-age-key")
	messageID := sent["message"].(map[string]any)["id"].(string)
	deliveryID := sent["deliveries"].([]any)[0].(map[string]any)["id"].(string)
	e.clock = e.clock.Add(100 * 24 * time.Hour)
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc = %d %s", response.StatusCode, payload)
	}
	result := decodeJSON(t, payload)["result"].(map[string]any)
	wantKeys(t, "gcResult", result,
		"deliveriesPurged", "messagesPurged", "emailJobsPurged", "audiencesPurged",
		"tombstonesCreated", "tombstonesPurged", "verificationHashesCleared",
		"moderationWarningsPurged", "moderationEventsPurged")
	if result["deliveriesPurged"] != float64(0) {
		t.Fatalf("disabled max age purged: %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/inbox/"+deliveryID,
		e.signRead("alice", "inbox"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delivery gone with max age disabled: %d %s", response.StatusCode, payload)
	}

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

	replayBody := serviceSendPayload([]string{"alice"}, "gc-max-age-key")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", replayBody)
	wantError(t, response, payload, 410, "idempotency_expired")
	conflictBody := serviceSendPayload([]string{"alice"}, "gc-max-age-key", func(p map[string]any) {
		p["contentEnvelope"] = encodeEnvelope(`{"v":2}`)
	})
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages", conflictBody)
	wantError(t, response, payload, 409, "idempotency_conflict")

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

func TestHttpLogsNeverContainPayloads(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_ADDRESS": "1000"})
	var logs strings.Builder
	e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	const (
		secretSubject = "SECRET_SUBJECT_SENTINEL_923"
		secretBody    = "SECRET_BODY_SENTINEL_923"
		secretEmail   = "secret-sentinel-923@example.com"
		secretIP      = "203.0.113.250"
		secretKey     = "secret-log-key-923"
		secretPath    = "/secret-path-923"
	)
	envelope := encodeEnvelope(`{"subject":"` + secretSubject + `","body":"` + secretBody + `"}`)
	response, payload := e.do(t, http.MethodPost, "/message/api/v1/service/messages",
		map[string]string{
			"Authorization":    "Bearer " + testAPIToken,
			"Content-Type":     "application/json",
			"CF-Connecting-IP": secretIP,
			"X-Forwarded-For":  secretIP,
			"X-Client-IP":      secretIP,
		},
		withFields(map[string]any{
			"sourceApp": "sys-app", "recipients": []string{"bob"},
			"idempotencyKey": secretKey, "contentProtection": "plaintext",
			"contentEnvelope": envelope, "notificationPath": secretPath,
		}))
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
	// Trigger an internal error path after closing the DB.
	_ = e.server.CloseDB()
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, secretKey+"-error", func(p map[string]any) {
			p["contentEnvelope"] = envelope
			p["notificationPath"] = secretPath
		}))
	wantError(t, response, payload, 500, "internal_error")
	for _, secret := range []string{
		secretSubject, secretBody, secretEmail, secretIP, secretKey, secretPath,
		envelope,
	} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs leaked %q:\n%s", secret, logs.String())
		}
	}
}
