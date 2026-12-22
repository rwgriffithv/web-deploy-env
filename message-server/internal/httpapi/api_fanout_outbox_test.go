package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	cursorcodec "github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

func storeAddressInput(authSub, address string, now int64) store.AddressUpsertInput {
	return store.AddressUpsertInput{
		AuthSub: authSub, Address: address, VerificationHash: "verify-" + authSub,
		VerificationURL: "https://app.example/confirm?token=" + authSub,
		Now:             now, ExpiresAt: now + 3600,
	}
}

func verifyHTTPForwardAddress(t *testing.T, e *env, authSub, address string) {
	t.Helper()
	ctx := context.Background()
	now := e.clock.Unix()
	_, _, err := e.server.db.UpsertAddressAndEnqueueVerification(ctx, storeAddressInput(authSub, address, now))
	if err != nil {
		t.Fatalf("upsert address %s: %v", authSub, err)
	}
	if ok, err := e.server.db.ConfirmAddress(ctx, authSub, "verify-"+authSub, now+1); err != nil || !ok {
		t.Fatalf("confirm address %s = %v, %v", authSub, ok, err)
	}
	if err := e.server.db.SetPreference(ctx, authSub, true, now+2); err != nil {
		t.Fatalf("preference %s: %v", authSub, err)
	}
}

func TestOutboxDetailPaginationMetadataAndValidation(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceOutbox := e.signRead("alice", "outbox")
	aliceSend := e.signSend("alice", 10)
	bobOutbox := e.signRead("bob", "outbox")
	verifyHTTPForwardAddress(t, e, "bob", "bob@example.com")
	verifyHTTPForwardAddress(t, e, "carol", "carol@example.com")

	group := e.createGroup(t, aliceOwned, "outbox-room", "room", "members", "members", 10)["group"].(map[string]any)
	groupID := group["id"].(string)
	e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol", "dave"})
	sent := e.groupMessages(t, aliceSend, groupID,
		messagePayload("outbox-group-key", func(p map[string]any) { p["forwardToEmail"] = true }))
	messageID := sent["message"].(map[string]any)["id"].(string)
	e.runFanout(t)

	response, payload := e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID, aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox detail = %d %s", response.StatusCode, payload)
	}
	detail := decodeJSON(t, payload)
	wantKeys(t, "outboxDetail", detail,
		"message", "deliveries", "emailJobs", "group", "fanout", "recipientLimit",
		"deliverySummary", "emailJobSummary", "deliveriesHasMore", "emailJobsHasMore")
	if detail["recipientLimit"] != float64(10) ||
		detail["deliveriesHasMore"] != false || detail["emailJobsHasMore"] != false {
		t.Fatalf("outbox detail pagination flags = %v", detail)
	}
	if _, present := detail["nextDeliveriesCursor"]; present {
		t.Fatalf("complete detail has nextDeliveriesCursor: %v", detail)
	}
	if _, present := detail["nextEmailJobsCursor"]; present {
		t.Fatalf("complete detail has nextEmailJobsCursor: %v", detail)
	}
	if _, present := detail["thread"]; present {
		t.Fatalf("top-level message has thread metadata: %v", detail)
	}
	groupRef := detail["group"].(map[string]any)
	wantKeys(t, "groupRef", groupRef, "id", "label", "kind", "postPolicy", "memberVisibility")
	if groupRef["id"] != groupID || groupRef["label"] != "outbox-room" ||
		groupRef["kind"] != "room" || groupRef["postPolicy"] != "members" ||
		groupRef["memberVisibility"] != "members" {
		t.Fatalf("group ref = %v", groupRef)
	}
	fanout := detail["fanout"].(map[string]any)
	wantKeys(t, "outboxFanout", fanout, "state", "audienceKind", "groupId",
		"membershipVersion", "recipientLimit", "targetCount", "deliveredCount", "attempts")
	if fanout["state"] != "complete" || fanout["audienceKind"] != "group" ||
		fanout["groupId"] != groupID || fanout["targetCount"] != float64(3) ||
		fanout["deliveredCount"] != float64(3) || fanout["recipientLimit"] != float64(10) {
		t.Fatalf("outbox fanout = %v", fanout)
	}
	deliverySummary := detail["deliverySummary"].(map[string]any)
	wantKeys(t, "deliverySummary", deliverySummary, "unread", "read", "archived", "deleted", "total")
	if deliverySummary["unread"] != float64(3) || deliverySummary["total"] != float64(3) {
		t.Fatalf("deliverySummary = %v", deliverySummary)
	}
	jobSummary := detail["emailJobSummary"].(map[string]any)
	wantKeys(t, "emailJobSummary", jobSummary, "pending", "sending", "sent", "failed", "skipped", "total")
	if jobSummary["pending"] != float64(2) || jobSummary["total"] != float64(2) {
		t.Fatalf("emailJobSummary = %v", jobSummary)
	}
	deliveries := detail["deliveries"].([]any)
	if len(deliveries) != 3 ||
		deliveries[0].(map[string]any)["recipientAuthSub"] != "bob" ||
		deliveries[1].(map[string]any)["recipientAuthSub"] != "carol" ||
		deliveries[2].(map[string]any)["recipientAuthSub"] != "dave" {
		t.Fatalf("outbox deliveries = %v", deliveries)
	}
	jobs := detail["emailJobs"].([]any)
	if len(jobs) != 2 {
		t.Fatalf("outbox emailJobs = %v", jobs)
	}
	for _, raw := range jobs {
		job := raw.(map[string]any)
		for _, hidden := range []string{"toAddress", "verificationUrl", "claimToken"} {
			if _, present := job[hidden]; present {
				t.Fatalf("outbox email job leaked %s: %v", hidden, job)
			}
		}
	}

	// Paginate deliveries in auth_sub mode.
	seenDeliveries := map[string]bool{}
	deliveriesCursor := ""
	for page := 0; page < 6; page++ {
		path := "/message/api/v1/outbox/" + messageID + "?deliveriesLimit=1&emailJobsLimit=100"
		if deliveriesCursor != "" {
			path += "&deliveriesCursor=" + url.QueryEscape(deliveriesCursor)
		}
		response, payload = e.capability(t, http.MethodGet, path, aliceOutbox, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("outbox delivery page %d = %d %s", page, response.StatusCode, payload)
		}
		pageObject := decodeJSON(t, payload)
		pageDeliveries := pageObject["deliveries"].([]any)
		if len(pageDeliveries) != 1 {
			t.Fatalf("outbox delivery page %d deliveries = %v", page, pageDeliveries)
		}
		deliveryID := pageDeliveries[0].(map[string]any)["id"].(string)
		if seenDeliveries[deliveryID] {
			t.Fatalf("duplicate outbox delivery %s", deliveryID)
		}
		seenDeliveries[deliveryID] = true
		if pageObject["deliveriesHasMore"] == true {
			next, ok := pageObject["nextDeliveriesCursor"].(string)
			if !ok || next == "" {
				t.Fatalf("missing nextDeliveriesCursor on page %d: %v", page, pageObject)
			}
			deliveriesCursor = next
		} else {
			if _, present := pageObject["nextDeliveriesCursor"]; present {
				t.Fatalf("final deliveries page has cursor: %v", pageObject)
			}
			break
		}
	}
	if len(seenDeliveries) != 3 {
		t.Fatalf("paged outbox deliveries = %d", len(seenDeliveries))
	}
	// Paginate email jobs in auth_sub order.
	seenJobs := map[string]bool{}
	emailJobsCursor := ""
	for page := 0; page < 6; page++ {
		path := "/message/api/v1/outbox/" + messageID + "?deliveriesLimit=100&emailJobsLimit=1"
		if emailJobsCursor != "" {
			path += "&emailJobsCursor=" + url.QueryEscape(emailJobsCursor)
		}
		response, payload = e.capability(t, http.MethodGet, path, aliceOutbox, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("outbox job page %d = %d %s", page, response.StatusCode, payload)
		}
		pageObject := decodeJSON(t, payload)
		pageJobs := pageObject["emailJobs"].([]any)
		if len(pageJobs) != 1 {
			t.Fatalf("outbox job page %d jobs = %v", page, pageJobs)
		}
		jobID := pageJobs[0].(map[string]any)["id"].(string)
		if seenJobs[jobID] {
			t.Fatalf("duplicate outbox job %s", jobID)
		}
		seenJobs[jobID] = true
		if pageObject["emailJobsHasMore"] == true {
			next, ok := pageObject["nextEmailJobsCursor"].(string)
			if !ok || next == "" {
				t.Fatalf("missing nextEmailJobsCursor on page %d: %v", page, pageObject)
			}
			emailJobsCursor = next
		} else {
			if _, present := pageObject["nextEmailJobsCursor"]; present {
				t.Fatalf("final jobs page has cursor: %v", pageObject)
			}
			break
		}
	}
	if len(seenJobs) != 2 {
		t.Fatalf("paged outbox jobs = %d", len(seenJobs))
	}

	// Invalid limits/cursors and ownership.
	for _, query := range []string{
		"?deliveriesLimit=0", "?deliveriesLimit=101",
		"?emailJobsLimit=0", "?emailJobsLimit=101",
	} {
		response, payload = e.capability(t, http.MethodGet,
			"/message/api/v1/outbox/"+messageID+query, aliceOutbox, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID+"?deliveriesCursor=bad", aliceOutbox, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	// Swap delivery/email-job cursors: message id matches but mode shape/route
	// mismatch.
	_, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID+"?deliveriesLimit=1", aliceOutbox, nil)
	firstPage := decodeJSON(t, payload)
	cursor := firstPage["nextDeliveriesCursor"].(string)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID+"?emailJobsCursor="+url.QueryEscape(cursor), aliceOutbox, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	// Cursor bound to another message id rejects too.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/messages", e.signSend("alice", 2),
		sendPayload(t, []string{"bob"}, "outbox-other-message-key"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("second outbox message = %d %s", response.StatusCode, payload)
	}
	otherMessageID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+otherMessageID+"?deliveriesCursor="+url.QueryEscape(cursor), aliceOutbox, nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	_, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID+"?deliveriesLimit=1&deliveriesCursor="+url.QueryEscape(cursor),
		aliceOutbox, nil)
	nextPageCursor := decodeJSON(t, payload)["nextDeliveriesCursor"].(string)
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID+"?deliveriesCursor="+url.QueryEscape(nextPageCursor), aliceOutbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("second delivery cursor = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+messageID, bobOutbox, nil)
	wantError(t, response, payload, 404, "not_found")

	// Group-bound thread message exposes thread/group metadata in outbox.
	rootResponse, rootPayload := e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend, messagePayload("outbox-thread-root-key"))
	if rootResponse.StatusCode != http.StatusCreated {
		t.Fatalf("thread root seed = %d %s", rootResponse.StatusCode, rootPayload)
	}
	rootID := decodeJSON(t, rootPayload)["message"].(map[string]any)["id"].(string)
	e.runFanout(t)
	bobSend := e.signSend("bob", 10)
	threadBody := messagePayload("outbox-thread-reply-key", func(p map[string]any) {
		p["rootMessageId"] = rootID
		p["label"] = "topic"
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", bobSend, threadBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("thread create = %d %s", response.StatusCode, payload)
	}
	threadRes := decodeJSON(t, payload)
	threadMessageID := threadRes["message"].(map[string]any)["id"].(string)
	threadID := threadRes["thread"].(map[string]any)["id"].(string)
	e.runFanout(t)
	bobOutboxRead := e.signRead("bob", "outbox")
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/outbox/"+threadMessageID, bobOutboxRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("thread outbox detail = %d %s", response.StatusCode, payload)
	}
	threadDetail := decodeJSON(t, payload)
	threadRef := threadDetail["thread"].(map[string]any)
	wantKeys(t, "outboxThreadRef", threadRef, "id", "label", "rootMessageId")
	if threadRef["id"] != threadID || threadRef["label"] != "topic" ||
		threadRef["rootMessageId"] != rootID {
		t.Fatalf("outbox thread ref = %v", threadRef)
	}
	if threadDetail["group"].(map[string]any)["id"] != groupID ||
		threadDetail["message"].(map[string]any)["threadId"] != threadID {
		t.Fatalf("thread outbox group/message = %v", threadDetail)
	}
}

func TestAdminFanoutListRetryBacklogAndErrors(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	group := e.createGroup(t, aliceOwned, "fanout-admin", "room", "members", "members", 10)["group"].(map[string]any)
	groupID := group["id"].(string)
	e.addMembers(t, aliceOwned, groupID, []string{"bob", "carol"})
	first := e.groupMessages(t, aliceSend, groupID, messagePayload("fanout-admin-key-1"))
	firstID := first["message"].(map[string]any)["id"].(string)
	e.runFanout(t)

	// Auth separation.
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int
		code    string
	}{
		{"anonymous", nil, 401, "unauthorized"},
		{"capability", map[string]string{"Authorization": "Capability " + aliceSend}, 401, "unauthorized"},
	} {
		var body []byte
		response, payload := e.do(t, http.MethodGet, "/message/api/v1/admin/fanout", tc.headers, body)
		wantError(t, response, payload, tc.want, tc.code)
	}

	// Complete job listing and cursor pagination.
	response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/fanout", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin fanout list = %d %s", response.StatusCode, payload)
	}
	list := decodeJSON(t, payload)
	wantKeys(t, "fanoutList", list, "jobs")
	jobs := list["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("admin fanout jobs = %v", jobs)
	}
	job := jobs[0].(map[string]any)
	wantKeys(t, "fanoutJob", job, "messageId", "audienceKind", "groupId", "state",
		"membershipVersion", "targetCount", "deliveredCount", "attempts", "createdAt", "updatedAt")
	if job["messageId"] != firstID || job["audienceKind"] != "group" || job["groupId"] != groupID ||
		job["state"] != "complete" || job["deliveredCount"] != float64(2) ||
		job["attempts"] != float64(1) {
		t.Fatalf("fanout job = %v", job)
	}
	// Second job, then page with limit=1.
	e.clock = e.clock.Add(time.Second)
	second := e.groupMessages(t, aliceSend, groupID, messagePayload("fanout-admin-key-2"))
	secondID := second["message"].(map[string]any)["id"].(string)
	_, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?state=pending&limit=1", nil)
	pendingPage := decodeJSON(t, payload)
	if len(pendingPage["jobs"].([]any)) != 1 || pendingPage["nextCursor"] != nil {
		t.Fatalf("pending page = %s", payload)
	}
	if _, present := pendingPage["nextCursor"]; present {
		t.Fatalf("single-job page cursor = %v", pendingPage["nextCursor"])
	}
	e.runFanout(t)
	_, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?limit=1", nil)
	page1 := decodeJSON(t, payload)
	if len(page1["jobs"].([]any)) != 1 || page1["nextCursor"] == nil {
		t.Fatalf("fanout page1 = %s", payload)
	}
	cursor := page1["nextCursor"].(string)
	response, payload = e.service(t, http.MethodGet,
		"/message/api/v1/admin/fanout?limit=1&cursor="+url.QueryEscape(cursor), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("fanout page2 = %d %s", response.StatusCode, payload)
	}
	page2 := decodeJSON(t, payload)
	if len(page2["jobs"].([]any)) != 1 || page2["nextCursor"] != nil {
		t.Fatalf("fanout page2 = %s", payload)
	}
	if _, present := page2["nextCursor"]; present {
		t.Fatalf("last fanout page has cursor: %v", page2["nextCursor"])
	}
	seenIDs := map[string]bool{
		page1["jobs"].([]any)[0].(map[string]any)["messageId"].(string): true,
		page2["jobs"].([]any)[0].(map[string]any)["messageId"].(string): true,
	}
	if !seenIDs[firstID] || !seenIDs[secondID] {
		t.Fatalf("paged job ids = %v", seenIDs)
	}

	// List validation errors.
	for query, code := range map[string]string{
		"?state=bogus": "invalid_request",
		"?limit=0":     "invalid_request",
		"?limit=101":   "invalid_request",
		"?cursor=bad":  "invalid_cursor",
	} {
		response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout"+query, nil)
		wantError(t, response, payload, 400, code)
	}
	// A sealed cursor from another route is rejected.
	wrongRoute, err := e.server.cursors.SealCreated(cursorcodec.RouteGroups,
		cursorcodec.CreatedPosition{CreatedAt: 1, ID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	response, payload = e.service(t, http.MethodGet,
		"/message/api/v1/admin/fanout?cursor="+url.QueryEscape(wrongRoute), nil)
	wantError(t, response, payload, 400, "invalid_cursor")

	// Make a new job failed, then retry through the admin route.
	e.clock = e.clock.Add(time.Second)
	third := e.groupMessages(t, aliceSend, groupID, messagePayload("fanout-admin-key-3"))
	thirdID := third["message"].(map[string]any)["id"].(string)
	ctx := context.Background()
	claimed, err := e.server.db.ClaimNextFanoutJob(ctx, e.clock.Unix(), 5)
	if err != nil || claimed == nil || claimed.MessageID != thirdID {
		t.Fatalf("claim failed job seed = %+v, %v", claimed, err)
	}
	if state, err := e.server.db.RetryOrFailFanoutJob(ctx, thirdID, *claimed.ClaimToken,
		"db_error", claimed.Attempts, claimed.Attempts, 0, e.clock.Unix()); err != nil ||
		state != "failed" {
		t.Fatalf("fail fanout seed = %q, %v", state, err)
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/fanout?state=failed", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("failed list = %d %s", response.StatusCode, payload)
	}
	failedJobs := decodeJSON(t, payload)["jobs"].([]any)
	if len(failedJobs) != 1 {
		t.Fatalf("failed jobs = %s", payload)
	}
	failedJob := failedJobs[0].(map[string]any)
	if failedJob["messageId"] != thirdID || failedJob["state"] != "failed" ||
		failedJob["lastError"] != "db_error" || failedJob["failedAt"] == nil {
		t.Fatalf("failed job = %v", failedJob)
	}
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/admin/fanout/"+thirdID+"/retry", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("retry failed job = %d %s", response.StatusCode, payload)
	}
	retry := decodeJSON(t, payload)
	wantKeys(t, "fanoutRetry", retry, "success", "job")
	retriedJob := retry["job"].(map[string]any)
	if retry["success"] != true || retriedJob["state"] != "pending" ||
		retriedJob["attempts"] != float64(0) {
		t.Fatalf("retry response = %v", retry)
	}
	if _, present := retriedJob["lastError"]; present {
		t.Fatalf("retry kept lastError: %v", retriedJob)
	}
	if _, present := retriedJob["failedAt"]; present {
		t.Fatalf("retry kept failedAt: %v", retriedJob)
	}
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/admin/fanout/"+thirdID+"/retry", nil)
	wantError(t, response, payload, 409, "fanout_not_retryable")
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/admin/fanout/missing-message/retry", nil)
	wantError(t, response, payload, 404, "not_found")
	// Method mapping on admin routes.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/fanout", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodGet,
		"/message/api/v1/admin/fanout/"+thirdID+"/retry", nil)
	wantError(t, response, payload, 404, "not_found")

	// Expired failed retention rejects retry.
	claimed, err = e.server.db.ClaimNextFanoutJob(ctx, e.clock.Unix(), 5)
	if err != nil || claimed == nil || claimed.MessageID != thirdID {
		t.Fatalf("reclaim retried job = %+v, %v", claimed, err)
	}
	if state, err := e.server.db.RetryOrFailFanoutJob(ctx, thirdID, *claimed.ClaimToken,
		"db_error", claimed.Attempts, claimed.Attempts, 0, e.clock.Unix()); err != nil ||
		state != "failed" {
		t.Fatalf("fail again = %q, %v", state, err)
	}
	e.clock = e.clock.Add(8 * 24 * time.Hour)
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/admin/fanout/"+thirdID+"/retry", nil)
	wantError(t, response, payload, 409, "fanout_not_retryable")

	// Backlog admission maps to 429 fanout_backlog_full per principal.
	backlog := newGroupEnv(t)
	backlog.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"fanout_max_pending_jobs_per_principal":1}`))
	backlogOwned := backlog.signGroupManage("alice", "owned", 10)
	backlogSend := backlog.signSend("alice", 10)
	backlogGroup := backlog.createGroup(t, backlogOwned, "backlog", "room", "members", "members", 10)["group"].(map[string]any)
	backlogID := backlogGroup["id"].(string)
	backlog.addMembers(t, backlogOwned, backlogID, []string{"bob"})
	response, payload = backlog.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+backlogID+"/messages", backlogSend, messagePayload("backlog-key-1"))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("backlog first = %d %s", response.StatusCode, payload)
	}
	response, payload = backlog.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+backlogID+"/messages", backlogSend, messagePayload("backlog-key-2"))
	wantError(t, response, payload, 429, "fanout_backlog_full")
}
