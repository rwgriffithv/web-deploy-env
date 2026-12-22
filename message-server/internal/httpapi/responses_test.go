package httpapi

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

func marshalToRaw(t testing.TB, payload any) map[string]json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %T: %v", payload, err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		t.Fatalf("unmarshal %T: %v", payload, err)
	}
	return object
}

func decodeRawObject(t testing.TB, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("unmarshal object %s: %v", raw, err)
	}
	return object
}

func wantRawKeys(t testing.TB, label string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	got := make([]string, 0, len(object))
	for key := range object {
		got = append(got, key)
	}
	sort.Strings(got)
	expected := append([]string(nil), want...)
	sort.Strings(expected)
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("%s keys = [%s], want [%s]", label, strings.Join(got, " "), strings.Join(expected, " "))
	}
}

func TestMessageScalarAndSendResponseStructs(t *testing.T) {
	t.Run("scalar responses", func(t *testing.T) {
		cases := []struct {
			name    string
			payload any
			keys    []string
		}{
			{"healthResponse", healthResponse{Status: "ok"}, []string{"status"}},
			{"errorResponse", errorResponse{Error: "internal_error"}, []string{"error"}},
			{"successResponse", successResponse{Success: true}, []string{"success"}},
			{"deliveryResponse", deliveryResponse{Delivery: store.Delivery{ID: "d"}}, []string{"delivery"}},
			{"preferencesResponse", preferencesResponse{Success: true, ForwardToEmail: true}, []string{"success", "forwardToEmail"}},
		}
		for _, tc := range cases {
			object := marshalToRaw(t, tc.payload)
			wantRawKeys(t, tc.name, object, tc.keys...)
		}
		if got := string(marshalToRaw(t, successResponse{Success: true})["success"]); got != "true" {
			t.Fatalf("success = %s, want true", got)
		}
		if got := string(marshalToRaw(t, errorResponse{Error: "unauthorized"})["error"]); got != `"unauthorized"` {
			t.Fatalf("error = %s", got)
		}
	})

	t.Run("sendResponse", func(t *testing.T) {
		object := marshalToRaw(t, sendResponse{
			Message:          store.Message{ID: "m", SourceApp: "app"},
			Deliveries:       []store.Delivery{{ID: "d"}},
			IdempotentReplay: true,
		})
		wantRawKeys(t, "sendResponse", object, "message", "deliveries", "idempotentReplay")
		if got := string(object["idempotentReplay"]); got != "true" {
			t.Fatalf("idempotentReplay = %s", got)
		}
		message := decodeRawObject(t, object["message"])
		for _, hidden := range []string{"requestHash", "authSub", "sub"} {
			if _, present := message[hidden]; present {
				t.Fatalf("send message leaked %s", hidden)
			}
		}
	})

	t.Run("empty slices stay arrays", func(t *testing.T) {
		object := marshalToRaw(t, sendResponse{Deliveries: []store.Delivery{}})
		if got := string(object["deliveries"]); got != "[]" {
			t.Fatalf("deliveries = %s, want []", got)
		}
		list := marshalToRaw(t, inboxListResponse{Items: []inboxItemResponse{}})
		wantRawKeys(t, "inboxListResponse", list, "items")
		if got := string(list["items"]); got != "[]" {
			t.Fatalf("items = %s, want []", got)
		}
	})
}

func TestMessageListAndDetailResponseStructs(t *testing.T) {
	cursor := "abc"
	message := store.Message{ID: "m", SourceApp: "app", SenderPrincipal: "user:alice", SenderKind: "user",
		Kind: "kind", Subject: "subject", Body: "body", IdempotencyKey: "key-12345", CreatedAt: 1}
	delivery := store.Delivery{ID: "d", MessageID: "m", RecipientAuthSub: "bob", State: "unread", CreatedAt: 1, UpdatedAt: 1}
	job := store.EmailJob{ID: "j", Purpose: "forward", AuthSub: "bob", ToAddress: "hidden@example.com",
		State: "pending", Attempts: 1, CreatedAt: 1, UpdatedAt: 1}

	t.Run("inboxItemResponse", func(t *testing.T) {
		object := marshalToRaw(t, inboxItemResponse{Delivery: delivery, Message: message})
		wantRawKeys(t, "inboxItemResponse", object, "delivery", "message")
		wantRawKeys(t, "delivery", decodeRawObject(t, object["delivery"]),
			"id", "messageId", "recipientAuthSub", "state", "createdAt", "updatedAt")
	})
	t.Run("inboxListResponse", func(t *testing.T) {
		object := marshalToRaw(t, inboxListResponse{
			Items:      []inboxItemResponse{{Delivery: delivery, Message: message}},
			NextCursor: &cursor,
		})
		wantRawKeys(t, "inboxListResponse", object, "items", "nextCursor")
		if got := string(object["nextCursor"]); got != `"abc"` {
			t.Fatalf("nextCursor = %s", got)
		}
	})
	t.Run("inboxDetailResponse", func(t *testing.T) {
		object := marshalToRaw(t, inboxDetailResponse{Delivery: delivery, Message: message})
		wantRawKeys(t, "inboxDetailResponse", object, "delivery", "message")
	})
	t.Run("outboxListResponse", func(t *testing.T) {
		object := marshalToRaw(t, outboxListResponse{Items: []store.Message{message}, NextCursor: &cursor})
		wantRawKeys(t, "outboxListResponse", object, "items", "nextCursor")
	})
	t.Run("outboxDetailResponse hides internal email job fields", func(t *testing.T) {
		object := marshalToRaw(t, outboxDetailResponse{
			Message: message, Deliveries: []store.Delivery{delivery}, EmailJobs: []store.EmailJob{job},
			RecipientLimit: 1,
		})
		wantRawKeys(t, "outboxDetailResponse", object, "message", "deliveries", "emailJobs",
			"recipientLimit", "deliveriesHasMore", "emailJobsHasMore")
		var jobs []json.RawMessage
		if err := json.Unmarshal(object["emailJobs"], &jobs); err != nil {
			t.Fatal(err)
		}
		jobObject := decodeRawObject(t, jobs[0])
		wantRawKeys(t, "emailJob", jobObject,
			"id", "purpose", "authSub", "state", "attempts", "createdAt", "updatedAt")
		for _, hidden := range []string{"toAddress", "verificationUrl", "claimToken"} {
			if _, present := jobObject[hidden]; present {
				t.Fatalf("emailJob leaked %s", hidden)
			}
		}
	})
	t.Run("addressResponse", func(t *testing.T) {
		address := "alice@example.com"
		object := marshalToRaw(t, addressResponse{Address: &address, Verified: true, ForwardToEmail: true})
		wantRawKeys(t, "addressResponse", object, "address", "verified", "forwardToEmail")
		empty := marshalToRaw(t, addressResponse{})
		wantRawKeys(t, "empty addressResponse", empty, "address", "verified", "forwardToEmail")
		if got := string(empty["address"]); got != "null" {
			t.Fatalf("empty address = %s, want null", got)
		}
	})
}

func TestMessageAdminResponseStructs(t *testing.T) {
	t.Run("settingsListResponse", func(t *testing.T) {
		object := marshalToRaw(t, settingsListResponse{
			Settings: map[string]int{"rate_limit_send": 30},
			Definitions: []settings.Definition{
				{Key: "rate_limit_send", Label: "Send", Default: 30, Min: 1, Max: 100000},
			},
		})
		wantRawKeys(t, "settingsListResponse", object, "settings", "definitions")
		var definitions []json.RawMessage
		if err := json.Unmarshal(object["definitions"], &definitions); err != nil {
			t.Fatal(err)
		}
		wantRawKeys(t, "definition", decodeRawObject(t, definitions[0]), "key", "label", "default", "min", "max")
	})
	t.Run("settingsUpdateResponse", func(t *testing.T) {
		object := marshalToRaw(t, settingsUpdateResponse{Settings: map[string]int{"a": 1}})
		wantRawKeys(t, "settingsUpdateResponse", object, "settings")
	})
	t.Run("statsResponse", func(t *testing.T) {
		object := marshalToRaw(t, statsResponse{
			UptimeSeconds: 5,
			Counters:      metrics.CounterSnapshot{Requests: 1, RateLimited: 2},
			Storage:       messageStorageStats{Messages: 1, Deliveries: 2, Unread: 3, Read: 4, Archived: 5, SoftDeleted: 6, Addresses: 7, Tombstones: 8, Preferences: 9},
			EmailJobs:     store.EmailJobStats{Pending: 1, Sending: 2, Sent: 3, Failed: 4, Skipped: 5},
		})
		wantRawKeys(t, "statsResponse", object, "uptimeSeconds", "counters", "storage", "emailJobs")
		wantRawKeys(t, "counters", decodeRawObject(t, object["counters"]), "requests", "rateLimited")
		wantRawKeys(t, "storage", decodeRawObject(t, object["storage"]),
			"messages", "deliveries", "unread", "read", "archived", "softDeleted", "addresses", "tombstones", "preferences")
		wantRawKeys(t, "emailJobs", decodeRawObject(t, object["emailJobs"]),
			"pending", "sending", "sent", "failed", "skipped")
	})
	t.Run("retryEmailResponse", func(t *testing.T) {
		object := marshalToRaw(t, retryEmailResponse{
			Success: true, EmailJob: store.EmailJob{ID: "j", ClaimToken: new(string)},
		})
		wantRawKeys(t, "retryEmailResponse", object, "success", "emailJob")
		job := decodeRawObject(t, object["emailJob"])
		if _, present := job["claimToken"]; present {
			t.Fatal("retryEmailResponse leaked claimToken")
		}
	})
	t.Run("gcResponse", func(t *testing.T) {
		object := marshalToRaw(t, gcResponse{Result: store.GcResult{DeliveriesPurged: 1, MessagesPurged: 2}})
		wantRawKeys(t, "gcResponse", object, "result")
		wantRawKeys(t, "gcResult", decodeRawObject(t, object["result"]),
			"deliveriesPurged", "messagesPurged", "emailJobsPurged", "audiencesPurged",
			"tombstonesCreated", "tombstonesPurged", "verificationHashesCleared")
	})
}

func TestWriteJSONEncodesBeforeWritingStatus(t *testing.T) {
	var logs strings.Builder
	server := &Server{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	t.Run("marshal failure becomes a 500 error body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, http.StatusOK, map[string]any{"bad": make(chan int)})
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", recorder.Code)
		}
		if body := recorder.Body.String(); body != `{"error":"internal_error"}` {
			t.Fatalf("body = %q", body)
		}
		if recorder.Header().Get("Content-Type") == "" || recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("headers = %v", recorder.Header())
		}
		if !strings.Contains(logs.String(), "encode response failed") {
			t.Fatalf("marshal failure was not logged: %q", logs.String())
		}
	})
	t.Run("successful payload keeps the requested status", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, http.StatusCreated, successResponse{Success: true})
		if recorder.Code != http.StatusCreated || recorder.Body.String() != `{"success":true}` {
			t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
		}
	})
	t.Run("nil payload writes status with no body", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		server.writeJSON(recorder, http.StatusNoContent, nil)
		if recorder.Code != http.StatusNoContent || recorder.Body.Len() != 0 {
			t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
		}
	})
}

// TestWriteJSONRejectsMapLiterals rejects new response map literals at the
// call site so every HTTP payload stays a named struct.
func TestWriteJSONRejectsMapLiterals(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, pos := range mapWriteJSONCalls(file) {
			t.Errorf("%s: writeJSON payload is a map literal; use a named response struct", fset.Position(pos))
		}
	}
}

func mapWriteJSONCalls(file *ast.File) []token.Pos {
	var found []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 3 {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			if fn.Name != "writeJSON" {
				return true
			}
		case *ast.SelectorExpr:
			if fn.Sel.Name != "writeJSON" {
				return true
			}
		default:
			return true
		}
		lit, ok := call.Args[2].(*ast.CompositeLit)
		if !ok {
			return true
		}
		if _, isMap := lit.Type.(*ast.MapType); isMap {
			found = append(found, call.Pos())
		}
		return true
	})
	return found
}

func TestMapWriteJSONScanner(t *testing.T) {
	const src = `package p
func f() {
	s.writeJSON(w, 200, map[string]any{"ok": true})
	writeJSON(w, 201, successResponse{Success: true})
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(mapWriteJSONCalls(file)); got != 1 {
		t.Fatalf("map literal findings = %d, want 1", got)
	}
}

func TestConversationGroupThreadFanoutResponseStructs(t *testing.T) {
	threadID := "thread-1"
	groupID := "group-1"
	rootID := "message-root"
	label := "general"
	lastError := "db_error"
	failedAt := int64(123)
	cursor := "cursor-1"

	t.Run("groupResponseAndCreate", func(t *testing.T) {
		group := store.Group{
			ID: "group-1", Label: "room", Kind: "room", PostPolicy: "members",
			MemberVisibility: "members", MemberLimit: 10, MembershipVersion: 2,
			Role: &label, CreatedAt: 1, UpdatedAt: 2,
		}
		wantRawKeys(t, "group", marshalToRaw(t, group),
			"id", "label", "kind", "postPolicy", "memberVisibility", "memberLimit",
			"membershipVersion", "role", "createdAt", "updatedAt")
		create := marshalToRaw(t, createGroupResponse{Group: group, Created: true})
		wantRawKeys(t, "createGroupResponse", create, "group", "created")
		if string(create["created"]) != "true" {
			t.Fatalf("created = %s", create["created"])
		}
		wantRawKeys(t, "groupResponse", marshalToRaw(t, groupResponse{Group: group}), "group")
		wantRawKeys(t, "groupListResponse", marshalToRaw(t, groupListResponse{
			Groups: []store.Group{group}, NextCursor: &cursor,
		}), "groups", "nextCursor")
		wantRawKeys(t, "groupMembersResponse", marshalToRaw(t, groupMembersResponse{
			Members:    []store.GroupMember{{AuthSub: "alice", Role: "owner", AddedAt: 1}},
			NextCursor: &cursor,
		}), "members", "nextCursor")
		wantRawKeys(t, "groupMemberResponse", marshalToRaw(t, groupMemberResponse{
			Member: store.GroupMember{AuthSub: "alice", Role: "owner", AddedAt: 1},
		}), "member")
		wantRawKeys(t, "membershipBatchResponse", marshalToRaw(t, membershipBatchResponse{
			Added: 1, Removed: 2, Unchanged: 3, MemberCount: 4, MembershipVersion: 5,
		}), "added", "removed", "unchanged", "memberCount", "membershipVersion")
	})

	t.Run("messageListAndThreadResponses", func(t *testing.T) {
		delivery := &store.DeliveryProjection{ID: "delivery-1", State: "unread", CreatedAt: 1, UpdatedAt: 1}
		threadSummary := &store.ThreadSummary{ID: threadID, Label: &label, RootMessageID: &rootID}
		item := messageItemResponse{
			Message:  store.Message{ID: "m1", GroupID: &groupID, ThreadID: &threadID},
			Delivery: delivery,
			Thread:   threadSummary,
		}
		itemObject := marshalToRaw(t, item)
		wantRawKeys(t, "messageItemResponse", itemObject, "message", "delivery", "thread")
		wantRawKeys(t, "threadSummary", decodeRawObject(t, itemObject["thread"]),
			"id", "label", "rootMessageId")
		wantRawKeys(t, "deliveryProjection", decodeRawObject(t, itemObject["delivery"]),
			"id", "state", "createdAt", "updatedAt")
		wantRawKeys(t, "groupMessagesResponse", marshalToRaw(t, groupMessagesResponse{
			Messages: []messageItemResponse{item}, NextCursor: &cursor,
		}), "messages", "nextCursor")
		thread := store.Thread{
			ID: threadID, GroupID: &groupID, Label: &label, RootMessageID: &rootID,
			CreatedAt: 1, UpdatedAt: 2,
		}
		threadObject := marshalToRaw(t, threadResponse{Thread: thread})
		wantRawKeys(t, "threadResponse", threadObject, "thread")
		wantRawKeys(t, "thread", decodeRawObject(t, threadObject["thread"]),
			"id", "groupId", "label", "rootMessageId", "createdAt", "updatedAt")
		wantRawKeys(t, "threadMessagesResponse", marshalToRaw(t, threadMessagesResponse{
			Messages: []messageItemResponse{item}, NextCursor: &cursor,
		}), "messages", "nextCursor")
		wantRawKeys(t, "threadParticipantsResponse", marshalToRaw(t, threadParticipantsResponse{
			Participants: []store.ThreadParticipant{{AuthSub: "alice", AddedAt: 1}},
			NextCursor:   &cursor,
		}), "participants", "nextCursor")
	})

	t.Run("conversationResponse", func(t *testing.T) {
		thread := &store.Thread{ID: threadID, GroupID: &groupID, Label: &label, RootMessageID: &rootID, CreatedAt: 1, UpdatedAt: 2}
		fanout := &fanoutView{State: "pending", AudienceKind: "group", GroupID: &groupID,
			MembershipVersion: intPtr(2), RecipientLimit: 10,
			TargetCount: 3, DeliveredCount: 1, Attempts: 1}
		async := marshalToRaw(t, conversationResponse{
			Message: store.Message{ID: "m1", GroupID: &groupID, ThreadID: &threadID},
			Thread:  thread, Fanout: fanout, IdempotentReplay: false,
		})
		wantRawKeys(t, "async conversationResponse", async,
			"message", "thread", "fanout", "idempotentReplay")
		if _, present := async["deliveries"]; present {
			t.Fatal("conversationResponse exposes deliveries")
		}
		wantRawKeys(t, "fanoutView", decodeRawObject(t, async["fanout"]),
			"state", "audienceKind", "groupId", "membershipVersion", "recipientLimit",
			"targetCount", "deliveredCount", "attempts")
		explicit := &fanoutView{State: "pending", AudienceKind: "explicit", RecipientLimit: 10,
			TargetCount: 3, DeliveredCount: 1, Attempts: 1}
		explicitObject := marshalToRaw(t, conversationResponse{
			Message: store.Message{ID: "m3"}, Fanout: explicit,
		})
		wantRawKeys(t, "explicit fanoutView", decodeRawObject(t, explicitObject["fanout"]),
			"state", "audienceKind", "recipientLimit", "targetCount", "deliveredCount", "attempts")
		sync := marshalToRaw(t, conversationResponse{
			Message: store.Message{ID: "m2"}, IdempotentReplay: true,
		})
		wantRawKeys(t, "sync conversationResponse", sync, "message", "idempotentReplay")
	})

	t.Run("adminFanoutResponses", func(t *testing.T) {
		job := fanoutAdminJob{
			MessageID: "m1", AudienceKind: "group", GroupID: &groupID, State: "complete",
			MembershipVersion: intPtr(2),
			TargetCount:       3, DeliveredCount: 3, Attempts: 1, CreatedAt: 1, UpdatedAt: 2,
		}
		wantRawKeys(t, "fanoutAdminJob", marshalToRaw(t, job),
			"messageId", "audienceKind", "groupId", "state", "membershipVersion", "targetCount",
			"deliveredCount", "attempts", "createdAt", "updatedAt")
		explicitJob := fanoutAdminJob{
			MessageID: "m2", AudienceKind: "explicit", State: "pending",
			TargetCount: 3, DeliveredCount: 0, Attempts: 0, CreatedAt: 1, UpdatedAt: 2,
		}
		wantRawKeys(t, "explicit fanoutAdminJob", marshalToRaw(t, explicitJob),
			"messageId", "audienceKind", "state", "targetCount",
			"deliveredCount", "attempts", "createdAt", "updatedAt")
		failed := job
		failed.State = "failed"
		failed.LastError = &lastError
		failed.FailedAt = &failedAt
		failedObject := marshalToRaw(t, failed)
		wantRawKeys(t, "failed fanoutAdminJob", failedObject,
			"messageId", "audienceKind", "groupId", "state", "membershipVersion", "targetCount",
			"deliveredCount", "attempts", "lastError", "failedAt", "createdAt", "updatedAt")
		wantRawKeys(t, "fanoutListResponse", marshalToRaw(t, fanoutListResponse{
			Jobs: []fanoutAdminJob{job}, NextCursor: &cursor,
		}), "jobs", "nextCursor")
		wantRawKeys(t, "fanoutRetryResponse", marshalToRaw(t, fanoutRetryResponse{
			Success: true, Job: job,
		}), "success", "job")
	})

	t.Run("outboxDetailExtendedMetadata", func(t *testing.T) {
		message := store.Message{
			ID: "m1", SourceApp: "app", SenderPrincipal: "user:alice", SenderKind: "user",
			Kind: "kind", Subject: "s", Body: "b", IdempotencyKey: "key-12345", CreatedAt: 1,
			GroupID: &groupID, ThreadID: &threadID, ReplyToMessageID: &rootID,
		}
		groupRef := &store.GroupRef{ID: groupID, Label: "room", Kind: "room",
			PostPolicy: "members", MemberVisibility: "members"}
		threadRef := &store.ThreadRef{ID: threadID, Label: &label, RootMessageID: &rootID}
		fanout := &store.FanoutSummary{State: "failed", AudienceKind: "group",
			GroupID: &groupID, MembershipVersion: intPtr(2),
			RecipientLimit: 10, TargetCount: 10001, DeliveredCount: 5, Attempts: 3,
			LastError: &lastError, FailedAt: &failedAt}
		deliverySummary := &store.DeliverySummary{Unread: 2, Read: 1, Archived: 1, Deleted: 1, Total: 5}
		jobSummary := &store.EmailJobSummary{Pending: 1, Sending: 1, Sent: 1, Failed: 1, Skipped: 1, Total: 5}
		detail := outboxDetailResponse{
			Message: message, Deliveries: []store.Delivery{}, EmailJobs: []store.EmailJob{},
			Group: groupRef, Thread: threadRef, Fanout: fanout, RecipientLimit: 10,
			DeliverySummary: deliverySummary, EmailJobSummary: jobSummary,
			NextDeliveriesCursor: &cursor, NextEmailJobsCursor: &cursor,
			DeliveriesHasMore: true, EmailJobsHasMore: true,
		}
		object := marshalToRaw(t, detail)
		wantRawKeys(t, "outboxDetailResponse extended", object,
			"message", "deliveries", "emailJobs", "group", "thread", "fanout",
			"recipientLimit", "deliverySummary", "emailJobSummary",
			"nextDeliveriesCursor", "nextEmailJobsCursor",
			"deliveriesHasMore", "emailJobsHasMore")
		wantRawKeys(t, "groupRef", decodeRawObject(t, object["group"]),
			"id", "label", "kind", "postPolicy", "memberVisibility")
		wantRawKeys(t, "threadRef", decodeRawObject(t, object["thread"]),
			"id", "label", "rootMessageId")
		wantRawKeys(t, "outbox fanout", decodeRawObject(t, object["fanout"]),
			"state", "audienceKind", "groupId", "membershipVersion", "recipientLimit",
			"targetCount", "deliveredCount", "attempts", "lastError", "failedAt")
		wantRawKeys(t, "deliverySummary", decodeRawObject(t, object["deliverySummary"]),
			"unread", "read", "archived", "deleted", "total")
		wantRawKeys(t, "emailJobSummary", decodeRawObject(t, object["emailJobSummary"]),
			"pending", "sending", "sent", "failed", "skipped", "total")
		if got := string(object["deliveries"]); got != "[]" {
			t.Fatalf("empty deliveries = %s", got)
		}
		if got := string(object["emailJobs"]); got != "[]" {
			t.Fatalf("empty emailJobs = %s", got)
		}
	})
}

func intPtr(v int) *int { return &v }
