package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func failVerificationJob(t *testing.T, e *env, authSub string) *store.EmailJob {
	t.Helper()
	ctx := context.Background()
	now := e.clock.Unix()
	_, job, err := e.server.db.UpsertAddressAndEnqueueVerification(ctx, store.AddressUpsertInput{
		AuthSub: authSub, Address: authSub + "@example.com",
		VerificationHash: "hash-" + authSub,
		VerificationURL:  "https://app.example/confirm?token=secret-" + authSub,
		Now:              now, ExpiresAt: now + 3600, CooldownSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, skipped, err := e.server.db.ClaimNextEmailJob(ctx, now+1,
		store.EmailLimits{LeaseSeconds: 60}, true)
	if err != nil || claimed == nil || claimed.ID != job.ID || skipped != 0 {
		t.Fatalf("claim %s = %+v, skipped=%d, %v", authSub, claimed, skipped, err)
	}
	if _, err := e.server.db.RetryOrFailEmailJob(ctx, job.ID, *claimed.ClaimToken,
		"smtp_550", claimed.Attempts, claimed.Attempts, 0, now+2); err != nil {
		t.Fatal(err)
	}
	return job
}

func TestAdminEmailJobsListShapesStrictQueryAndCursor(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_ADDRESS": "1000"})
	response, payload := e.anonymous(t, http.MethodGet, "/message/api/v1/admin/email", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email", nil)
	wantError(t, response, payload, 404, "not_found")

	// Empty list is [] and nextCursor is explicitly null.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("empty email jobs = %d %s", response.StatusCode, payload)
	}
	if !strings.Contains(string(payload), `"jobs":[]`) ||
		!strings.Contains(string(payload), `"nextCursor":null`) {
		t.Fatalf("empty email jobs payload = %s", payload)
	}
	empty := decodeJSON(t, payload)
	wantKeys(t, "emptyEmailJobs", empty, "jobs", "nextCursor")

	for _, query := range []string{
		"?state=bogus", "?state=failed&state=sent", "?x=1",
		"?limit=0", "?limit=01", "?limit=00", "?limit=101", "?limit=abc", "?limit=1.5", "?limit=0000001",
	} {
		response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email"+query, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email?cursor=not-a-cursor", nil)
	wantError(t, response, payload, 400, "invalid_cursor")

	var failed []*store.EmailJob
	for _, authSub := range []string{"alice", "bob", "carol"} {
		failed = append(failed, failVerificationJob(t, e, authSub))
		e.clock = e.clock.Add(10 * time.Second)
	}
	// Newest updated_at is carol, then bob, then alice.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email?limit=2", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("failed jobs page 1 = %d %s", response.StatusCode, payload)
	}
	page1 := decodeJSON(t, payload)
	wantKeys(t, "page1", page1, "jobs", "nextCursor")
	jobs1 := page1["jobs"].([]any)
	if len(jobs1) != 2 || page1["nextCursor"] == nil {
		t.Fatalf("page1 = %s", payload)
	}
	firstRow := jobs1[0].(map[string]any)
	wantKeys(t, "adminEmailJob", firstRow,
		"id", "purpose", "state", "attempts", "nextAttemptAt",
		"createdAt", "updatedAt", "skipReason", "lastError", "sentAt")
	if firstRow["id"] != failed[2].ID || firstRow["state"] != "failed" ||
		firstRow["purpose"] != "verification" || firstRow["attempts"] != float64(1) ||
		firstRow["lastError"] != "smtp_550" || firstRow["skipReason"] != nil ||
		firstRow["nextAttemptAt"] != nil || firstRow["sentAt"] != nil {
		t.Fatalf("first row = %v", firstRow)
	}
	if jobs1[1].(map[string]any)["id"] != failed[1].ID {
		t.Fatalf("second row = %v", jobs1[1])
	}
	for _, secret := range []string{"alice@example.com", "bob@example.com", "carol@example.com",
		"confirm?token", "secret-", "toAddress", "verificationUrl", "claimToken", "authSub", "deliveryId"} {
		if strings.Contains(string(payload), secret) {
			t.Fatalf("admin email list leaked %q: %s", secret, payload)
		}
	}
	cursor := page1["nextCursor"].(string)
	// Cursors are bound to the state filter.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email?state=all&cursor="+cursor, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email?state=failed&cursor="+cursor, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("page 2 = %d %s", response.StatusCode, payload)
	}
	page2 := decodeJSON(t, payload)
	jobs2 := page2["jobs"].([]any)
	if len(jobs2) != 1 || jobs2[0].(map[string]any)["id"] != failed[0].ID ||
		page2["nextCursor"] != nil {
		t.Fatalf("page2 = %s", payload)
	}

	// Add a pending verification job and verify filtering and all-state list.
	_, pending, err := e.server.db.UpsertAddressAndEnqueueVerification(context.Background(), store.AddressUpsertInput{
		AuthSub: "dave", Address: "dave@example.com", VerificationHash: "hash-dave",
		VerificationURL: "https://app.example/confirm?token=secret-dave",
		Now:             e.clock.Unix(), ExpiresAt: e.clock.Unix() + 3600, CooldownSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email?state=pending&limit=100", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("pending list = %d %s", response.StatusCode, payload)
	}
	pendingList := decodeJSON(t, payload)
	pendingJobs := pendingList["jobs"].([]any)
	if len(pendingJobs) != 1 || pendingJobs[0].(map[string]any)["id"] != pending.ID ||
		pendingList["nextCursor"] != nil {
		t.Fatalf("pending list = %s", payload)
	}
	row := pendingJobs[0].(map[string]any)
	wantKeys(t, "pending row", row,
		"id", "purpose", "state", "attempts", "nextAttemptAt",
		"createdAt", "updatedAt", "skipReason", "lastError", "sentAt")
	if row["state"] != "pending" || row["attempts"] != float64(0) ||
		row["nextAttemptAt"] == nil || row["lastError"] != nil {
		t.Fatalf("pending row = %v", row)
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email?state=all&limit=100", nil)
	if response.StatusCode != http.StatusOK ||
		len(decodeJSON(t, payload)["jobs"].([]any)) != 4 {
		t.Fatalf("all list = %d %s", response.StatusCode, payload)
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email?state=sent&limit=100", nil)
	if response.StatusCode != http.StatusOK ||
		len(decodeJSON(t, payload)["jobs"].([]any)) != 0 {
		t.Fatalf("sent list = %d %s", response.StatusCode, payload)
	}
}

func TestAdminEmailRetryStrictShapesAndErrors(t *testing.T) {
	e := newEnvWith(t, map[string]string{"MESSAGE_RATE_LIMIT_ADDRESS": "1000"})
	e.clock = e.clock.Add(3 * time.Second)
	failed := failVerificationJob(t, e, "alice")
	e.clock = e.clock.Add(3 * time.Second)
	_, pending, err := e.server.db.UpsertAddressAndEnqueueVerification(context.Background(), store.AddressUpsertInput{
		AuthSub: "bob", Address: "bob@example.com", VerificationHash: "hash-bob",
		VerificationURL: "https://app.example/confirm?token=secret-bob",
		Now:             e.clock.Unix(), ExpiresAt: e.clock.Unix() + 3600, CooldownSeconds: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	response, payload := e.anonymous(t, http.MethodPost, "/message/api/v1/admin/email/"+failed.ID+"/retry", nil)
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+pending.ID+"/retry", nil)
	wantError(t, response, payload, 409, "invalid_email_state")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/missing/retry", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+failed.ID+"/retry?x=1", nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+failed.ID+"/retry", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/email/"+failed.ID+"/retry", nil)
	wantError(t, response, payload, 404, "not_found")

	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+failed.ID+"/retry", nil)
	if response.StatusCode != http.StatusOK || string(payload) != `{"success":true}` {
		t.Fatalf("retry success = %d %s", response.StatusCode, payload)
	}
	stored, err := e.server.db.GetEmailJob(context.Background(), failed.ID)
	if err != nil || stored == nil || stored.State != store.EmailStatePending ||
		stored.Attempts != 0 || stored.LastError != nil || stored.NextAttemptAt == nil {
		t.Fatalf("retried job = %+v, %v", stored, err)
	}
	// A later state change makes a second retry conflict.
	if _, err := e.server.db.RetryFailedEmailJob(context.Background(), pending.ID, e.clock.Unix()); err == nil {
		t.Fatal("pending retry unexpectedly succeeded")
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/email/"+failed.ID+"/retry", nil)
	wantError(t, response, payload, 409, "invalid_email_state")
}
