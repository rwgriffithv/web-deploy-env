package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func createTagHTTP(t *testing.T, e *env, namespace, name string) map[string]any {
	t.Helper()
	body, err := json.Marshal(map[string]any{"namespace": namespace, "name": name})
	if err != nil {
		t.Fatal(err)
	}
	response, payload := e.api(t, http.MethodPost, "/media/api/v1/tags", body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create tag %q = %d %s", name, response.StatusCode, payload)
	}
	return decode(t, payload)
}

func putReferenceBody(t *testing.T, e *env, namespace, key string, body map[string]any) (*http.Response, []byte) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return e.api(t, http.MethodPut, "/media/api/v1/refs/"+namespace+"/"+key, encoded)
}

func putReferenceWithTags(t *testing.T, e *env, namespace, key, assetID string, fields map[string]any) (*http.Response, []byte) {
	t.Helper()
	body := map[string]any{"assetId": assetID, "payload": map[string]any{"file": "x"}}
	for k, v := range fields {
		body[k] = v
	}
	return putReferenceBody(t, e, namespace, key, body)
}

func replaceReferenceTagsHTTP(t *testing.T, e *env, namespace, key string, body []byte) (*http.Response, []byte) {
	t.Helper()
	return e.api(t, http.MethodPut, "/media/api/v1/refs/"+namespace+"/"+key+"/tags", body)
}

func tagIDSet(t *testing.T, object any) map[string]string {
	t.Helper()
	tags, ok := object.([]any)
	if !ok {
		t.Fatalf("tags = %#v, want array", object)
	}
	out := map[string]string{}
	for _, entry := range tags {
		item := entry.(map[string]any)
		out[item["id"].(string)] = item["name"].(string)
	}
	return out
}

func assertErrorCode(t *testing.T, label string, response *http.Response, payload []byte, status int, code string) {
	t.Helper()
	if response.StatusCode != status {
		t.Fatalf("%s status = %d %s, want %d", label, response.StatusCode, payload, status)
	}
	if got := decode(t, payload)["error"]; got != code {
		t.Fatalf("%s error = %v, want %s", label, got, code)
	}
}

func TestTagCRUDContractAndValidation(t *testing.T) {
	e := newEnv(t)

	created := createTagHTTP(t, e, "test", "  Stra\u00dfe  ")
	wantKeys(t, "tag", decodeObjectRaw(t, mustJSON(t, created)),
		"id", "namespace", "name", "referenceCount", "createdAt", "updatedAt")
	id := created["id"].(string)
	if len(id) != 64 || created["namespace"] != "test" || created["name"] != "Stra\u00dfe" ||
		created["referenceCount"] != float64(0) {
		t.Fatalf("created tag = %v", created)
	}

	response, payload := e.api(t, http.MethodPost, "/media/api/v1/tags", []byte(`{"namespace":"test","name":"STRASSE"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("duplicate folded name = %d %s", response.StatusCode, payload)
	}
	reused := decode(t, payload)
	if reused["id"] != id || reused["namespace"] != "test" || reused["name"] != "Stra\u00dfe" ||
		reused["createdAt"] != created["createdAt"] || reused["updatedAt"] != created["updatedAt"] {
		t.Fatalf("reused tag = %v, want %v", reused, created)
	}
	wantKeys(t, "reused tag", decodeObjectRaw(t, payload),
		"id", "namespace", "name", "referenceCount", "createdAt", "updatedAt")

	response, payload = e.api(t, http.MethodPost, "/media/api/v1/tags", []byte(`{"namespace":"other","name":"STRASSE"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("same name other namespace = %d %s", response.StatusCode, payload)
	}

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags/"+id, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get tag = %d %s", response.StatusCode, payload)
	}
	got := decode(t, payload)
	if got["id"] != id || got["name"] != "Stra\u00dfe" || got["referenceCount"] != float64(0) {
		t.Fatalf("get tag body = %v", got)
	}
	wantKeys(t, "get tag", decodeObjectRaw(t, payload),
		"id", "namespace", "name", "referenceCount", "createdAt", "updatedAt")

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags/bad", nil)
	assertErrorCode(t, "malformed get id", response, payload, 400, "invalid_tag_id")
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags/"+strings.Repeat("d", 64), nil)
	assertErrorCode(t, "missing get id", response, payload, 404, "tag_not_found")

	createCases := []struct {
		name string
		body string
		code string
	}{
		{"missing namespace", `{"name":"x"}`, "invalid_namespace"},
		{"invalid namespace", `{"namespace":"Bad","name":"x"}`, "invalid_namespace"},
		{"non-string namespace", `{"namespace":1,"name":"x"}`, "invalid_namespace"},
		{"null namespace", `{"namespace":null,"name":"x"}`, "invalid_namespace"},
		{"missing name", `{"namespace":"test"}`, "invalid_tag_name"},
		{"non-string name", `{"namespace":"test","name":1}`, "invalid_tag_name"},
		{"null name", `{"namespace":"test","name":null}`, "invalid_tag_name"},
		{"empty name", `{"namespace":"test","name":"   "}`, "invalid_tag_name"},
		{"too long name", `{"namespace":"test","name":"` + strings.Repeat("a", 65) + `"}`, "invalid_tag_name"},
		{"tab name", `{"namespace":"test","name":"a\tb"}`, "invalid_tag_name"},
		{"line separator name", `{"namespace":"test","name":"a\u2028b"}`, "invalid_tag_name"},
	}
	for _, tc := range createCases {
		t.Run("create "+tc.name, func(t *testing.T) {
			response, payload := e.api(t, http.MethodPost, "/media/api/v1/tags", []byte(tc.body))
			assertErrorCode(t, tc.name, response, payload, 400, tc.code)
		})
	}
	response, payload = e.api(t, http.MethodPost, "/media/api/v1/tags", []byte(`{`))
	assertErrorCode(t, "malformed create body", response, payload, 400, "invalid_json_body")
	response, payload = e.api(t, http.MethodPost, "/media/api/v1/tags", nil)
	assertErrorCode(t, "empty create body", response, payload, 400, "invalid_namespace")

	// Rename preserves id and createdAt, allows case-only renames, and rejects
	// conflicts and malformed/missing ids.
	createTagHTTP(t, e, "test", "Other")
	createdAt := created["createdAt"]
	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/tags/"+id, []byte(`{"name":"STRASSE"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("case rename = %d %s", response.StatusCode, payload)
	}
	renamed := decode(t, payload)
	if renamed["id"] != id || renamed["name"] != "STRASSE" || renamed["createdAt"] != createdAt {
		t.Fatalf("renamed = %v", renamed)
	}
	wantKeys(t, "renamed tag", decodeObjectRaw(t, payload),
		"id", "namespace", "name", "referenceCount", "createdAt", "updatedAt")
	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/tags/"+id, []byte(`{"name":"STRASSE"}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("identical rename = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/tags/"+id, []byte(`{"name":"other"}`))
	assertErrorCode(t, "rename conflict", response, payload, 409, "tag_name_conflict")
	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/tags/bad", []byte(`{"name":"x"}`))
	assertErrorCode(t, "rename malformed id", response, payload, 400, "invalid_tag_id")
	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/tags/"+strings.Repeat("e", 64), []byte(`{"name":"x"}`))
	assertErrorCode(t, "rename missing id", response, payload, 404, "tag_not_found")
	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/tags/"+id, []byte(`{"name":1}`))
	assertErrorCode(t, "rename invalid name", response, payload, 400, "invalid_tag_name")
	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/tags/"+id, []byte(`{"name":"  "}`))
	assertErrorCode(t, "rename whitespace name", response, payload, 400, "invalid_tag_name")

	// List, search, pagination, and strict query validation.
	alpha := createTagHTTP(t, e, "test", "Alpha")
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("list tags = %d %s", response.StatusCode, payload)
	}
	list := decode(t, payload)
	wantKeys(t, "tag list", decodeObjectRaw(t, payload), "items", "total", "limit", "offset")
	if list["total"] != float64(3) || list["limit"] != float64(50) || list["offset"] != float64(0) {
		t.Fatalf("tag list = %v", list)
	}
	items := list["items"].([]any)
	if items[0].(map[string]any)["id"] != alpha["id"] ||
		items[1].(map[string]any)["name"] != "Other" ||
		items[2].(map[string]any)["id"] != id {
		t.Fatalf("tag list order = %v", items)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&q=STRAS&limit=1&offset=0", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["total"] != float64(1) {
		t.Fatalf("tag search = %d %s", response.StatusCode, payload)
	}
	for _, path := range []string{
		"/media/api/v1/tags",
		"/media/api/v1/tags?namespace=Bad",
		"/media/api/v1/tags?namespace=test&q=a&q=b",
		"/media/api/v1/tags?namespace=test&namespace=other",
		"/media/api/v1/tags?namespace=test&limit=1&limit=2",
		"/media/api/v1/tags?namespace=test&q=a%09b",
		"/media/api/v1/tags?namespace=test&q=" + strings.Repeat("a", 129),
	} {
		response, payload = e.api(t, http.MethodGet, path, nil)
		want := "invalid_query"
		if path == "/media/api/v1/tags" || path == "/media/api/v1/tags?namespace=Bad" {
			want = "invalid_namespace"
		}
		assertErrorCode(t, "list "+path, response, payload, 400, want)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&q=%20%20&foo=bar", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["total"] != float64(3) {
		t.Fatalf("whitespace query with unknown param = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=other", nil)
	if response.StatusCode != http.StatusOK || len(decode(t, payload)["items"].([]any)) != 1 {
		t.Fatalf("other namespace list = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=none", nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"items":[]`) {
		t.Fatalf("empty list = %d %s", response.StatusCode, payload)
	}

	// Delete is idempotent for well-formed ids and rejects malformed ids.
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/tags/"+alpha["id"].(string), nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"success":true`) {
		t.Fatalf("delete tag = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/tags/"+alpha["id"].(string), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete missing tag = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/tags/bad", nil)
	assertErrorCode(t, "delete malformed", response, payload, 400, "invalid_tag_id")
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestReferenceTagsAPIAndLiveness(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	publicAsset := uploadAsset(t, e, "public-doc.pdf")
	privateAsset := uploadPrivateAsset(t, e, "private-doc.pdf")
	tagA := createTagHTTP(t, e, "test", "Alpha")
	tagB := createTagHTTP(t, e, "test", "Beta")
	foreignTag := createTagHTTP(t, e, "other", "Foreign")
	tagAID, tagBID := tagA["id"].(string), tagB["id"].(string)

	// Create with tags atomically. Tags are ordered by normalized name.
	response, payload := putReferenceWithTags(t, e, "test", "library:one", publicAsset, map[string]any{
		"tagIds": []string{tagBID, tagAID},
	})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put with tags = %d %s", response.StatusCode, payload)
	}
	created := decode(t, payload)
	ref := created["ref"].(map[string]any)
	if got := tagIDSet(t, ref["tags"]); len(got) != 2 || got[tagAID] != "Alpha" || got[tagBID] != "Beta" {
		t.Fatalf("created ref tags = %v", ref["tags"])
	}
	ordered := ref["tags"].([]any)
	if ordered[0].(map[string]any)["id"] != tagAID || ordered[1].(map[string]any)["id"] != tagBID {
		t.Fatalf("tag order = %v", ordered)
	}
	wantKeys(t, "reference tag item", decodeObjectRaw(t, mustJSON(t, ordered[0])), "id", "name")

	// Counts are namespace-wide live reference counts.
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags/"+tagAID, nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["referenceCount"] != float64(1) {
		t.Fatalf("tag A count = %d %s", response.StatusCode, payload)
	}
	response, payload = putReferenceWithTags(t, e, "test", "private:taged", privateAsset, map[string]any{
		"tagIds": []string{tagAID},
	})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put private tagged ref = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags/"+tagAID, nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["referenceCount"] != float64(2) {
		t.Fatalf("tag A namespace-wide count = %d %s", response.StatusCode, payload)
	}

	// New/untagged references always serialize tags as [].
	response, payload = putReferenceWithTags(t, e, "test", "plain", publicAsset, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"tags":[]`) {
		t.Fatalf("plain ref = %d %s", response.StatusCode, payload)
	}

	// Tag-only replacement leaves reference updatedAt and asset timestamps unchanged.
	time.Sleep(5 * time.Millisecond)
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs/test/library:one", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get ref = %d %s", response.StatusCode, payload)
	}
	beforeRef := decode(t, payload)["ref"].(map[string]any)
	response, mediaBeforePayload := e.api(t, http.MethodGet, "/media/api/v1/media/"+publicAsset, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get media = %d %s", response.StatusCode, mediaBeforePayload)
	}
	mediaBefore := decode(t, mediaBeforePayload)

	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", []byte(`{"tagIds":["`+tagBID+`","`+tagBID+`"]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace ref tags = %d %s", response.StatusCode, payload)
	}
	replaced := decode(t, payload)["ref"].(map[string]any)
	if got := tagIDSet(t, replaced["tags"]); len(got) != 1 || got[tagBID] != "Beta" {
		t.Fatalf("replaced tags = %v", replaced["tags"])
	}
	if replaced["updatedAt"] != beforeRef["updatedAt"] || replaced["createdAt"] != beforeRef["createdAt"] {
		t.Fatalf("tag replace changed ref timestamps: before=%v after=%v", beforeRef, replaced)
	}
	response, mediaAfterPayload := e.api(t, http.MethodGet, "/media/api/v1/media/"+publicAsset, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get media after = %d %s", response.StatusCode, mediaAfterPayload)
	}
	mediaAfter := decode(t, mediaAfterPayload)
	if mediaAfter["referencedAt"] != mediaBefore["referencedAt"] ||
		mediaAfter["unreferencedAt"] != mediaBefore["unreferencedAt"] || mediaAfter["referenced"] != true {
		t.Fatalf("tag replace changed asset liveness: before=%v after=%v", mediaBefore, mediaAfter)
	}

	// PUT with tags omitted preserves memberships; [] clears; supplied replaces.
	response, payload = putReferenceWithTags(t, e, "test", "library:one", publicAsset, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put preserve = %d %s", response.StatusCode, payload)
	}
	if got := tagIDSet(t, decode(t, payload)["ref"].(map[string]any)["tags"]); len(got) != 1 || got[tagBID] != "Beta" {
		t.Fatalf("omitted tags did not preserve: %v", got)
	}
	response, payload = putReferenceWithTags(t, e, "test", "library:one", publicAsset, map[string]any{"tagIds": []string{}})
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"tags":[]`) {
		t.Fatalf("put clear = %d %s", response.StatusCode, payload)
	}
	response, payload = putReferenceWithTags(t, e, "test", "library:one", publicAsset, map[string]any{"tagIds": []string{tagAID}})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put replace = %d %s", response.StatusCode, payload)
	}

	// Input matrix for tags on PUT /refs and PUT /refs/{ns}/{key}/tags.
	invalidTagsBodies := []string{
		`{"assetId":"` + publicAsset + `","tagIds":null}`,
		`{"assetId":"` + publicAsset + `","tagIds":"x"}`,
		`{"assetId":"` + publicAsset + `","tagIds":{}}`,
		`{"assetId":"` + publicAsset + `","tagIds":[1]}`,
		`{"assetId":"` + publicAsset + `","tagIds":[null]}`,
	}
	for _, body := range invalidTagsBodies {
		response, payload = e.api(t, http.MethodPut, "/media/api/v1/refs/test/library:one", []byte(body))
		assertErrorCode(t, "put refs "+body, response, payload, 400, "invalid_tags")
	}
	for _, body := range []string{
		``, `{}`, `[]`, `{"tagIds":null}`, `{"tagIds":"x"}`, `{"tagIds":[1]}`, `{"tagIds":[null]}`, `{"tagIds":[[]]}`,
	} {
		response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", []byte(body))
		assertErrorCode(t, "replace ref tags "+body, response, payload, 400, "invalid_tags")
	}
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", []byte(`{`))
	assertErrorCode(t, "replace malformed json", response, payload, 400, "invalid_json_body")

	// Unknown tagNames is ignored: combined tagIds apply and create no tag;
	// tagNames-only on /tags is missing tagIds; tagNames-only on PUT /refs
	// follows absent/preserve behavior and creates no tag.
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one",
		mustJSON(t, map[string]any{"tagIds": []string{tagAID}, "tagNames": []string{"Ignored Name"}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace with ignored tagNames = %d %s", response.StatusCode, payload)
	}
	if got := tagIDSet(t, decode(t, payload)["ref"].(map[string]any)["tags"]); len(got) != 1 || got[tagAID] != "Alpha" {
		t.Fatalf("ignored tagNames changed tags = %v", got)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&q=Ignored", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["total"] != float64(0) {
		t.Fatalf("ignored tagNames created tag = %d %s", response.StatusCode, payload)
	}
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", []byte(`{"tagNames":["Ignored"]}`))
	assertErrorCode(t, "tagNames-only replace", response, payload, 400, "invalid_tags")
	response, payload = putReferenceWithTags(t, e, "test", "library:one", publicAsset,
		map[string]any{"tagNames": []string{"Ignored Name"}})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put refs with tagNames only = %d %s", response.StatusCode, payload)
	}
	if got := tagIDSet(t, decode(t, payload)["ref"].(map[string]any)["tags"]); len(got) != 1 || got[tagAID] != "Alpha" {
		t.Fatalf("put refs tagNames-only changed tags = %v", got)
	}
	response, payload = putReferenceWithTags(t, e, "test", "library:one", publicAsset,
		map[string]any{"tagIds": []string{tagAID}, "tagNames": []string{"Ignored Name"}})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put refs with ignored tagNames = %d %s", response.StatusCode, payload)
	}
	if got := tagIDSet(t, decode(t, payload)["ref"].(map[string]any)["tags"]); len(got) != 1 || got[tagAID] != "Alpha" {
		t.Fatalf("put refs ignored tagNames changed tags = %v", got)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&q=Ignored", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["total"] != float64(0) {
		t.Fatalf("put refs tagNames-only created tag = %d %s", response.StatusCode, payload)
	}

	invalidTagIDBodies := []string{
		`{"assetId":"` + publicAsset + `","tagIds":["bad"]}`,
		`{"assetId":"` + publicAsset + `","tagIds":["` + strings.Repeat("d", 64) + `"]}`,
		`{"assetId":"` + publicAsset + `","tagIds":["` + foreignTag["id"].(string) + `"]}`,
	}
	for _, body := range invalidTagIDBodies {
		response, payload = e.api(t, http.MethodPut, "/media/api/v1/refs/test/library:one", []byte(body))
		assertErrorCode(t, "put refs id "+body, response, payload, 400, "invalid_tag_id")
	}
	response, payload = e.api(t, http.MethodPut, "/media/api/v1/refs/test/library:one",
		[]byte(`{"assetId":"`+strings.Repeat("a", 64)+`","tagIds":["bad"]}`))
	assertErrorCode(t, "put refs missing asset precedes invalid tag", response, payload, 404, "asset_not_found")
	for _, body := range []string{
		`{"tagIds":["bad"]}`,
		`{"tagIds":["` + strings.Repeat("d", 64) + `"]}`,
		`{"tagIds":["` + foreignTag["id"].(string) + `"]}`,
	} {
		response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", []byte(body))
		assertErrorCode(t, "replace refs id "+body, response, payload, 400, "invalid_tag_id")
	}
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "missing", []byte(`{"tagIds":[]}`))
	assertErrorCode(t, "replace missing ref", response, payload, 404, "reference_not_found")
	response, payload = e.api(t, http.MethodPut, "/media/api/v1/refs/Bad/key/tags", []byte(`{"tagIds":[]}`))
	assertErrorCode(t, "replace invalid namespace", response, payload, 400, "invalid_namespace")
	response, payload = e.api(t, http.MethodPut, "/media/api/v1/refs/test/bad%20key/tags", []byte(`{"tagIds":[]}`))
	assertErrorCode(t, "replace invalid key", response, payload, 400, "invalid_ref_key")

	// Atomicity: a failed PUT with invalid tags does not change asset/payload/tags.
	response, payload = putReferenceWithTags(t, e, "test", "library:one", privateAsset, map[string]any{
		"payload": map[string]any{"changed": true},
		"tagIds":  []string{"bad"},
	})
	assertErrorCode(t, "atomic put failure", response, payload, 400, "invalid_tag_id")
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs/test/library:one", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("ref after failed put = %d %s", response.StatusCode, payload)
	}
	afterFailure := decode(t, payload)
	if afterFailure["ref"].(map[string]any)["assetId"] != publicAsset ||
		afterFailure["ref"].(map[string]any)["payload"].(map[string]any)["changed"] != nil {
		t.Fatalf("failed put mutated ref: %v", afterFailure)
	}
	if got := tagIDSet(t, afterFailure["ref"].(map[string]any)["tags"]); len(got) != 1 || got[tagAID] != "Alpha" {
		t.Fatalf("failed put mutated tags: %v", got)
	}

	// Dedupe happens before the 32-tag distinct limit.
	extraIDs := make([]string, 0, 33)
	for index := 0; index < 32; index++ {
		tag, _, err := e.server.db.EnsureTag(ctx, "test", fmt.Sprintf("bulk-%02d", index))
		if err != nil {
			t.Fatal(err)
		}
		extraIDs = append(extraIDs, tag.ID)
	}
	withDuplicate := append(append([]string{}, extraIDs...), extraIDs[0])
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", mustJSON(t, map[string]any{"tagIds": withDuplicate}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("32 distinct with duplicate = %d %s", response.StatusCode, payload)
	}
	tooMany := append(append([]string{}, extraIDs...), tagAID)
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", mustJSON(t, map[string]any{"tagIds": tooMany}))
	assertErrorCode(t, "too many tags", response, payload, 400, "too_many_tags")

	// Deleting a tag cascades membership only; the reference and asset stay live.
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:one", []byte(`{"tagIds":["`+tagBID+`"]}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("reset ref tag = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/tags/"+tagBID, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete tag B = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs/test/library:one", nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"tags":[]`) {
		t.Fatalf("ref after tag delete = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/media/"+publicAsset, nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["referenced"] != true {
		t.Fatalf("asset after tag delete = %d %s", response.StatusCode, payload)
	}

	// Deleting a reference removes memberships and updates tag counts; another
	// reference keeps the asset live.
	response, payload = putReferenceWithTags(t, e, "test", "library:other", publicAsset, map[string]any{
		"tagIds": []string{tagAID},
	})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("second ref = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/refs/test/private:taged", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete private ref = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags/"+tagAID, nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["referenceCount"] != float64(1) {
		t.Fatalf("tag A count after delete = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/media/"+privateAsset, nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["referenced"] != false {
		t.Fatalf("private asset after ref delete = %d %s", response.StatusCode, payload)
	}
	_ = mediaBefore
}

func uploadPrivateAsset(t *testing.T, e *env, filename string) string {
	t.Helper()
	response, payload := e.upload(t, privatePDF, "application/pdf", filename, "private", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload private = %d %s", response.StatusCode, payload)
	}
	return decode(t, payload)["id"].(string)
}

func TestTagCreateConcurrentHTTP(t *testing.T) {
	e := newEnv(t)
	names := []string{"Concurrent Tag", "concurrent tag", "  CONCURRENT TAG  ", "Concurrent\u00a0Tag"}
	type result struct {
		status int
		id     string
		err    error
	}
	results := make([]result, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			body, err := json.Marshal(map[string]any{"namespace": "test", "name": name})
			if err != nil {
				results[i].err = err
				return
			}
			request, err := http.NewRequest(http.MethodPost, e.http.URL+"/media/api/v1/tags", bytes.NewReader(body))
			if err != nil {
				results[i].err = err
				return
			}
			request.Header.Set("Authorization", "Bearer "+apiToken)
			request.Header.Set("Content-Type", "application/json")
			response, err := e.http.Client().Do(request)
			if err != nil {
				results[i].err = err
				return
			}
			defer func() { _ = response.Body.Close() }()
			payload, err := io.ReadAll(response.Body)
			if err != nil {
				results[i].err = err
				return
			}
			results[i].status = response.StatusCode
			if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
				results[i].err = fmt.Errorf("status %d: %s", response.StatusCode, payload)
				return
			}
			var decoded map[string]any
			if err := json.Unmarshal(payload, &decoded); err != nil {
				results[i].err = err
				return
			}
			results[i].id, _ = decoded["id"].(string)
		}(i, name)
	}
	wg.Wait()
	created := 0
	for i, result := range results {
		if result.err != nil {
			t.Fatalf("concurrent create %q: %v", names[i], result.err)
		}
		if result.id == "" || result.id != results[0].id {
			t.Fatalf("concurrent create %q id = %q, want %q", names[i], result.id, results[0].id)
		}
		if result.status == http.StatusCreated {
			created++
		} else if result.status != http.StatusOK {
			t.Fatalf("concurrent create %q status = %d", names[i], result.status)
		}
	}
	if created != 1 {
		t.Fatalf("created count = %d, want 1", created)
	}
	response, payload := e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["total"] != float64(1) {
		t.Fatalf("concurrent tag list = %d %s", response.StatusCode, payload)
	}
}

func TestTagCreatePunctuationAndReuse(t *testing.T) {
	e := newEnv(t)
	first := createTagHTTP(t, e, "test", "Create, Team; Tag")
	id := first["id"].(string)
	response, payload := e.api(t, http.MethodPost, "/media/api/v1/tags",
		[]byte(`{"namespace":"test","name":"  CREATE, TEAM; TAG  "}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("reuse punctuation tag = %d %s", response.StatusCode, payload)
	}
	reused := decode(t, payload)
	if reused["id"] != id || reused["name"] != "Create, Team; Tag" {
		t.Fatalf("reused punctuation tag = %v", reused)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&limit=200", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["total"] != float64(1) {
		t.Fatalf("punctuation tag count = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs?namespace=test", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["total"] != float64(0) {
		t.Fatalf("refs list after tag create = %d %s", response.StatusCode, payload)
	}
}

func TestReferenceListFiltersAndStrictQuery(t *testing.T) {
	e := newEnv(t)
	tagA := createTagHTTP(t, e, "test", "Alpha")["id"].(string)
	tagB := createTagHTTP(t, e, "test", "Beta")["id"].(string)
	foreign := createTagHTTP(t, e, "other", "Foreign")["id"].(string)

	publicPNG := func() string {
		response, payload := e.upload(t, testPNG(t), "image/png", "Stra\u00dfe Report.png", "public", "")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("upload png = %d %s", response.StatusCode, payload)
		}
		return decode(t, payload)["id"].(string)
	}()
	privatePNG := func() string {
		response, payload := e.upload(t, testPNG(t), "image/png", "hidden image.png", "private", "")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("upload private png = %d %s", response.StatusCode, payload)
		}
		return decode(t, payload)["id"].(string)
	}()
	publicDoc := uploadAsset(t, e, "Cafe\u0301  Notes.pdf")
	privateDocResp, privateDocPayload := e.upload(t, privatePDF, "application/pdf", "100%_draft.pdf", "private", "")
	if privateDocResp.StatusCode != http.StatusOK {
		t.Fatalf("upload private doc = %d %s", privateDocResp.StatusCode, privateDocPayload)
	}
	privateDocID := decode(t, privateDocPayload)["id"].(string)

	refs := []struct {
		key, asset string
		tags       []string
	}{
		{"library:1", publicPNG, []string{tagA}},
		{"library:2", privatePNG, []string{tagB}},
		{"library:3", publicDoc, []string{tagA, tagB}},
		{"library:4", privateDocID, []string{}},
		{"other:1", publicPNG, []string{tagA}},
	}
	for _, ref := range refs {
		response, payload := putReferenceWithTags(t, e, "test", ref.key, ref.asset, map[string]any{"tagIds": ref.tags})
		if response.StatusCode != http.StatusOK {
			t.Fatalf("seed ref %s = %d %s", ref.key, response.StatusCode, payload)
		}
	}

	listKeys := func(query string) ([]string, map[string]any) {
		t.Helper()
		response, payload := e.api(t, http.MethodGet, "/media/api/v1/refs?"+query, nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("list %q = %d %s", query, response.StatusCode, payload)
		}
		body := decode(t, payload)
		items := body["items"].([]any)
		keys := make([]string, 0, len(items))
		for _, item := range items {
			keys = append(keys, item.(map[string]any)["ref"].(map[string]any)["key"].(string))
		}
		return keys, body
	}
	wantKeysFor := func(label, query string, want ...string) {
		t.Helper()
		got, body := listKeys(query)
		if len(got) != len(want) {
			t.Fatalf("%s keys = %v, want %v (body %v)", label, got, want, body)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s keys = %v, want %v", label, got, want)
			}
		}
	}
	wantKeysFor("all", "namespace=test", "library:1", "library:2", "library:3", "library:4", "other:1")
	wantKeysFor("prefix", "namespace=test&prefix=library:", "library:1", "library:2", "library:3", "library:4")
	wantKeysFor("tag A", "namespace=test&tag="+tagA, "library:1", "library:3", "other:1")
	wantKeysFor("tag B", "namespace=test&tag="+tagB, "library:2", "library:3")
	wantKeysFor("unknown tag", "namespace=test&tag="+strings.Repeat("d", 64))
	wantKeysFor("foreign tag", "namespace=test&tag="+foreign)
	wantKeysFor("folded filename", "namespace=test&prefix=library:&q="+strings.ReplaceAll("Strasse report", " ", "+"),
		"library:1")
	wantKeysFor("nfd and spaces filename", "namespace=test&prefix=library:&q=Cafe%CC%81+notes", "library:3")
	wantKeysFor("literal percent", "namespace=test&prefix=library:&q=%25", "library:4")
	wantKeysFor("literal underscore", "namespace=test&prefix=library:&q=_", "library:4")
	wantKeysFor("public", "namespace=test&prefix=library:&visibility=public", "library:1", "library:3")
	wantKeysFor("private", "namespace=test&prefix=library:&visibility=private", "library:2", "library:4")
	wantKeysFor("image or document", "namespace=test&prefix=library:&kind=image&kind=document",
		"library:1", "library:2", "library:3", "library:4")
	wantKeysFor("document deduped", "namespace=test&prefix=library:&kind=document&kind=document",
		"library:3", "library:4")
	wantKeysFor("combined", "namespace=test&prefix=library:&tag="+tagB+"&q=notes&visibility=public&kind=document",
		"library:3")
	wantKeysFor("tag A public", "namespace=test&prefix=library:&tag="+tagA+"&visibility=public", "library:1", "library:3")
	wantKeysFor("tag A private", "namespace=test&prefix=library:&tag="+tagA+"&visibility=private")
	wantKeysFor("empty q", "namespace=test&prefix=library:&q=", "library:1", "library:2", "library:3", "library:4")
	wantKeysFor("whitespace q", "namespace=test&prefix=library:&q=+%C2%A0+", "library:1", "library:2", "library:3", "library:4")
	wantKeysFor("unknown param", "namespace=test&prefix=library:&foo=bar", "library:1", "library:2", "library:3", "library:4")

	// Pagination totals cover all filtered rows and multi-tag refs don't fan out.
	got, body := listKeys("namespace=test&prefix=library:&limit=2&offset=1")
	if len(got) != 2 || got[0] != "library:2" || got[1] != "library:3" ||
		body["total"] != float64(4) || body["limit"] != float64(2) || body["offset"] != float64(1) {
		t.Fatalf("paged = %v %v", got, body)
	}
	got, body = listKeys("namespace=test&prefix=library:&limit=1&offset=2")
	if len(got) != 1 || got[0] != "library:3" || body["total"] != float64(4) {
		t.Fatalf("paged with multi-tag ref = %v %v", got, body)
	}
	got, body = listKeys("namespace=test&prefix=library:&limit=2&offset=99")
	if len(got) != 0 || body["total"] != float64(4) || !strings.Contains(string(mustJSON(t, body["items"])), "[]") {
		t.Fatalf("past end = %v %v", got, body)
	}
	// limit/offset parsing mirrors intQuery: clamp, fallback, floor.
	_, body = listKeys("namespace=test&limit=0&offset=-5")
	if body["limit"] != float64(1) || body["offset"] != float64(0) {
		t.Fatalf("clamped paging = %v", body)
	}
	_, body = listKeys("namespace=test&limit=999&offset=abc")
	if body["limit"] != float64(200) || body["offset"] != float64(0) {
		t.Fatalf("max paging = %v", body)
	}
	_, body = listKeys("namespace=test&limit=2.9&offset=1.7")
	if body["limit"] != float64(2) || body["offset"] != float64(1) {
		t.Fatalf("floored paging = %v", body)
	}

	// Strict query validation.
	errorCases := []struct {
		query string
		code  string
	}{
		{"namespace=test&q=a&q=b", "invalid_query"},
		{"namespace=test&namespace=test", "invalid_query"},
		{"namespace=test&prefix=a&prefix=b", "invalid_query"},
		{"namespace=test&tag=a&tag=b", "invalid_query"},
		{"namespace=test&visibility=public&visibility=private", "invalid_query"},
		{"namespace=test&limit=1&limit=2", "invalid_query"},
		{"namespace=test&offset=1&offset=2", "invalid_query"},
		{"namespace=test&q=a%09b", "invalid_query"},
		{"namespace=test&q=" + strings.Repeat("a", 129), "invalid_query"},
		{"namespace=test&q=" + strings.Repeat("%C3%9F", 128), "invalid_query"},
		{"namespace=test&tag=", "invalid_tag_id"},
		{"namespace=test&tag=bad", "invalid_tag_id"},
		{"namespace=test&visibility=", "invalid_visibility"},
		{"namespace=test&visibility=shadow", "invalid_visibility"},
		{"namespace=test&kind=", "invalid_kind"},
		{"namespace=test&kind=text", "invalid_kind"},
		{"namespace=Bad", "invalid_namespace"},
		{"namespace=test&prefix=bad+prefix", "invalid_prefix"},
	}
	for _, tc := range errorCases {
		response, payload := e.api(t, http.MethodGet, "/media/api/v1/refs?"+tc.query, nil)
		assertErrorCode(t, "refs "+tc.query, response, payload, 400, tc.code)
	}

	// Malformed percent encoding is rejected as invalid_query. Use a raw query
	// so the client does not normalize the invalid escape before sending.
	request, err := http.NewRequest(http.MethodGet, e.http.URL+"/media/api/v1/refs", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.URL.RawQuery = "namespace=test&q=%zz"
	rawResponse, err := e.http.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	rawPayload, readErr := io.ReadAll(rawResponse.Body)
	_ = rawResponse.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	assertErrorCode(t, "malformed percent query", rawResponse, rawPayload, 400, "invalid_query")

	// Existing /media list keeps lenient filter behavior.
	response, payload := e.api(t, http.MethodGet, "/media/api/v1/media?kind=text&visibility=bogus&limit=abc", nil)
	if response.StatusCode != http.StatusOK || decode(t, payload)["limit"] != float64(50) {
		t.Fatalf("lenient media list = %d %s", response.StatusCode, payload)
	}
}

type syncedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncedLogBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncedLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestTagAndSearchLoggingPrivacy(t *testing.T) {
	e := newEnv(t)
	logs := &syncedLogBuffer{}
	e.server.SetLogger(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	nameMarker := "secret-tag-marker-9f3a"
	queryMarker := "secret-query-marker-7b2c"
	created := createTagHTTP(t, e, "test", nameMarker)
	if logs.Len() != 0 {
		t.Fatalf("successful create logged: %q", logs.String())
	}
	asset := uploadAsset(t, e, "privacy.pdf")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "upload completed") {
		if time.Now().After(deadline) {
			t.Fatalf("upload completion was not logged: %q", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	logs.Reset()
	response, payload := putReferenceWithTags(t, e, "test", "library:privacy", asset, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put privacy ref = %d %s", response.StatusCode, payload)
	}
	response, payload = replaceReferenceTagsHTTP(t, e, "test", "library:privacy",
		mustJSON(t, map[string]any{"tagIds": []string{created["id"].(string)}}))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("replace privacy ref = %d %s", response.StatusCode, payload)
	}
	if logs.Len() != 0 {
		t.Fatalf("successful tag replace logged: %q", logs.String())
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&q="+queryMarker, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("search = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs?namespace=test&q="+queryMarker, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("refs search = %d %s", response.StatusCode, payload)
	}
	if logs.Len() != 0 {
		t.Fatalf("successful search logged: %q", logs.String())
	}

	// Expected validation failures log nothing and never echo content.
	response, payload = e.api(t, http.MethodPost, "/media/api/v1/tags",
		mustJSON(t, map[string]any{"namespace": "test", "name": nameMarker + strings.Repeat("x", 65)}))
	assertErrorCode(t, "too long marker name", response, payload, 400, "invalid_tag_name")
	if strings.Contains(string(payload), nameMarker) || logs.Len() != 0 {
		t.Fatalf("expected failure leaked or logged: payload=%s logs=%q", payload, logs.String())
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&q="+strings.Repeat("q", 129), nil)
	assertErrorCode(t, "long marker query", response, payload, 400, "invalid_query")
	if logs.Len() != 0 {
		t.Fatalf("expected query failure logged: %q", logs.String())
	}

	// Forced internal failure logs only identifiers/method/path and never the
	// request content or query string. Rename only the tag table so the rate
	// limiter's table still serves requests and the handler itself fails.
	if _, err := e.server.db.DB().ExecContext(context.Background(),
		`ALTER TABLE tags RENAME TO tags_unavailable`); err != nil {
		t.Fatal(err)
	}
	response, payload = e.api(t, http.MethodPost, "/media/api/v1/tags",
		mustJSON(t, map[string]any{"namespace": "test", "name": nameMarker + "-fail"}))
	assertErrorCode(t, "forced failure", response, payload, 500, "internal_error")
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/tags?namespace=test&q="+queryMarker, nil)
	assertErrorCode(t, "forced query failure", response, payload, 500, "internal_error")
	captured := logs.String()
	for _, marker := range []string{nameMarker, queryMarker} {
		if strings.Contains(captured, marker) {
			t.Fatalf("logs leaked marker %q: %q", marker, captured)
		}
	}
	if strings.Contains(captured, "namespace=test") || !strings.Contains(captured, `/media/api/v1/tags`) {
		t.Fatalf("logs should contain path only, not query string: %q", captured)
	}
	_ = created
}

func TestTagRoutesShareAPIRateLimitWithoutSideEffects(t *testing.T) {
	e := newEnv(t)
	response, payload := e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"rate_limit_api":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch rate limit = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodPost, "/media/api/v1/tags", []byte(`{"namespace":"test","name":"first"}`))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("first tag = %d %s", response.StatusCode, payload)
	}
	response, payload = e.api(t, http.MethodPost, "/media/api/v1/tags", []byte(`{"namespace":"test","name":"second"}`))
	if response.StatusCode != http.StatusTooManyRequests || decode(t, payload)["error"] != "rate_limited" {
		t.Fatalf("rate limited = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", response.Header.Get("Cache-Control"))
	}
	if response.Header.Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	tags, total, err := e.server.db.ListTags(context.Background(), "test", "", 50, 0)
	if err != nil || total != 1 || len(tags) != 1 || tags[0].Name != "first" {
		t.Fatalf("rate-limited request created data: %+v total=%d err=%v", tags, total, err)
	}
}
