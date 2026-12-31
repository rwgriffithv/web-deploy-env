package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
)

func (e *env) signModeration(subject, action string) string {
	return e.auth.Sign("message_moderation", map[string]any{"action": action}, func(c *authkitjwt.Claims) {
		c.Subject = "user:" + subject
		c.ClientID = "app-client"
	})
}

func lexiconTerms(raw ...string) []string {
	return raw
}

func lexiconPutBody(expectedRevision any, terms any, mutators ...func(map[string]any)) []byte {
	fields := map[string]any{"expectedRevision": expectedRevision, "terms": terms}
	for _, mutate := range mutators {
		mutate(fields)
	}
	return mustJSON(fields)
}

func (e *env) putLexicon(t *testing.T, expectedRevision int, terms []string, mutators ...func(map[string]any)) map[string]any {
	t.Helper()
	response, payload := e.service(t, http.MethodPut, "/message/api/v1/admin/moderation/lexicon",
		lexiconPutBody(expectedRevision, terms, mutators...))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put lexicon = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)
}

func (e *env) moderationDetail(t *testing.T, authSub string) map[string]any {
	t.Helper()
	response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/users/"+authSub, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("moderation detail = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)
}

func (e *env) createManualWarning(t *testing.T, authSub, reason string, mutators ...func(map[string]any)) map[string]any {
	t.Helper()
	fields := map[string]any{"reason": reason}
	for _, mutate := range mutators {
		mutate(fields)
	}
	response, payload := e.service(t, http.MethodPost,
		"/message/api/v1/admin/moderation/users/"+authSub+"/warnings", mustJSON(fields))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create warning = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)["warning"].(map[string]any)
}

func (e *env) banUser(t *testing.T, authSub string, duration int, mutators ...func(map[string]any)) map[string]any {
	t.Helper()
	fields := map[string]any{"durationSeconds": duration}
	for _, mutate := range mutators {
		mutate(fields)
	}
	response, payload := e.service(t, http.MethodPost,
		"/message/api/v1/admin/moderation/users/"+authSub+"/ban", mustJSON(fields))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("ban user = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)["ban"].(map[string]any)
}

func TestModerationLexiconAdminCASAndEvents(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)

	// Service-token-only routes and strict query handling.
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		response, payload := e.anonymous(t, method, "/message/api/v1/admin/moderation/lexicon", nil)
		wantError(t, response, payload, 401, "unauthorized")
		response, payload = e.do(t, method, "/message/api/v1/admin/moderation/lexicon",
			map[string]string{"Authorization": "Bearer wrong"}, nil)
		wantError(t, response, payload, 401, "unauthorized")
		response, payload = e.capability(t, method, "/message/api/v1/admin/moderation/lexicon", aliceOwned, nil)
		wantError(t, response, payload, 401, "unauthorized")
	}
	response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/lexicon?x=1", nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/moderation/lexicon", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodDelete, "/message/api/v1/admin/moderation/lexicon", nil)
	wantError(t, response, payload, 404, "not_found")

	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/lexicon", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("initial lexicon = %d %s", response.StatusCode, payload)
	}
	initial := decodeJSON(t, payload)
	wantKeys(t, "lexicon", initial, "revision", "updatedAt", "terms")
	if initial["revision"] != float64(1) || initial["updatedAt"] != float64(0) ||
		len(initial["terms"].([]any)) != 0 {
		t.Fatalf("initial lexicon = %s", payload)
	}

	// Body and lexicon validation fail closed with stable codes.
	badBodies := []struct {
		name   string
		body   []byte
		status int
		code   string
	}{
		{"array body", []byte(`[]`), 400, "invalid_json_body"},
		{"malformed", []byte(`{`), 400, "invalid_json_body"},
		{"duplicate key", []byte(`{"expectedRevision":1,"expectedRevision":2,"terms":[]}`), 400, "invalid_request"},
		{"missing revision", mustJSON(map[string]any{"terms": []any{}}), 400, "invalid_request"},
		{"zero revision", lexiconPutBody(0, []any{}), 400, "invalid_request"},
		{"fractional revision", lexiconPutBody(1.5, []any{}), 400, "invalid_request"},
		{"string revision", lexiconPutBody("1", []any{}), 400, "invalid_request"},
		{"missing terms", mustJSON(map[string]any{"expectedRevision": 1}), 400, "invalid_lexicon"},
		{"null terms", lexiconPutBody(1, nil), 400, "invalid_lexicon"},
		{"object terms", lexiconPutBody(1, map[string]any{}), 400, "invalid_lexicon"},
		{"unknown field", lexiconPutBody(1, []any{}, func(p map[string]any) { p["extra"] = true }), 400, "invalid_request"},
		{"bad actor", lexiconPutBody(1, []any{}, func(p map[string]any) { p["actorAuthSub"] = "bad actor" }), 400, "invalid_request"},
		{"null actor", lexiconPutBody(1, []any{}, func(p map[string]any) { p["actorAuthSub"] = nil }), 400, "invalid_request"},
		{"term object", lexiconPutBody(1, []any{map[string]any{"term": "x", "action": "block"}}), 400, "invalid_lexicon"},
		{"term wrong type", lexiconPutBody(1, []any{1}), 400, "invalid_lexicon"},
		{"term null", lexiconPutBody(1, []any{nil}), 400, "invalid_lexicon"},
		{"empty term", lexiconPutBody(1, lexiconTerms("")), 400, "invalid_lexicon"},
		{"blank term", lexiconPutBody(1, lexiconTerms(" \t ")), 400, "invalid_lexicon"},
		{"duplicate normalized", lexiconPutBody(1, lexiconTerms("Bad\u200bWord", "badword")), 400, "invalid_lexicon"},
		{"oversized term runes", lexiconPutBody(1, lexiconTerms(strings.Repeat("a", 129))), 400, "invalid_lexicon"},
		{"oversized term bytes", lexiconPutBody(1, lexiconTerms(strings.Repeat("禁", 171))), 400, "invalid_lexicon"},
	}
	for _, tc := range badBodies {
		response, payload = e.service(t, http.MethodPut, "/message/api/v1/admin/moderation/lexicon", tc.body)
		if response.StatusCode != tc.status {
			t.Fatalf("%s: status = %d body=%s, want %d", tc.name, response.StatusCode, payload, tc.status)
		}
		wantError(t, response, payload, tc.status, tc.code)
	}
	tooMany := make([]string, 5001)
	for i := range tooMany {
		tooMany[i] = "term-" + strings.Repeat("x", i%10)
	}
	response, payload = e.service(t, http.MethodPut, "/message/api/v1/admin/moderation/lexicon",
		lexiconPutBody(1, tooMany))
	wantError(t, response, payload, 400, "invalid_lexicon")

	// Failure above must leave revision 1 and no lexicon event.
	_, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/lexicon", nil)
	if decodeJSON(t, payload)["revision"] != float64(1) {
		t.Fatalf("failed put changed revision: %s", payload)
	}

	// Successful replacement compiles before committing; raw terms are
	// returned in canonical normalized-key order.
	terms := lexiconTerms("Severe", "Bad\u200bWord")
	lexicon := e.putLexicon(t, 1, terms, func(p map[string]any) { p["actorAuthSub"] = "alice-admin" })
	wantKeys(t, "lexicon", lexicon, "revision", "updatedAt", "terms")
	if lexicon["revision"] != float64(2) || lexicon["updatedAt"] != float64(e.clock.Unix()) {
		t.Fatalf("lexicon = %s", mustJSON(lexicon))
	}
	gotTerms := lexicon["terms"].([]any)
	if len(gotTerms) != 2 || gotTerms[0] != "Bad\u200bWord" || gotTerms[1] != "Severe" {
		t.Fatalf("lexicon terms = %v", gotTerms)
	}
	// Stale revision conflicts.
	response, payload = e.service(t, http.MethodPut, "/message/api/v1/admin/moderation/lexicon",
		lexiconPutBody(1, []any{}))
	wantError(t, response, payload, 409, "lexicon_conflict")

	// Empty replacement is valid; updatedAt and events advance.
	e.clock = e.clock.Add(5 * time.Second)
	empty := e.putLexicon(t, 2, []string{})
	if empty["revision"] != float64(3) || empty["updatedAt"] != float64(e.clock.Unix()) ||
		len(empty["terms"].([]any)) != 0 {
		t.Fatalf("empty lexicon = %s", mustJSON(empty))
	}
	_, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/lexicon", nil)
	fetched := decodeJSON(t, payload)
	if fetched["revision"] != float64(3) || len(fetched["terms"].([]any)) != 0 {
		t.Fatalf("fetched lexicon = %s", payload)
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/events?limit=10", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("events = %d %s", response.StatusCode, payload)
	}
	events := decodeJSON(t, payload)["events"].([]any)
	if len(events) != 2 {
		t.Fatalf("events = %s", payload)
	}
	newest := events[0].(map[string]any)
	wantKeys(t, "event", newest, "seq", "kind", "actor", "detail", "createdAt")
	if newest["kind"] != "lexicon_replaced" || newest["actor"] != "service:api" ||
		newest["detail"] != "revision=3 terms=0" || newest["createdAt"] != float64(e.clock.Unix()) {
		t.Fatalf("newest event = %v", newest)
	}
	older := events[1].(map[string]any)
	if older["detail"] != "revision=2 terms=2" || older["actor"] != "admin:alice-admin" {
		t.Fatalf("older event = %v", older)
	}
}

func TestModerationSelfStatusWarningsAckAndAdminHistory(t *testing.T) {
	e := newGroupEnv(t)
	base := "/message/api/v1/admin/moderation/users/alice"

	// Manual warning validation.
	response, payload := e.service(t, http.MethodPost, base+"/warnings", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, base+"/warnings", []byte(`{"reason":1}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, base+"/warnings",
		[]byte(`{"reason":"ok","extra":true}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, base+"/warnings",
		[]byte(`{"reason":"ok","actorAuthSub":"bad actor"}`))
	wantError(t, response, payload, 400, "invalid_request")
	for _, reason := range []string{"", "   ", "line\nbreak", "nul\x00byte", strings.Repeat("a", 257)} {
		response, payload = e.service(t, http.MethodPost, base+"/warnings",
			mustJSON(map[string]any{"reason": reason}))
		wantError(t, response, payload, 400, "invalid_reason")
	}
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/moderation/users/bad%20sub/warnings",
		[]byte(`{"reason":"ok"}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.anonymous(t, http.MethodPost, base+"/warnings", []byte(`{"reason":"ok"}`))
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodGet, base+"/warnings", nil)
	wantError(t, response, payload, 404, "not_found")

	// Create three warnings with explicit actor labels and ordered times.
	first := e.createManualWarning(t, "alice", "  First warning  ", func(p map[string]any) {
		p["actorAuthSub"] = "root"
	})
	wantKeys(t, "warning", first, "id", "reason", "issuedBy", "createdAt")
	if first["reason"] != "First warning" ||
		first["issuedBy"] != "admin:root" || first["createdAt"] != float64(e.clock.Unix()) {
		t.Fatalf("first warning = %v", first)
	}
	firstID := first["id"].(string)
	e.clock = e.clock.Add(time.Second)
	second := e.createManualWarning(t, "alice", "Second warning")
	secondID := second["id"].(string)
	if second["issuedBy"] != "service:api" {
		t.Fatalf("default actor warning = %v", second)
	}
	e.clock = e.clock.Add(time.Second)
	third := e.createManualWarning(t, "alice", "Third warning")
	thirdID := third["id"].(string)

	// Self status capability and action-claim checks.
	aliceStatus := e.signModeration("alice", "status")
	aliceAck := e.signModeration("alice", "acknowledge")
	bobAck := e.signModeration("bob", "acknowledge")
	response, payload = e.anonymous(t, http.MethodGet, "/message/api/v1/moderation/status", nil)
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status", e.signRead("alice", "inbox"), nil)
	wantError(t, response, payload, 401, "invalid_capability")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status", aliceAck, nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status", aliceStatus, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("moderation status = %d %s", response.StatusCode, payload)
	}
	status := decodeJSON(t, payload)
	wantKeys(t, "moderation status", status, "activeBan", "warnings")
	if status["activeBan"] != nil {
		t.Fatalf("unexpected active ban = %v", status["activeBan"])
	}
	warnings := status["warnings"].([]any)
	if len(warnings) != 3 {
		t.Fatalf("status warnings = %s", payload)
	}
	wantKeys(t, "user warning", warnings[0].(map[string]any), "id", "reason", "createdAt")
	if warnings[0].(map[string]any)["id"] != thirdID ||
		warnings[0].(map[string]any)["reason"] != "Third warning" {
		t.Fatalf("warnings order = %s", payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status?x=1", aliceStatus, nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/moderation/status", nil)
	wantError(t, response, payload, 401, "capability_required")

	// Acknowledge action/auth/body checks and idempotent self ack.
	ackPath := "/message/api/v1/moderation/warnings/" + firstID + "/acknowledge"
	response, payload = e.anonymous(t, http.MethodPost, ackPath, nil)
	wantError(t, response, payload, 401, "capability_required")
	response, payload = e.capability(t, http.MethodPost, ackPath, aliceStatus, nil)
	wantError(t, response, payload, 403, "capability_scope")
	response, payload = e.capability(t, http.MethodPost, ackPath, bobAck, nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.capability(t, http.MethodPost, ackPath+"?x=1", aliceAck, nil)
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, ackPath, aliceAck, []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, ackPath, aliceAck, nil)
	if response.StatusCode != http.StatusOK || string(payload) != `{"success":true}` {
		t.Fatalf("ack = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, ackPath, aliceAck, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("ack replay = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/moderation/warnings/missing-warning/acknowledge", aliceAck, nil)
	wantError(t, response, payload, 404, "not_found")

	// Status now hides the acknowledged warning, while admin history retains it.
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status", aliceStatus, nil)
	status = decodeJSON(t, payload)
	if len(status["warnings"].([]any)) != 2 {
		t.Fatalf("status after ack = %s", payload)
	}
	for _, raw := range status["warnings"].([]any) {
		if raw.(map[string]any)["id"] == firstID {
			t.Fatalf("acknowledged warning stayed in status: %s", payload)
		}
	}
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status", e.signModeration("bob", "status"), nil)
	bobStatus := decodeJSON(t, payload)
	if bobStatus["activeBan"] != nil || len(bobStatus["warnings"].([]any)) != 0 {
		t.Fatalf("bob status = %s", payload)
	}

	// Admin revoke of an acknowledged warning conflicts; revoking second works
	// once, then disappears from status and can no longer be acknowledged.
	response, payload = e.service(t, http.MethodPost, base+"/warnings/"+firstID+"/revoke", []byte(`{}`))
	wantError(t, response, payload, 409, "warning_not_active")
	response, payload = e.service(t, http.MethodPost, base+"/warnings/"+secondID+"/revoke",
		mustJSON(map[string]any{"actorAuthSub": "root"}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("revoke warning = %d %s", response.StatusCode, payload)
	}
	revoked := decodeJSON(t, payload)["warning"].(map[string]any)
	if revoked["id"] != secondID || revoked["revokedAt"] != float64(e.clock.Unix()) ||
		revoked["revokedBy"] != "admin:root" {
		t.Fatalf("revoked warning = %v", revoked)
	}
	response, payload = e.service(t, http.MethodPost, base+"/warnings/"+secondID+"/revoke", []byte(`{}`))
	wantError(t, response, payload, 409, "warning_not_active")
	response, payload = e.service(t, http.MethodPost, base+"/warnings/missing-warning/revoke", []byte(`{}`))
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/admin/moderation/users/bad%20sub/warnings/"+secondID+"/revoke", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/moderation/warnings/"+secondID+"/acknowledge", aliceAck, nil)
	wantError(t, response, payload, 404, "not_found")

	// Admin detail exposes summaries and admin-only fields.
	detail := e.moderationDetail(t, "alice")
	wantKeys(t, "detail", detail, "authSub", "activeBan", "warningSummary", "warnings")
	for _, rawWarning := range detail["warnings"].([]any) {
		item := rawWarning.(map[string]any)
		for _, forbidden := range []string{"source", "matchedTerm", "messageId"} {
			if _, present := item[forbidden]; present {
				t.Fatalf("admin warning exposes removed field %q: %v", forbidden, item)
			}
		}
	}
	if detail["authSub"] != "alice" || detail["activeBan"] != nil {
		t.Fatalf("detail = %s", mustJSON(detail))
	}
	summary := detail["warningSummary"].(map[string]any)
	wantKeys(t, "warning summary", summary, "active", "acknowledged", "revoked", "total")
	if summary["active"] != float64(1) || summary["acknowledged"] != float64(1) ||
		summary["revoked"] != float64(1) || summary["total"] != float64(3) {
		t.Fatalf("summary = %v", summary)
	}
	history := detail["warnings"].([]any)
	if len(history) != 3 {
		t.Fatalf("detail warnings = %s", mustJSON(detail))
	}
	byID := map[string]map[string]any{}
	for _, raw := range history {
		item := raw.(map[string]any)
		byID[item["id"].(string)] = item
	}
	if _, ok := byID[firstID]["acknowledgedAt"]; !ok {
		t.Fatalf("acked warning history = %v", byID[firstID])
	}
	if _, ok := byID[secondID]["revokedBy"]; !ok {
		t.Fatalf("revoked warning history = %v", byID[secondID])
	}
	if byID[thirdID]["id"] != thirdID {
		t.Fatalf("third warning missing = %v", byID)
	}
	// Status contains only the remaining active warning.
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status", aliceStatus, nil)
	status = decodeJSON(t, payload)
	if len(status["warnings"].([]any)) != 1 ||
		status["warnings"].([]any)[0].(map[string]any)["id"] != thirdID {
		t.Fatalf("status after revoke = %s", payload)
	}
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/admin/moderation/users/summaries", []byte(`{"authSubs":["alice"]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("summaries after warnings = %d %s", response.StatusCode, payload)
	}
	summaryUser := decodeJSON(t, payload)["users"].([]any)[0].(map[string]any)
	if summaryUser["unacknowledgedWarnings"] != float64(1) || summaryUser["totalWarnings"] != float64(3) {
		t.Fatalf("summary counts = %s", payload)
	}
	emptyDetail := e.moderationDetail(t, "bob")
	if emptyDetail["activeBan"] != nil || len(emptyDetail["warnings"].([]any)) != 0 {
		t.Fatalf("bob detail = %s", mustJSON(emptyDetail))
	}
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/users/bad%20sub", nil)
	wantError(t, response, payload, 400, "invalid_request")
}

func TestModerationAdminBansSummariesDetailsAndEvents(t *testing.T) {
	e := newGroupEnv(t)
	base := "/message/api/v1/admin/moderation/users"

	// Service-token gate and method checks.
	response, payload := e.anonymous(t, http.MethodPost, base+"/alice/ban", []byte(`{"durationSeconds":60}`))
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodGet, base+"/alice/ban", nil)
	wantError(t, response, payload, 404, "not_found")
	response, payload = e.service(t, http.MethodPost, base+"/bad%20sub/ban", []byte(`{"durationSeconds":60}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, base+"/bad%20sub/unban", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")

	// Duration and reason validation.
	for _, body := range []string{
		`{}`, `{"durationSeconds":0}`, `{"durationSeconds":-1}`,
		`{"durationSeconds":315360001}`, `{"durationSeconds":1.5}`,
		`{"durationSeconds":"60"}`, `{"durationSeconds":true}`,
		`{"durationSeconds":null}`, `{"durationSeconds":[60]}`,
	} {
		response, payload = e.service(t, http.MethodPost, base+"/alice/ban", []byte(body))
		wantError(t, response, payload, 400, "invalid_duration")
	}
	for _, body := range []string{
		`{"durationSeconds":60,"reason":""}`,
		`{"durationSeconds":60,"reason":"   "}`,
		`{"durationSeconds":60,"reason":"bad\nreason"}`,
		`{"durationSeconds":60,"reason":"` + strings.Repeat("a", 257) + `"}`,
	} {
		response, payload = e.service(t, http.MethodPost, base+"/alice/ban", []byte(body))
		wantError(t, response, payload, 400, "invalid_reason")
	}
	for _, body := range []string{
		`{"durationSeconds":60,"reason":1}`,
		`{"durationSeconds":60,"reason":null}`,
		`{"durationSeconds":60,"extra":true}`,
		`{"durationSeconds":60,"actorAuthSub":"bad actor"}`,
	} {
		response, payload = e.service(t, http.MethodPost, base+"/alice/ban", []byte(body))
		wantError(t, response, payload, 400, "invalid_request")
	}

	// Issue a timed ban with metadata; the response and detail expose it.
	now := e.clock.Unix()
	ban := e.banUser(t, "alice", 3600, func(p map[string]any) {
		p["reason"] = "  Spam wave  "
		p["actorAuthSub"] = "root"
	})
	wantKeys(t, "ban", ban, "bannedUntil", "reason", "issuedBy", "issuedAt", "updatedAt")
	if ban["bannedUntil"] != float64(now+3600) || ban["reason"] != "Spam wave" ||
		ban["issuedBy"] != "admin:root" || ban["issuedAt"] != float64(now) ||
		ban["updatedAt"] != float64(now) {
		t.Fatalf("ban = %v", ban)
	}
	detail := e.moderationDetail(t, "alice")
	if detail["activeBan"] == nil {
		t.Fatalf("detail missing active ban: %s", mustJSON(detail))
	}
	active := detail["activeBan"].(map[string]any)
	wantKeys(t, "active ban", active, "bannedUntil", "reason", "issuedBy", "issuedAt", "updatedAt")
	if active["bannedUntil"] != ban["bannedUntil"] || active["reason"] != "Spam wave" {
		t.Fatalf("detail active ban = %v", active)
	}

	// Page summaries: valid, dedupe validation, bounds, and shape.
	summariesPath := "/message/api/v1/admin/moderation/users/summaries"
	response, payload = e.anonymous(t, http.MethodPost, summariesPath, []byte(`{"authSubs":["alice"]}`))
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.service(t, http.MethodGet, summariesPath, nil)
	wantError(t, response, payload, 404, "not_found")
	for _, body := range []string{
		`{}`, `{"authSubs":null}`, `{"authSubs":"alice"}`,
		`{"authSubs":["alice","alice"]}`, `{"authSubs":["bad sub"]}`,
		`{"authSubs":["alice"],"extra":1}`, `[]`,
	} {
		response, payload = e.service(t, http.MethodPost, summariesPath, []byte(body))
		if body == `[]` {
			wantError(t, response, payload, 400, "invalid_json_body")
		} else {
			wantError(t, response, payload, 400, "invalid_request")
		}
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = "user-" + strings.Repeat("x", i+1)
	}
	response, payload = e.service(t, http.MethodPost, summariesPath, mustJSON(map[string]any{"authSubs": many}))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, summariesPath+"?x=1", []byte(`{"authSubs":["alice"]}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, summariesPath, []byte(`{"authSubs":["alice","bob"]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("summaries = %d %s", response.StatusCode, payload)
	}
	users := decodeJSON(t, payload)["users"].([]any)
	if len(users) != 2 {
		t.Fatalf("summaries = %s", payload)
	}
	aliceSummary := users[0].(map[string]any)
	aliceSummaryKeys := []string{"authSub", "activeBan", "unacknowledgedWarnings", "totalWarnings"}
	wantKeys(t, "user summary", aliceSummary, aliceSummaryKeys...)
	if aliceSummary["authSub"] != "alice" || aliceSummary["activeBan"] == nil ||
		aliceSummary["unacknowledgedWarnings"] != float64(0) ||
		aliceSummary["totalWarnings"] != float64(0) {
		t.Fatalf("alice summary = %v", aliceSummary)
	}
	bobSummary := users[1].(map[string]any)
	wantKeys(t, "user summary", bobSummary, aliceSummaryKeys...)
	if bobSummary["activeBan"] != nil {
		t.Fatalf("bob summary = %v", bobSummary)
	}
	response, payload = e.service(t, http.MethodPost, summariesPath, []byte(`{"authSubs":[]}`))
	if response.StatusCode != http.StatusOK || string(payload) != `{"users":[]}` {
		t.Fatalf("empty summaries = %d %s", response.StatusCode, payload)
	}

	// Issuing again replaces the row from the new now; optional reason absent.
	e.clock = e.clock.Add(10 * time.Second)
	replacedNow := e.clock.Unix()
	replaced := e.banUser(t, "alice", 60)
	wantKeys(t, "ban without reason", replaced, "bannedUntil", "issuedBy", "issuedAt", "updatedAt")
	if replaced["bannedUntil"] != float64(replacedNow+60) ||
		replaced["issuedBy"] != "service:api" || replaced["issuedAt"] != float64(replacedNow) {
		t.Fatalf("replaced ban = %v", replaced)
	}

	// Expired bans stop applying at banned_until and cannot be lifted.
	e.banUser(t, "bob", 5, func(p map[string]any) { p["reason"] = "short" })
	e.clock = e.clock.Add(5 * time.Second)
	response, payload = e.service(t, http.MethodGet, base+"/bob", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("bob detail = %d %s", response.StatusCode, payload)
	}
	bobDetail := decodeJSON(t, payload)
	if bobDetail["activeBan"] != nil {
		t.Fatalf("expired ban active: %s", payload)
	}
	response, payload = e.service(t, http.MethodPost, base+"/bob/unban", []byte(`{}`))
	wantError(t, response, payload, 409, "user_not_banned")
	response, payload = e.service(t, http.MethodPost, base+"/nobody/unban", []byte(`{}`))
	wantError(t, response, payload, 409, "user_not_banned")

	// Active unban succeeds once and adds an audit event.
	response, payload = e.service(t, http.MethodPost, base+"/alice/unban",
		mustJSON(map[string]any{"actorAuthSub": "root"}))
	if response.StatusCode != http.StatusOK || string(payload) != `{"success":true}` {
		t.Fatalf("unban = %d %s", response.StatusCode, payload)
	}
	response, payload = e.service(t, http.MethodPost, base+"/alice/unban", []byte(`{}`))
	wantError(t, response, payload, 409, "user_not_banned")
	response, payload = e.service(t, http.MethodPost, base+"/alice/unban", []byte(`{"extra":1}`))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.service(t, http.MethodPost, base+"/alice/unban", []byte(`{"actorAuthSub":"bad actor"}`))
	wantError(t, response, payload, 400, "invalid_request")
	if active := e.moderationDetail(t, "alice")["activeBan"]; active != nil {
		t.Fatalf("alice ban remained after unban: %v", active)
	}

	// Audit events contain metadata only and paginate with a sealed cursor.
	eventsPath := "/message/api/v1/admin/moderation/events"
	response, payload = e.anonymous(t, http.MethodGet, eventsPath, nil)
	wantError(t, response, payload, 401, "unauthorized")
	for _, query := range []string{"?limit=0", "?limit=101", "?limit=x", "?x=1"} {
		response, payload = e.service(t, http.MethodGet, eventsPath+query, nil)
		wantError(t, response, payload, 400, "invalid_request")
	}
	response, payload = e.service(t, http.MethodGet, eventsPath+"?cursor=bad", nil)
	wantError(t, response, payload, 400, "invalid_cursor")
	response, payload = e.service(t, http.MethodGet, eventsPath+"?limit=2", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("events = %d %s", response.StatusCode, payload)
	}
	pageOne := decodeJSON(t, payload)
	wantKeys(t, "events", pageOne, "events", "nextCursor")
	firstPageEvents := pageOne["events"].([]any)
	if len(firstPageEvents) != 2 {
		t.Fatalf("first events page = %s", payload)
	}
	event := firstPageEvents[0].(map[string]any)
	wantKeys(t, "event", event, "seq", "kind", "authSub", "actor", "createdAt")
	if event["kind"] != "ban_lifted" || event["authSub"] != "alice" || event["actor"] != "admin:root" {
		t.Fatalf("latest event = %v", event)
	}
	if strings.Contains(payload2String(firstPageEvents), "Spam wave") {
		t.Fatalf("events leaked ban reason: %s", payload)
	}
	cursor := pageOne["nextCursor"].(string)
	response, payload = e.service(t, http.MethodGet, eventsPath+"?limit=2&cursor="+cursor, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("events page 2 = %d %s", response.StatusCode, payload)
	}
	pageTwo := decodeJSON(t, payload)
	secondPageEvents := pageTwo["events"].([]any)
	if len(secondPageEvents) == 0 || len(secondPageEvents) > 2 {
		t.Fatalf("second events page = %s", payload)
	}
	firstSeq := firstPageEvents[1].(map[string]any)["seq"].(float64)
	if secondPageEvents[0].(map[string]any)["seq"].(float64) >= firstSeq {
		t.Fatalf("events cursor order = %s", payload)
	}
	// Cursor sealed for a different route is rejected.
	otherCursor, err := e.server.cursors.SealSeq("other_route", 1)
	if err == nil {
		response, payload = e.service(t, http.MethodGet, eventsPath+"?cursor="+otherCursor, nil)
		wantError(t, response, payload, 400, "invalid_cursor")
	}
}

func payload2String(value any) string {
	return string(mustJSON(value))
}

func (e *env) moderationTotalWarnings(t *testing.T, authSub string) int {
	t.Helper()
	detail := e.moderationDetail(t, authSub)
	return int(detail["warningSummary"].(map[string]any)["total"].(float64))
}

func (e *env) storageStats(t *testing.T) map[string]any {
	t.Helper()
	response, payload := e.service(t, http.MethodGet, "/message/api/v1/admin/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)["storage"].(map[string]any)
}

func TestModerationContentContractsBlockAndReplay(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)
	aliceRead := e.signRead("alice", "both")
	aliceStatus := e.signModeration("alice", "status")

	e.putLexicon(t, 1, lexiconTerms("ForbiddenWord"))
	group := e.createGroup(t, aliceOwned,
		groupPayload("moderated", "Moderated", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)

	// moderationText contract on all capability envelope-send shapes.
	for name, mutate := range map[string]func(map[string]any){
		"missing":  func(p map[string]any) { delete(p, "moderationText") },
		"null":     func(p map[string]any) { p["moderationText"] = nil },
		"number":   func(p map[string]any) { p["moderationText"] = 42 },
		"array":    func(p map[string]any) { p["moderationText"] = []any{"x"} },
		"too-larg": func(p map[string]any) { p["moderationText"] = strings.Repeat("a", 65537) },
	} {
		response, payload := e.capability(t, http.MethodPost,
			"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
			envelopeFields("contract-"+name, mutate))
		if response.StatusCode != 400 {
			t.Fatalf("%s moderationText status = %d %s", name, response.StatusCode, payload)
		}
		wantError(t, response, payload, 400, "invalid_request")
	}
	// Empty moderationText and exact max bytes are valid for plaintext.
	response, payload := e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("contract-max-text", func(p map[string]any) {
			p["moderationText"] = strings.Repeat("a", 65536)
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("max moderationText = %d %s", response.StatusCode, payload)
	}
	// Service-token sends are exempt and keep their strict shape.
	response, payload = e.service(t, http.MethodPost, "/message/api/v1/service/messages",
		serviceSendPayload([]string{"bob"}, "service-moderation-field", func(p map[string]any) {
			p["moderationText"] = "clean"
		}))
	wantError(t, response, payload, 400, "invalid_request")

	// Managed direct conversation also requires moderationText.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/direct-groups", aliceSend,
		withFields(map[string]any{
			"recipients": []string{"bob"}, "displayName": "Direct Managed",
			"contentProtection": "managed", "clientKey": "direct-managed-key",
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("managed direct create = %d %s", response.StatusCode, payload)
	}
	directID := decodeJSON(t, payload)["group"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+directID+"/messages", aliceSend,
		envelopeFields("managed-missing-text", func(p map[string]any) {
			p["contentProtection"] = "managed"
			delete(p, "moderationText")
		}))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+directID+"/messages", aliceSend,
		envelopeFields("managed-valid-text", func(p map[string]any) {
			p["contentProtection"] = "managed"
			p["moderationText"] = "clean managed text"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("managed send = %d %s", response.StatusCode, payload)
	}

	// E2EE rejects moderationText presence and works without it.
	e2eeGroup := e.createGroup(t, aliceOwned,
		groupPayload("secretroom", "Secret", "e2ee", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+e2eeGroup+"/messages", aliceSend,
		envelopeFields("e2ee-valid-key", func(p map[string]any) {
			p["contentProtection"] = "e2ee"
			delete(p, "moderationText")
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("e2ee send = %d %s", response.StatusCode, payload)
	}
	for name, value := range map[string]any{"empty": "", "text": "anything", "null": nil} {
		mutate := func(p map[string]any) {
			p["contentProtection"] = "e2ee"
			p["moderationText"] = value
		}
		response, payload = e.capability(t, http.MethodPost,
			"/message/api/v1/groups/"+e2eeGroup+"/messages", aliceSend,
			envelopeFields("e2ee-reject-"+name, mutate))
		wantError(t, response, payload, 400, "invalid_request")
	}
	// E2EE content is never scanned: an envelope containing a block term in
	// its opaque bytes is delivered without moderation inspection.
	// (moderationText is forbidden for E2EE, so only app-readable content is
	// scanned.)

	// Standalone root for thread-create contract checks and block checks.
	rootSent := e.serviceSend(t, "sys-app", []string{"alice", "bob"}, "root-moderation-key")
	rootID := rootSent["message"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "thread-missing-text",
			"contentProtection": "plaintext", "contentEnvelope": testEnvelope,
		}))
	wantError(t, response, payload, 400, "invalid_request")
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "thread-e2ee-with-text",
			"contentProtection": "e2ee", "contentEnvelope": testEnvelope,
			"moderationText": "anything",
		}))
	wantError(t, response, payload, 400, "invalid_request")

	// Sealed audience send contract.
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"moderation-audience"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("audience create = %d %s", response.StatusCode, payload)
	}
	audienceID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/entries", aliceSend,
		mustJSON(map[string]any{"add": []string{"bob"}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("audience entries = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("audience seal = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
		envelopeFields("audience-missing-text", func(p map[string]any) { delete(p, "moderationText") }))
	wantError(t, response, payload, 400, "invalid_request")

	// Block rejects before any persistence; the same idempotency key remains
	// usable for clean content. No warning, event, or tombstone is created.
	beforeBlock := e.storageStats(t)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("blocked-send-key", func(p map[string]any) {
			p["moderationText"] = "please ForbiddenWord here"
		}))
	wantError(t, response, payload, 403, "content_blocked")
	if strings.Contains(string(payload), "ForbiddenWord") {
		t.Fatalf("blocked error leaked matched text: %s", payload)
	}
	afterBlock := e.storageStats(t)
	for _, key := range []string{"messages", "deliveries", "tombstones"} {
		if beforeBlock[key] != afterBlock[key] {
			t.Fatalf("blocked send persisted storage %s: before=%v after=%v", key, beforeBlock[key], afterBlock[key])
		}
	}
	if got := e.moderationTotalWarnings(t, "alice"); got != 0 {
		t.Fatalf("blocked send created warnings: %d", got)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("blocked-send-key", func(p map[string]any) {
			p["moderationText"] = "clean replacement text"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("clean retry after block = %d %s", response.StatusCode, payload)
	}
	cleanRootID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)

	// Create a message that is clean under the initial lexicon; it will be
	// replayed after the lexicon changes to reject its text.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("pre-update-calm-key", func(p map[string]any) {
			p["moderationText"] = "calm"
			p["senderDisplayName"] = "Alice"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("pre-update message = %d %s", response.StatusCode, payload)
	}
	preUpdateMessageID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)

	// Sender display name snapshot and group name checks block before
	// persistence.
	beforeDisplay := e.storageStats(t)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("blocked-display-key", func(p map[string]any) {
			p["moderationText"] = "clean"
			p["senderDisplayName"] = "ForbiddenWord"
		}))
	wantError(t, response, payload, 403, "content_blocked")
	afterDisplay := e.storageStats(t)
	for _, key := range []string{"messages", "deliveries", "tombstones"} {
		if beforeDisplay[key] != afterDisplay[key] {
			t.Fatalf("blocked display persisted storage %s: before=%v after=%v", key, beforeDisplay[key], afterDisplay[key])
		}
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/groups", aliceOwned,
		groupPayload("blockedgroup", "ForbiddenWord", "plaintext", "members", "members", 10))
	wantError(t, response, payload, 403, "content_blocked")
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups?limit=50",
		e.signReadGroupScope("alice", "none"), nil)
	if strings.Contains(string(payload), "blockedgroup") {
		t.Fatalf("blocked group persisted: %s", payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+groupID, aliceOwned,
		[]byte(`{"displayName":"ForbiddenWord"}`))
	wantError(t, response, payload, 403, "content_blocked")
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/groups/"+groupID,
		e.signReadGroupScope("alice", "member"), nil)
	if decodeJSON(t, payload)["group"].(map[string]any)["displayName"] != "Moderated" {
		t.Fatalf("blocked patch changed group: %s", payload)
	}

	// Block on thread create persists nothing; retry under the same key with a
	// clean label succeeds. No warning is created, and replay stays idempotent.
	beforeThreadBlock := e.storageStats(t)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": cleanRootID, "label": "forbiddenword",
			"idempotencyKey": "thread-blocked-key", "contentProtection": "plaintext",
			"contentEnvelope": testEnvelope, "moderationText": "clean thread label",
		}))
	wantError(t, response, payload, 403, "content_blocked")
	afterThreadBlock := e.storageStats(t)
	for _, key := range []string{"messages", "deliveries", "tombstones"} {
		if beforeThreadBlock[key] != afterThreadBlock[key] {
			t.Fatalf("blocked thread persisted storage %s: before=%v after=%v",
				key, beforeThreadBlock[key], afterThreadBlock[key])
		}
	}
	threadBody := withFields(map[string]any{
		"rootMessageId": cleanRootID, "label": "general",
		"idempotencyKey": "thread-blocked-key", "contentProtection": "plaintext",
		"contentEnvelope": testEnvelope, "moderationText": "clean thread label",
		"senderDisplayName": "Alice",
	})
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, threadBody)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("thread create after block = %d %s", response.StatusCode, payload)
	}
	threadCreated := decodeJSON(t, payload)
	threadID := threadCreated["thread"].(map[string]any)["id"].(string)
	if got := e.moderationTotalWarnings(t, "alice"); got != 0 {
		t.Fatalf("thread create created warnings: %d", got)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend, threadBody)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["idempotentReplay"] != true {
		t.Fatalf("thread replay = %d %s", response.StatusCode, payload)
	}
	if got := e.moderationTotalWarnings(t, "alice"); got != 0 {
		t.Fatalf("thread replay duplicated warning: %d", got)
	}
	// Thread reply contract and blocked reply fail without persistence.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", bobSend,
		envelopeFields("thread-reply-missing", func(p map[string]any) { delete(p, "moderationText") }))
	wantError(t, response, payload, 400, "invalid_request")
	beforeReplyBlock := e.storageStats(t)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", bobSend,
		envelopeFields("thread-reply-blocked", func(p map[string]any) {
			p["moderationText"] = "ForbiddenWord"
		}))
	wantError(t, response, payload, 403, "content_blocked")
	afterReplyBlock := e.storageStats(t)
	for _, key := range []string{"messages", "deliveries", "tombstones"} {
		if beforeReplyBlock[key] != afterReplyBlock[key] {
			t.Fatalf("blocked reply persisted storage %s: before=%v after=%v",
				key, beforeReplyBlock[key], afterReplyBlock[key])
		}
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/threads/"+threadID+"/messages", bobSend,
		envelopeFields("thread-reply-clean", func(p map[string]any) {
			p["moderationText"] = "clean reply"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("clean thread reply = %d %s", response.StatusCode, payload)
	}

	// Audience send block leaves the sealed audience sendable under the same
	// key with clean content.
	beforeAudienceBlock := e.storageStats(t)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
		envelopeFields("audience-send-key", func(p map[string]any) {
			p["moderationText"] = "ForbiddenWord"
		}))
	wantError(t, response, payload, 403, "content_blocked")
	afterAudienceBlock := e.storageStats(t)
	for _, key := range []string{"messages", "deliveries", "tombstones"} {
		if beforeAudienceBlock[key] != afterAudienceBlock[key] {
			t.Fatalf("blocked audience persisted storage %s: before=%v after=%v",
				key, beforeAudienceBlock[key], afterAudienceBlock[key])
		}
	}
	_, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/audiences/"+audienceID, aliceSend, nil)
	if decodeJSON(t, payload)["state"] != "sealed" {
		t.Fatalf("blocked audience send mutated state: %s", payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+audienceID+"/messages", aliceSend,
		envelopeFields("audience-send-key", func(p map[string]any) {
			p["moderationText"] = "clean audience send"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("clean audience send = %d %s", response.StatusCode, payload)
	}

	// Group display name and patch scans: clean names pass and no warnings are
	// recorded; display name patches reject block terms.
	calmGroup := e.createGroup(t, aliceOwned,
		groupPayload("calmgroup", "Calm group", "plaintext", "members", "members", 10))["group"].(map[string]any)
	calmGroupID := calmGroup["id"].(string)
	if got := e.moderationTotalWarnings(t, "alice"); got != 0 {
		t.Fatalf("group create created warnings: %d", got)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+calmGroupID, aliceOwned,
		[]byte(`{"displayName":"ForbiddenWord"}`))
	wantError(t, response, payload, 403, "content_blocked")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+calmGroupID, aliceOwned,
		[]byte(`{"postPolicy":"owners"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("policy patch = %d %s", response.StatusCode, payload)
	}
	if got := e.moderationTotalWarnings(t, "alice"); got != 0 {
		t.Fatalf("policy patch created warnings: %d", got)
	}

	// Lexicon change does not re-moderate replays (even if moderationText now
	// contains a block term or differs on the request); a fresh key hits the
	// new block rule. Policy-only group patch also skips scanning stored names.
	e.putLexicon(t, 2, lexiconTerms("ForbiddenWord", "Calm"))
	replayChangedText := envelopeFields("pre-update-calm-key", func(p map[string]any) {
		p["moderationText"] = "Calm"
		p["senderDisplayName"] = "Alice"
	})
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend, replayChangedText)
	if response.StatusCode != http.StatusOK || decodeJSON(t, payload)["idempotentReplay"] != true ||
		decodeJSON(t, payload)["message"].(map[string]any)["id"] != preUpdateMessageID {
		t.Fatalf("replay after lexicon change = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("fresh-after-block-rule", func(p map[string]any) {
			p["moderationText"] = "calm"
		}))
	wantError(t, response, payload, 403, "content_blocked")
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+calmGroupID, aliceOwned,
		[]byte(`{"postPolicy":"members"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("policy patch after lexicon update = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPatch, "/message/api/v1/groups/"+calmGroupID, aliceOwned,
		[]byte(`{"displayName":"Calm group"}`))
	wantError(t, response, payload, 403, "content_blocked")
	if got := e.moderationTotalWarnings(t, "alice"); got != 0 {
		t.Fatalf("blocked paths created warnings: %d", got)
	}
	// User moderation status contains no lexicons/terms and no automatic
	// warnings.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status", aliceStatus, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d %s", response.StatusCode, payload)
	}
	for _, forbidden := range []string{"ForbiddenWord", "forbiddenword", "Calm", "calm", "matchedTerm", "source"} {
		if strings.Contains(string(payload), forbidden) {
			t.Fatalf("user status leaked %q: %s", forbidden, payload)
		}
	}
	// Outbox read remains allowed and includes the moderated messages.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/outbox?limit=50", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("outbox = %d %s", response.StatusCode, payload)
	}
}

func TestModerationBanEnforcementMatrix(t *testing.T) {
	e := newGroupEnv(t)
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 10)
	bobSend := e.signSend("bob", 10)
	aliceRead := e.signRead("alice", "both")
	aliceInbox := e.signRead("alice", "inbox")
	bobRead := e.signReadGroupScope("bob", "member")

	// Setup data that must remain usable while alice is messaging-banned.
	group := e.createGroup(t, aliceOwned,
		groupPayload("bansetup", "Ban setup", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)
	cleanupGroup := e.createGroup(t, aliceOwned,
		groupPayload("cleanup", "Cleanup", "plaintext", "members", "members", 10))["group"].(map[string]any)
	cleanupGroupID := cleanupGroup["id"].(string)

	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"ban-collect"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("collect audience create = %d %s", response.StatusCode, payload)
	}
	collectAudID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+collectAudID+"/entries", aliceSend,
		mustJSON(map[string]any{"add": []string{"bob"}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("collect audience entries = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+collectAudID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("collect audience seal = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/audiences", aliceSend,
		[]byte(`{"clientKey":"bansetup-sealed"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("sealed audience create = %d %s", response.StatusCode, payload)
	}
	sealedAudID := decodeJSON(t, payload)["audience"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+sealedAudID+"/entries", aliceSend,
		mustJSON(map[string]any{"add": []string{"bob"}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("sealed audience entries = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/audiences/"+sealedAudID+"/seal", aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("sealed audience seal = %d %s", response.StatusCode, payload)
	}
	// Existing group message as the thread root.
	goodSend := envelopeFields("ban-setup-send-key", func(p map[string]any) {
		p["moderationText"] = "clean"
	})
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend, goodSend)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("setup group send = %d %s", response.StatusCode, payload)
	}
	rootID := decodeJSON(t, payload)["message"].(map[string]any)["id"].(string)
	response, payload = e.capability(t, http.MethodPost, "/message/api/v1/threads", aliceSend,
		withFields(map[string]any{
			"rootMessageId": rootID, "idempotencyKey": "ban-setup-thread-key",
			"contentProtection": "plaintext", "contentEnvelope": testEnvelope,
			"moderationText": "clean thread root", "label": "general",
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("setup thread = %d %s", response.StatusCode, payload)
	}
	threadCreated := decodeJSON(t, payload)
	threadID := threadCreated["thread"].(map[string]any)["id"].(string)
	retryMessageID := rootID
	// Fail its fanout job so sender retry is available.
	ctx := context.Background()
	claim, err := e.server.db.ClaimNextFanoutJob(ctx, e.clock.Unix(), 1)
	if err != nil || claim == nil {
		t.Fatalf("claim fanout job = %+v, %v", claim, err)
	}
	retryMessageID = claim.MessageID
	if state, err := e.server.db.RetryOrFailFanoutJob(ctx, retryMessageID,
		*claim.ClaimToken, "db_error", 1, 1, 0, e.clock.Unix()); err != nil || state != "failed" {
		t.Fatalf("fail fanout job = %s, %v", state, err)
	}
	// Two service messages to alice for inbox receipt state/delete.
	deliveryA := e.serviceSend(t, "sys-app", []string{"alice"}, "ban-setup-delivery-a")["deliveries"].([]any)[0].(map[string]any)["id"].(string)
	deliveryB := e.serviceSend(t, "sys-app", []string{"alice"}, "ban-setup-delivery-b")["deliveries"].([]any)[0].(map[string]any)["id"].(string)

	// Issue the messaging ban.
	ban := e.banUser(t, "alice", 3600, func(p map[string]any) {
		p["reason"] = "Messaging only"
	})
	if ban["reason"] != "Messaging only" {
		t.Fatalf("ban reason = %v", ban)
	}

	// Blocked mutation routes: ban check happens after capability verification
	// and before body parsing.
	blockedCases := []struct {
		name   string
		method string
		path   string
		token  string
	}{
		{"group message", http.MethodPost, "/message/api/v1/groups/" + groupID + "/messages", aliceSend},
		{"thread create", http.MethodPost, "/message/api/v1/threads", aliceSend},
		{"thread message", http.MethodPost, "/message/api/v1/threads/" + threadID + "/messages", aliceSend},
		{"direct group", http.MethodPost, "/message/api/v1/direct-groups", aliceSend},
		{"group create", http.MethodPost, "/message/api/v1/groups", aliceOwned},
		{"group patch", http.MethodPatch, "/message/api/v1/groups/" + groupID, aliceOwned},
		{"group members", http.MethodPost, "/message/api/v1/groups/" + groupID + "/members", aliceOwned},
		{"group member role", http.MethodPatch, "/message/api/v1/groups/" + groupID + "/members/bob", aliceOwned},
		{"audience create", http.MethodPost, "/message/api/v1/audiences", aliceSend},
		{"audience entries", http.MethodPost, "/message/api/v1/audiences/" + collectAudID + "/entries", aliceSend},
		{"audience seal", http.MethodPost, "/message/api/v1/audiences/" + collectAudID + "/seal", aliceSend},
		{"audience message", http.MethodPost, "/message/api/v1/audiences/" + sealedAudID + "/messages", aliceSend},
	}
	for _, tc := range blockedCases {
		response, payload = e.capability(t, tc.method, tc.path, tc.token, nil)
		if response.StatusCode != 403 || decodeJSON(t, payload)["error"] != "messaging_banned" {
			t.Fatalf("%s: status = %d body=%s", tc.name, response.StatusCode, payload)
		}
	}
	// Rejection precedes query and body parsing (after capability verification).
	for _, tc := range []struct {
		name  string
		path  string
		token string
		body  []byte
	}{
		{"audience query", "/message/api/v1/audiences?x=1", aliceSend, nil},
		{"audience malformed body", "/message/api/v1/audiences", aliceSend, []byte(`{bad`)},
		{"thread query", "/message/api/v1/threads/" + threadID + "/messages?x=1", aliceSend, nil},
		{"group query", "/message/api/v1/groups/" + groupID + "/messages?x=1", aliceSend, nil},
	} {
		response, payload = e.capability(t, http.MethodPost, tc.path, tc.token, tc.body)
		if response.StatusCode != 403 || decodeJSON(t, payload)["error"] != "messaging_banned" {
			t.Fatalf("%s: status = %d body=%s", tc.name, response.StatusCode, payload)
		}
	}

	// Allowed self moderation status while banned.
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status",
		e.signModeration("alice", "status"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status while banned = %d %s", response.StatusCode, payload)
	}
	status := decodeJSON(t, payload)
	if status["activeBan"] == nil {
		t.Fatalf("banned status missing active ban: %s", payload)
	}

	// Allowed reads.
	for _, path := range []string{
		"/inbox", "/outbox?limit=1",
	} {
		response, payload = e.capability(t, http.MethodGet, "/message/api/v1"+path, aliceRead, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("read %s = %d %s", path, response.StatusCode, payload)
		}
	}
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/groups/"+groupID+"/messages?limit=10", bobRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("group messages read = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/threads/"+threadID, e.signReadGroupScope("alice", "member"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("thread read = %d %s", response.StatusCode, payload)
	}
	// Inbox receipt transitions and delete remain allowed.
	response, payload = e.capability(t, http.MethodPatch,
		"/message/api/v1/inbox/"+deliveryA, aliceInbox, []byte(`{"state":"read"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox patch while banned = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/inbox/"+deliveryB, aliceInbox, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inbox delete while banned = %d %s", response.StatusCode, payload)
	}
	// Notification address and preferences remain available.
	addressToken := e.signAddress("alice")
	response, payload = e.capability(t, http.MethodGet, "/message/api/v1/addresses", addressToken, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("address read = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/addresses", addressToken,
		mustJSON(map[string]any{"address": "alice@example.com", "verificationUrl": "https://app.example/confirm"}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("address put while banned = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPut, "/message/api/v1/preferences", addressToken,
		[]byte(`{"direct":true,"group":true,"thread":true,"mutedDirect":[],"mutedGroup":[],"mutedThread":[]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("preferences while banned = %d %s", response.StatusCode, payload)
	}
	// Sender retry of an already-moderated message remains allowed.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/outbox/"+retryMessageID+"/fanout/retry", aliceRead, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("sender retry while banned = %d %s", response.StatusCode, payload)
	}
	// Own group and audience cleanup remain allowed.
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/groups/"+cleanupGroupID, aliceOwned, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("cleanup group delete while banned = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodDelete, "/message/api/v1/audiences/"+collectAudID, aliceSend, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("cleanup audience delete while banned = %d %s", response.StatusCode, payload)
	}
	// Service-token routes are unaffected.
	response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/moderation/lexicon", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("admin lexicon while banned = %d %s", response.StatusCode, payload)
	}
	// Other users are unaffected.
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", bobSend,
		envelopeFields("bob-not-banned-key", func(p map[string]any) {
			p["moderationText"] = "clean bob message"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("bob unaffected send = %d %s", response.StatusCode, payload)
	}

	// Expiry is evaluated at read time: after 3600s the ban stops applying
	// and alice can send again.
	e.clock = e.clock.Add(3600 * time.Second)
	_, payload = e.capability(t, http.MethodGet, "/message/api/v1/moderation/status",
		e.signModeration("alice", "status"), nil)
	status = decodeJSON(t, payload)
	if status["activeBan"] != nil {
		t.Fatalf("expired ban still active: %s", payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("post-ban-alice-send", func(p map[string]any) {
			p["moderationText"] = "clean after ban"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("post-expiry send = %d %s", response.StatusCode, payload)
	}
	// Unbanning an expired ban is a user_not_banned conflict.
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/admin/moderation/users/alice/unban", []byte(`{}`))
	wantError(t, response, payload, 409, "user_not_banned")
}

func TestModerationBanCheckPrecedesRateLimit(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_GROUP_SEND":        "1",
		"MESSAGE_RATE_LIMIT_GROUP_SEND_GLOBAL": "1",
	})
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 1)
	group := e.createGroup(t, aliceOwned,
		groupPayload("quotablocked", "Quota Blocked", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)
	e.banUser(t, "alice", 60)
	response, payload := e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("quota-blocked-key"))
	wantError(t, response, payload, 403, "messaging_banned")
	response, payload = e.service(t, http.MethodPost,
		"/message/api/v1/admin/moderation/users/alice/unban", []byte(`{}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("unban = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("quota-allowed-key", func(p map[string]any) {
			p["moderationText"] = "clean"
		}))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("clean send after unban = %d %s", response.StatusCode, payload)
	}
}

func TestModerationPrivacyLoggingAndAdminOnlyContext(t *testing.T) {
	var logs strings.Builder
	e := newGroupEnv(t)
	e.server.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	aliceOwned := e.signGroupManage("alice", "owned", 10)
	aliceSend := e.signSend("alice", 1)

	// Admin-authorized responses may expose lexicon terms; logs must not.
	terms := lexiconTerms("SECRET_BLOCK_TERM")
	lexicon := e.putLexicon(t, 1, terms)
	lexiconItems := lexicon["terms"].([]any)
	if len(lexiconItems) != 1 || lexiconItems[0] != "SECRET_BLOCK_TERM" {
		t.Fatalf("lexicon = %s", mustJSON(lexicon))
	}
	warning := e.createManualWarning(t, "alice", "SECRET_REASON_XYZ")
	wantKeys(t, "manual warning", warning, "id", "reason", "issuedBy", "createdAt")
	if warning["reason"] != "SECRET_REASON_XYZ" {
		t.Fatalf("manual warning = %v", warning)
	}
	group := e.createGroup(t, aliceOwned,
		groupPayload("secretgroup", "Secret Group", "plaintext", "members", "members", 10, func(p map[string]any) {
			p["initialMembers"] = []string{"bob"}
		}))["group"].(map[string]any)
	groupID := group["id"].(string)

	// A block attempt fails with only the stable error code.
	response, payload := e.capability(t, http.MethodPost,
		"/message/api/v1/groups/"+groupID+"/messages", aliceSend,
		envelopeFields("secret-block-key", func(p map[string]any) {
			p["moderationText"] = "contains SECRET_BLOCK_TERM"
		}))
	wantError(t, response, payload, 403, "content_blocked")
	for _, forbidden := range []string{"SECRET_BLOCK_TERM", "contains SECRET_BLOCK_TERM", "secretblockkey"} {
		if strings.Contains(string(payload), forbidden) {
			t.Fatalf("block error leaked %q: %s", forbidden, payload)
		}
	}

	ban := e.banUser(t, "alice", 3600, func(p map[string]any) {
		p["reason"] = "SECRET_BAN_REASON_XYZ"
	})
	if ban["reason"] != "SECRET_BAN_REASON_XYZ" {
		t.Fatalf("ban = %v", ban)
	}

	// No automatic warning was created for the blocked attempt; only the
	// manual warning remains, with its admin-entered reason by design.
	response, payload = e.capability(t, http.MethodGet,
		"/message/api/v1/moderation/status", e.signModeration("alice", "status"), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d %s", response.StatusCode, payload)
	}
	if strings.Contains(string(payload), "SECRET_BLOCK_TERM") {
		t.Fatalf("status leaked block term: %s", payload)
	}

	// Logs remain free of content, lexicon terms, and reasons.
	logOutput := logs.String()
	for _, forbidden := range []string{
		"SECRET_BLOCK_TERM", "SECRET_REASON_XYZ", "SECRET_BAN_REASON_XYZ",
		"SECRET_BLOCK", "secretblockkey",
	} {
		if strings.Contains(logOutput, forbidden) {
			t.Fatalf("log leaked %q:\n%s", forbidden, logOutput)
		}
	}
	// Admin detail exposes manual warning history but no removed automatic
	// context fields.
	detail := e.moderationDetail(t, "alice")
	detailJSON := string(mustJSON(detail))
	if !strings.Contains(detailJSON, "SECRET_REASON_XYZ") {
		t.Fatalf("admin detail missing manual warning: %s", detailJSON)
	}
	for _, forbidden := range []string{"matchedTerm", "source", "messageId"} {
		if strings.Contains(detailJSON, forbidden) {
			t.Fatalf("admin detail exposes removed field %q: %s", forbidden, detailJSON)
		}
	}
}

func TestModerationDirectoryHTTP(t *testing.T) {
	e := newGroupEnv(t)
	path := "/message/api/v1/admin/moderation/directory"

	// Service-token gate, method, and query strictness.
	response, payload := e.anonymous(t, http.MethodPost, path, []byte(`{}`))
	wantError(t, response, payload, 401, "unauthorized")
	response, payload = e.capability(t, http.MethodPost, path, e.signSend("alice", 10), []byte(`{}`))
	wantError(t, response, payload, 401, "unauthorized")
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		response, payload = e.service(t, method, path, nil)
		wantError(t, response, payload, 404, "not_found")
	}
	response, payload = e.service(t, http.MethodPost, path+"?x=1", []byte(`{}`))
	wantError(t, response, payload, 400, "invalid_request")

	// Strict field validation.
	for _, tc := range []struct {
		name string
		body string
		code string
	}{
		{"array body", `[]`, "invalid_json_body"},
		{"malformed", `{`, "invalid_json_body"},
		{"duplicate key", `{"limit":20,"limit":20}`, "invalid_request"},
		{"unknown field", `{"extra":1}`, "invalid_request"},
		{"null authSubs", `{"authSubs":null}`, "invalid_request"},
		{"string authSubs", `{"authSubs":"alice"}`, "invalid_request"},
		{"duplicate authSubs", `{"authSubs":["alice","alice"]}`, "invalid_request"},
		{"bad authSub", `{"authSubs":["bad sub"]}`, "invalid_request"},
		{"limit zero", `{"limit":0}`, "invalid_request"},
		{"limit high", `{"limit":101}`, "invalid_request"},
		{"limit fraction", `{"limit":1.5}`, "invalid_request"},
		{"limit string", `{"limit":"20"}`, "invalid_request"},
		{"limit null", `{"limit":null}`, "invalid_request"},
		{"offset negative", `{"offset":-1}`, "invalid_request"},
		{"offset high", `{"offset":1000001}`, "invalid_request"},
		{"offset string", `{"offset":"0"}`, "invalid_request"},
		{"ban status", `{"banStatus":"expired"}`, "invalid_request"},
		{"ban status null", `{"banStatus":null}`, "invalid_request"},
		{"warning status", `{"warningStatus":"revoked"}`, "invalid_request"},
		{"min warnings negative", `{"minWarnings":-1}`, "invalid_request"},
		{"min warnings high", `{"minWarnings":1000001}`, "invalid_request"},
		{"sort", `{"sort":"lexicon"}`, "invalid_request"},
		{"direction", `{"direction":"sideways"}`, "invalid_request"},
	} {
		response, payload = e.service(t, http.MethodPost, path, []byte(tc.body))
		if response.StatusCode != 400 {
			t.Fatalf("%s: status = %d body=%s", tc.name, response.StatusCode, payload)
		}
		wantError(t, response, payload, 400, tc.code)
	}
	manySubs := make([]string, 101)
	for i := range manySubs {
		manySubs[i] = "user-" + strings.Repeat("x", i+1)
	}
	response, payload = e.service(t, http.MethodPost, path, mustJSON(map[string]any{"authSubs": manySubs}))
	wantError(t, response, payload, 400, "invalid_request")

	// Empty directory envelope defaults.
	response, payload = e.service(t, http.MethodPost, path, []byte(`{}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("empty directory = %d %s", response.StatusCode, payload)
	}
	empty := decodeJSON(t, payload)
	wantKeys(t, "empty directory", empty, "users", "total", "limit", "offset")
	if empty["total"] != float64(0) || empty["limit"] != float64(20) || empty["offset"] != float64(0) ||
		len(empty["users"].([]any)) != 0 {
		t.Fatalf("empty directory = %s", payload)
	}

	// Seed two moderated users at distinct timestamps.
	aliceWarnTime := e.clock.Unix()
	e.createManualWarning(t, "alice", "SECRET_WARNING_REASON")
	e.clock = e.clock.Add(10 * time.Second)
	bobWarnTime := e.clock.Unix()
	e.createManualWarning(t, "bob", "Bob advisory")
	e.clock = e.clock.Add(10 * time.Second)
	aliceBanTime := e.clock.Unix()
	e.banUser(t, "alice", 3600, func(p map[string]any) {
		p["reason"] = "Spam wave"
		p["actorAuthSub"] = "root"
	})
	aliceBannedUntil := aliceBanTime + 3600

	response, payload = e.service(t, http.MethodPost, path, []byte(`{}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("directory = %d %s", response.StatusCode, payload)
	}
	directory := decodeJSON(t, payload)
	wantKeys(t, "directory", directory, "users", "total", "limit", "offset")
	if directory["total"] != float64(2) || directory["limit"] != float64(20) ||
		directory["offset"] != float64(0) {
		t.Fatalf("directory envelope = %s", payload)
	}
	users := directory["users"].([]any)
	if len(users) != 2 {
		t.Fatalf("directory users = %s", payload)
	}
	userKeys := []string{"authSub", "activeBan", "unacknowledgedWarnings", "totalWarnings", "lastWarningAt", "lastBannedAt"}
	firstUser := users[0].(map[string]any)
	wantKeys(t, "directory user", firstUser, userKeys...)
	if firstUser["authSub"] != "bob" || firstUser["activeBan"] != nil ||
		firstUser["unacknowledgedWarnings"] != float64(1) || firstUser["totalWarnings"] != float64(1) ||
		firstUser["lastWarningAt"] != float64(bobWarnTime) || firstUser["lastBannedAt"] != nil {
		t.Fatalf("bob directory row = %v", firstUser)
	}
	secondUser := users[1].(map[string]any)
	wantKeys(t, "directory user", secondUser, userKeys...)
	if secondUser["authSub"] != "alice" || secondUser["unacknowledgedWarnings"] != float64(1) ||
		secondUser["totalWarnings"] != float64(1) ||
		secondUser["lastWarningAt"] != float64(aliceWarnTime) ||
		secondUser["lastBannedAt"] != float64(aliceBanTime) {
		t.Fatalf("alice directory row = %v", secondUser)
	}
	activeBan := secondUser["activeBan"].(map[string]any)
	wantKeys(t, "directory active ban", activeBan, "bannedUntil", "reason", "issuedBy", "issuedAt", "updatedAt")
	if activeBan["bannedUntil"] != float64(aliceBannedUntil) || activeBan["reason"] != "Spam wave" ||
		activeBan["issuedBy"] != "admin:root" || activeBan["issuedAt"] != float64(aliceBanTime) {
		t.Fatalf("directory active ban = %v", activeBan)
	}
	if strings.Contains(string(payload), "SECRET_WARNING_REASON") {
		t.Fatalf("directory leaked warning reason: %s", payload)
	}

	// authSubs, filters, sorting, and pagination.
	response, payload = e.service(t, http.MethodPost, path, []byte(`{"authSubs":[]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("empty authSubs = %d %s", response.StatusCode, payload)
	}
	emptySubs := decodeJSON(t, payload)
	if emptySubs["total"] != float64(0) || len(emptySubs["users"].([]any)) != 0 ||
		emptySubs["limit"] != float64(20) || emptySubs["offset"] != float64(0) {
		t.Fatalf("empty authSubs = %s", payload)
	}
	response, payload = e.service(t, http.MethodPost, path, []byte(`{"authSubs":["alice"]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authSubs filter = %d %s", response.StatusCode, payload)
	}
	filtered := decodeJSON(t, payload)
	if filtered["total"] != float64(1) || filtered["users"].([]any)[0].(map[string]any)["authSub"] != "alice" {
		t.Fatalf("authSubs filter = %s", payload)
	}
	response, payload = e.service(t, http.MethodPost, path,
		[]byte(`{"banStatus":"active","warningStatus":"active","minWarnings":1,"sort":"ban_expiry","direction":"desc"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("combined directory filters = %d %s", response.StatusCode, payload)
	}
	combined := decodeJSON(t, payload)
	if combined["total"] != float64(1) || combined["users"].([]any)[0].(map[string]any)["authSub"] != "alice" {
		t.Fatalf("combined directory filters = %s", payload)
	}
	response, payload = e.service(t, http.MethodPost, path, []byte(`{"banStatus":"none"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("banStatus none = %d %s", response.StatusCode, payload)
	}
	noBan := decodeJSON(t, payload)
	if noBan["total"] != float64(1) || noBan["users"].([]any)[0].(map[string]any)["authSub"] != "bob" {
		t.Fatalf("banStatus none = %s", payload)
	}
	response, payload = e.service(t, http.MethodPost, path,
		[]byte(`{"warningStatus":"none","limit":1,"offset":0,"sort":"last_ban","direction":"asc"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("warningStatus none = %d %s", response.StatusCode, payload)
	}
	noWarning := decodeJSON(t, payload)
	if noWarning["total"] != float64(0) || len(noWarning["users"].([]any)) != 0 ||
		noWarning["limit"] != float64(1) || noWarning["offset"] != float64(0) {
		t.Fatalf("warningStatus none = %s", payload)
	}
	response, payload = e.service(t, http.MethodPost, path, []byte(`{"limit":1,"offset":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("directory pagination = %d %s", response.StatusCode, payload)
	}
	paged := decodeJSON(t, payload)
	if paged["total"] != float64(2) || paged["limit"] != float64(1) || paged["offset"] != float64(1) ||
		len(paged["users"].([]any)) != 1 ||
		paged["users"].([]any)[0].(map[string]any)["authSub"] != "alice" {
		t.Fatalf("directory pagination = %s", payload)
	}
}

func TestModerationAdminWriteRateLimit(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MESSAGE_RATE_LIMIT_MODERATION_WRITE": "1",
		"MESSAGE_RATE_LIMIT_WINDOW_SECONDS":   "1",
	})
	// Start just after a fixed-window boundary so both immediate writes share
	// the same PostgreSQL-derived bucket window.
	time.Sleep(time.Until(time.Unix(time.Now().Unix()+1, 0)))
	base := "/message/api/v1/admin/moderation/users/alice"
	response, payload := e.service(t, http.MethodPost, base+"/warnings", []byte(`{"reason":"first"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("first moderation write = %d %s", response.StatusCode, payload)
	}
	response, payload = e.service(t, http.MethodPost, base+"/warnings", []byte(`{"reason":"second"}`))
	wantError(t, response, payload, 429, "rate_limited")
	if response.Header.Get("Retry-After") == "" {
		t.Fatal("rate limited response missing Retry-After")
	}
	// The moderation write bucket is distinct from the settings write bucket.
	response, payload = e.service(t, http.MethodPatch, "/message/api/v1/admin/settings",
		[]byte(`{"rate_limit_read":"120"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("settings write after moderation limit = %d %s", response.StatusCode, payload)
	}
	// A new PostgreSQL rate-limit window allows moderation writes again.
	time.Sleep(1100 * time.Millisecond)
	response, payload = e.service(t, http.MethodPost, base+"/warnings", []byte(`{"reason":"third"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("moderation write after window = %d %s", response.StatusCode, payload)
	}
}
