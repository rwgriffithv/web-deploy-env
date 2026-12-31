package httpapi

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func marshalToObject(t testing.TB, payload any) map[string]json.RawMessage {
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

func assertJSONKeys(t testing.TB, label string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	got := make([]string, 0, len(object))
	for key := range object {
		got = append(got, key)
	}
	sort.Strings(got)
	expected := append([]string(nil), want...)
	sort.Strings(expected)
	if strings.Join(got, ",") != strings.Join(expected, ",") {
		t.Fatalf("%s keys = %v, want %v", label, got, expected)
	}
}

func rawObject(t testing.TB, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("%s is not an object: %v", label, err)
	}
	return object
}

func TestGCWireResponseStructs(t *testing.T) {
	finished := int64(200)
	errorCode := store.GcErrorCodeInterrupted
	result := store.GcResult{
		DeliveriesPurged: 1, MessagesPurged: 2, EmailJobsPurged: 3,
		AudiencesPurged: 4, TombstonesCreated: 5, TombstonesPurged: 6,
		VerificationHashesCleared: 7, ModerationWarningsPurged: 8,
		ModerationEventsPurged: 9,
	}
	run := gcRunResponse{
		RunID: "run-1", Trigger: store.GcTriggerManual, State: store.GcStateCompleted,
		StartedAt: 100, UpdatedAt: 200, FinishedAt: &finished, ErrorCode: nil, Result: result,
	}
	object := marshalToObject(t, run)
	assertJSONKeys(t, "gcRunResponse", object,
		"runId", "trigger", "state", "startedAt", "updatedAt", "finishedAt", "errorCode", "result")
	if string(object["finishedAt"]) != "200" || string(object["errorCode"]) != "null" {
		t.Fatalf("finishedAt/errorCode = %s/%s", object["finishedAt"], object["errorCode"])
	}
	resultObject := rawObject(t, "result", object["result"])
	assertJSONKeys(t, "result", resultObject,
		"deliveriesPurged", "messagesPurged", "emailJobsPurged", "audiencesPurged",
		"tombstonesCreated", "tombstonesPurged", "verificationHashesCleared",
		"moderationWarningsPurged", "moderationEventsPurged")

	status := marshalToObject(t, gcStatusResponse{Run: &run})
	assertJSONKeys(t, "gcStatusResponse", status, "run")
	nullStatus := marshalToObject(t, gcStatusResponse{})
	assertJSONKeys(t, "gcStatusResponse null", nullStatus, "run")
	if string(nullStatus["run"]) != "null" {
		t.Fatalf("null run = %s", nullStatus["run"])
	}
	if _, present := object["hasMore"]; present {
		t.Fatal("gcRunResponse exposed hasMore")
	}
	errorRun := marshalToObject(t, gcRunResponse{ErrorCode: &errorCode})
	assertJSONKeys(t, "gcRunResponse error", errorRun,
		"runId", "trigger", "state", "startedAt", "updatedAt", "finishedAt", "errorCode", "result")
	if string(errorRun["errorCode"]) != `"interrupted"` {
		t.Fatalf("errorCode = %s", errorRun["errorCode"])
	}
}

func TestAdminEmailWireResponseStructs(t *testing.T) {
	next := int64(123)
	reason := "address_changed"
	lastError := "smtp_550"
	row := adminEmailJob{
		ID: "job-1", Purpose: store.EmailPurposeVerification, State: store.EmailStateFailed,
		Attempts: 2, NextAttemptAt: &next, CreatedAt: 100, UpdatedAt: 200,
		SkipReason: &reason, LastError: &lastError, SentAt: nil,
	}
	rowObject := marshalToObject(t, row)
	assertJSONKeys(t, "adminEmailJob", rowObject,
		"id", "purpose", "state", "attempts", "nextAttemptAt",
		"createdAt", "updatedAt", "skipReason", "lastError", "sentAt")
	if string(rowObject["sentAt"]) != "null" {
		t.Fatalf("sentAt = %s", rowObject["sentAt"])
	}
	for _, forbidden := range []string{"authSub", "deliveryId", "toAddress", "verificationUrl", "claimToken"} {
		if _, present := rowObject[forbidden]; present {
			t.Fatalf("adminEmailJob leaked %s", forbidden)
		}
	}
	list := marshalToObject(t, adminEmailJobsResponse{Jobs: []adminEmailJob{}, NextCursor: nil})
	assertJSONKeys(t, "adminEmailJobsResponse", list, "jobs", "nextCursor")
	if string(list["jobs"]) != "[]" || string(list["nextCursor"]) != "null" {
		t.Fatalf("empty list = jobs %s nextCursor %s", list["jobs"], list["nextCursor"])
	}
}

func TestStatsResponseUsesExactCounterKeys(t *testing.T) {
	object := marshalToObject(t, statsResponse{
		UptimeSeconds: 1,
		Counters:      metrics.CounterSnapshot{},
		Storage:       messageStorageStats{},
		EmailJobs:     store.EmailJobStats{},
	})
	assertJSONKeys(t, "statsResponse", object, "uptimeSeconds", "counters", "storage", "emailJobs")
	counters := rawObject(t, "counters", object["counters"])
	assertJSONKeys(t, "counters", counters,
		"requests", "rateLimited", "httpServerErrors",
		"emailSent", "emailRetried", "emailFailed", "emailSkipped", "emailReclaimed",
		"fanoutBatches", "fanoutCompleted", "fanoutFailed",
		"gcStarted", "gcCompleted", "gcFailed", "gcInterrupted")
}

func TestWriteJSONEncodesBeforeWritingStatus(t *testing.T) {
	var logs strings.Builder
	server := &Server{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	recorder := httptest.NewRecorder()
	server.writeJSON(recorder, 200, map[string]any{"bad": make(chan int)})
	if recorder.Code != 500 || recorder.Body.String() != `{"error":"internal_error"}` {
		t.Fatalf("marshal failure = %d %q", recorder.Code, recorder.Body.String())
	}
	recorder = httptest.NewRecorder()
	server.writeJSON(recorder, 202, successResponse{Success: true})
	if recorder.Code != 202 || recorder.Body.String() != `{"success":true}` {
		t.Fatalf("success = %d %q", recorder.Code, recorder.Body.String())
	}
}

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
