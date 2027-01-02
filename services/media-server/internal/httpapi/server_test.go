package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

const apiToken = "test-api-token"

type env struct {
	server *Server
	http   *httptest.Server
	cfg    config.Config
	auth   *authcaptest.Harness
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, nil)
}

// waitForMaintenanceIdle waits for the startup deletion drain to finish so
// tests that trigger GC or backdate expiries do not race the background loop.
func waitForMaintenanceIdle(t *testing.T, server *Server) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := server.db.GetMaintenanceStatus(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if status != nil && status.LastRunAt != nil && status.ClaimToken == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("maintenance startup drain did not finish: %+v", status)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func newEnvWith(t *testing.T, overrides map[string]string) *env {
	t.Helper()
	dir := t.TempDir()
	values := map[string]string{
		"MEDIA_DATA_DIR":          filepath.Join(dir, "media", "data"),
		"MEDIA_TMP_DIR":           filepath.Join(dir, "media", "tmp"),
		"DATABASE_URL":            testdb.DSN(t),
		"AUTH_SERVICE_URL":        "http://auth:8082",
		"MEDIA_API_TOKEN":         apiToken,
		"MEDIA_MAX_UPLOAD_MB":     "1",
		"MEDIA_RATE_LIMIT_UPLOAD": "1000",
		"MEDIA_RATE_LIMIT_API":    "1000",
		// Keep uploads independent of the optional native image pipeline.
		"MEDIA_STRIP_METADATA": "false",
		"LOG_LEVEL":            "error",
	}
	for key, value := range overrides {
		values[key] = value
	}
	cfg, err := config.Load(func(name string) string { return values[name] })
	if err != nil {
		t.Fatal(err)
	}
	auth := authcaptest.New(t)
	server, err := New(cfg, auth.Verifier)
	if err != nil {
		t.Fatal(err)
	}
	server.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	server.StartMaintenance(context.Background())
	waitForMaintenanceIdle(t, server)
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		_ = server.Close()
	})
	return &env{server: server, http: httpServer, cfg: cfg, auth: auth}
}

func (e *env) readAssetToken(assetID string, file string) string {
	claims := map[string]any{"asset_id": assetID}
	if file != "" {
		claims["file"] = file
	}
	return e.auth.Sign("media_read_asset", claims, nil)
}

func (e *env) readReferenceToken(namespace, key, file string) string {
	claims := map[string]any{"namespace": namespace, "key": key}
	if file != "" {
		claims["file"] = file
	}
	return e.auth.Sign("media_read_reference", claims, nil)
}

func (e *env) readNamespaceToken(namespace, prefix, file string) string {
	claims := map[string]any{"namespace": namespace}
	if prefix != "" {
		claims["prefix"] = prefix
	}
	if file != "" {
		claims["file"] = file
	}
	return e.auth.Sign("media_read_namespace", claims, nil)
}

func privatePath(mediaID, file, token string) string {
	return "/media/private/" + mediaID + "/" + file + "?cap=" + token
}

func (e *env) request(t *testing.T, method, path string, headers map[string]string, body []byte) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, e.http.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := e.http.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, payload
}

func (e *env) api(t *testing.T, method, path string, body []byte) (*http.Response, []byte) {
	t.Helper()
	headers := map[string]string{"Authorization": "Bearer " + apiToken}
	if body != nil {
		headers["Content-Type"] = "application/json"
	}
	return e.request(t, method, path, headers, body)
}

func decode(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("decode %q: %v", payload, err)
	}
	return decoded
}

func TestHealthAndRouting(t *testing.T) {
	e := newEnv(t)

	response, payload := e.request(t, http.MethodGet, "/healthz", nil, nil)
	if response.StatusCode != http.StatusOK || string(payload) != `{"status":"ok"}` {
		t.Fatalf("health = %d %s", response.StatusCode, payload)
	}

	response, payload = e.request(t, http.MethodGet, "/nope?x=1", nil, nil)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", response.StatusCode)
	}
	body := decode(t, payload)
	if body["message"] != "Route GET:/nope?x=1 not found" || body["error"] != "Not Found" || body["statusCode"] != float64(404) {
		t.Fatalf("body = %v", body)
	}

	response, payload = e.request(t, http.MethodPost, "/healthz", nil, nil)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("method mismatch status = %d", response.StatusCode)
	}
	if message := decode(t, payload)["message"]; message != "Route POST:/healthz not found" {
		t.Fatalf("message = %v", message)
	}
}

func TestManagementAuth(t *testing.T) {
	e := newEnv(t)

	response, _ := e.request(t, http.MethodGet, "/media/api/v1/media", nil, nil)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d", response.StatusCode)
	}
	response, _ = e.request(t, http.MethodGet, "/media/api/v1/media", map[string]string{"Authorization": "Bearer wrong"}, nil)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d", response.StatusCode)
	}
	response, payload := e.api(t, http.MethodGet, "/media/api/v1/media", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("valid token = %d %s", response.StatusCode, payload)
	}
	body := decode(t, payload)
	if body["limit"] != float64(50) || body["offset"] != float64(0) {
		t.Fatalf("body = %v", body)
	}
}

func TestSettingsContract(t *testing.T) {
	e := newEnv(t)

	response, payload := e.api(t, http.MethodGet, "/media/api/v1/settings", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("get settings = %d", response.StatusCode)
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := response.Header.Get(header); got != "" {
			t.Fatalf("%s = %q, want absent", header, got)
		}
	}
	if got := response.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	body := decode(t, payload)
	if len(body["definitions"].([]any)) == 0 {
		t.Fatal("missing definitions")
	}
	values := body["settings"].(map[string]any)
	for key, want := range map[string]float64{
		"upload_sessions_per_subject":    3,
		"upload_sessions_total":          128,
		"upload_stream_concurrency":      4,
		"upload_finish_concurrency":      2,
		"upload_rate_mb_per_min":         120,
		"upload_rate_burst_mb":           32,
		"upload_service_sessions":        4,
		"upload_service_rate_mb_per_min": 240,
		"upload_service_rate_burst_mb":   64,
	} {
		if values[key] != want {
			t.Fatalf("setting %s = %v, want %v", key, values[key], want)
		}
	}
	definitionKeys := map[string]bool{}
	for _, entry := range body["definitions"].([]any) {
		definitionKeys[entry.(map[string]any)["key"].(string)] = true
	}
	for _, key := range []string{
		"unreferenced_retention_days", "orphan_grace_hours",
		"upload_sessions_per_subject", "upload_sessions_total", "upload_stream_concurrency", "upload_finish_concurrency",
		"video_transcode_concurrency", "video_transcode_queue", "audio_transcode_concurrency", "audio_transcode_queue",
		"video_max_duration_seconds", "video_max_long_edge", "video_max_short_edge", "audio_max_duration_seconds",
	} {
		if !definitionKeys[key] {
			t.Fatalf("missing setting definition %q", key)
		}
	}
	variants := body["variants"].([]any)
	found := false
	for _, entry := range variants {
		variant := entry.(map[string]any)
		if variant["name"] == "lg" && variant["width"] == float64(1920) {
			found = true
		}
	}
	if !found {
		t.Fatalf("variants = %v", variants)
	}

	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"rate_limit_public":500,"transform_queue":8}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch = %d %s", response.StatusCode, payload)
	}
	updated := decode(t, payload)["settings"].(map[string]any)
	if updated["rate_limit_public"] != float64(500) || updated["transform_queue"] != float64(8) {
		t.Fatalf("updated = %v", updated)
	}

	response, _ = e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"rate_limit_public":0}`))
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid = %d", response.StatusCode)
	}
	response, _ = e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{}`))
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty = %d", response.StatusCode)
	}

	oversized := []byte(`{"padding":"` + strings.Repeat("x", config.JSONBodyLimit) + `"}`)
	response, _ = e.api(t, http.MethodPatch, "/media/api/v1/settings", oversized)
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized = %d", response.StatusCode)
	}
}

func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	response, payload := e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"rate_limit_public":1}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch = %d %s", response.StatusCode, payload)
	}
	path := "/media/public/" + strings.Repeat("a", 64) + "/original.png"
	first, _ := e.request(t, http.MethodGet, path, nil, nil)
	if first.StatusCode != http.StatusNotFound {
		t.Fatalf("first = %d", first.StatusCode)
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := first.Header.Get(header); got != "" {
			t.Fatalf("%s = %q, want absent", header, got)
		}
	}
	second, payload := e.request(t, http.MethodGet, path, nil, nil)
	if second.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second = %d %s", second.StatusCode, payload)
	}
	retry, err := strconv.Atoi(second.Header.Get("Retry-After"))
	if err != nil || retry < 1 {
		t.Fatalf("Retry-After = %q", second.Header.Get("Retry-After"))
	}
	for _, header := range []string{"RateLimit-Limit", "RateLimit-Remaining", "RateLimit-Reset"} {
		if got := second.Header.Get(header); got != "" {
			t.Fatalf("rejected %s = %q, want absent", header, got)
		}
	}
	if got := second.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("rejected Cache-Control = %q, want no-store", got)
	}
	if decode(t, payload)["error"] != "rate_limited" {
		t.Fatalf("body = %s", payload)
	}
}

// --- Response-contract characterization -------------------------------------
//
// These tests freeze the media API wire contract before the typed-response
// refactor: key sets, JSON kinds, and both GC shapes' key sets. They run
// against the current implementation and must stay green afterwards.

func decodeRaw(t testing.TB, payload []byte) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(payload, &object); err != nil {
		t.Fatalf("decode %q: %v", payload, err)
	}
	return object
}

func rawKind(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "empty"
	}
	switch trimmed[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

func assertKeys(t testing.TB, label string, object map[string]json.RawMessage, want ...string) {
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

func assertKind(t testing.TB, label string, raw json.RawMessage, want string) {
	t.Helper()
	if got := rawKind(raw); got != want {
		t.Fatalf("%s kind = %s, want %s (%s)", label, got, want, raw)
	}
}

func assertBoolean(t testing.TB, label string, raw json.RawMessage, want bool) {
	t.Helper()
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("%s: decode boolean: %v", label, err)
	}
	if value != want {
		t.Fatalf("%s = %v, want %v", label, value, want)
	}
}

func jsonString(t testing.TB, raw json.RawMessage) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode string: %v", err)
	}
	return value
}

func rawObject(t testing.TB, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	assertKind(t, label, raw, "object")
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("%s: decode object: %v", label, err)
	}
	return object
}

func firstArrayObject(t testing.TB, label string, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	assertKind(t, label, raw, "array")
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("%s: decode array: %v", label, err)
	}
	if len(items) == 0 {
		t.Fatalf("%s: array is empty", label)
	}
	return rawObject(t, label+"[0]", items[0])
}

func assertNumberFields(t testing.TB, label string, object map[string]json.RawMessage) {
	t.Helper()
	for key, value := range object {
		assertKind(t, label+"."+key, value, "number")
	}
}

func assertHasKeys(t testing.TB, label string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	for _, key := range want {
		if _, ok := object[key]; !ok {
			t.Fatalf("%s missing key %q (have %v)", label, key, object)
		}
	}
}

func assertOnlyKeys(t testing.TB, label string, object map[string]json.RawMessage, allowed ...string) {
	t.Helper()
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	for key := range object {
		if _, ok := set[key]; !ok {
			t.Fatalf("%s has unexpected key %q", label, key)
		}
	}
}

var mediaRowKeys = []string{
	"id", "blobId", "originalName", "mime", "ext", "size", "width", "height", "durationMs",
	"kind", "visibility", "createdAt", "referenced", "referencedAt", "unreferencedAt",
}

func assertMediaRowObject(t testing.TB, label string, object map[string]json.RawMessage) {
	t.Helper()
	assertKeys(t, label, object, mediaRowKeys...)
	assertKind(t, label+".id", object["id"], "string")
	assertKind(t, label+".size", object["size"], "number")
	assertKind(t, label+".referenced", object["referenced"], "boolean")
	assertKind(t, label+".kind", object["kind"], "string")
	assertKind(t, label+".visibility", object["visibility"], "string")
}

var referenceKeys = []string{"namespace", "key", "assetId", "payload", "tags", "createdAt", "updatedAt"}

func assertReferenceObject(t testing.TB, label string, object map[string]json.RawMessage) {
	t.Helper()
	assertKeys(t, label, object, referenceKeys...)
	assertKind(t, label+".payload", object["payload"], "object")
	assertKind(t, label+".assetId", object["assetId"], "string")
	assertKind(t, label+".tags", object["tags"], "array")
}

var gcResultKeys = []string{
	"purgedAssets", "purgedBlobs", "removedFiles", "failedFiles",
	"removedOrphanFiles", "removedSessions", "removedUploads", "removedTmp",
	"missingFiles",
}

func testPNG(t testing.TB) []byte {
	t.Helper()
	// Generate a valid 1x1 transparent PNG instead of embedding bytes: strict
	// libvips builds reject fixtures whose chunk CRCs are wrong.
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestContractMediaCoreEnvelopes(t *testing.T) {
	e := newEnv(t)

	response, payload := e.request(t, http.MethodGet, "/healthz", nil, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("health = %d %s", response.StatusCode, payload)
	}
	health := decodeRaw(t, payload)
	assertKeys(t, "health", health, "status")
	assertKind(t, "health.status", health["status"], "string")

	response, payload = e.request(t, http.MethodGet, "/nope", nil, nil)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("notFound = %d", response.StatusCode)
	}
	notFound := decodeRaw(t, payload)
	assertKeys(t, "notFound", notFound, "message", "error", "statusCode")
	assertKind(t, "notFound.message", notFound["message"], "string")
	assertKind(t, "notFound.error", notFound["error"], "string")
	assertKind(t, "notFound.statusCode", notFound["statusCode"], "number")

	response, payload = e.request(t, http.MethodGet, "/media/api/v1/media", nil, nil)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized = %d", response.StatusCode)
	}
	failure := decodeRaw(t, payload)
	assertKeys(t, "error", failure, "error")
	assertKind(t, "error.error", failure["error"], "string")

	response, payload = e.upload(t, testPNG(t), "image/png", "dot.png", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	uploaded := decodeRaw(t, payload)
	assertMediaRowObject(t, "upload", uploaded)
	mediaID := jsonString(t, uploaded["id"])

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/media/"+mediaID, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("getMedia = %d %s", response.StatusCode, payload)
	}
	assertMediaRowObject(t, "getMedia", decodeRaw(t, payload))

	referenceBody := []byte(`{"assetId":"` + mediaID + `","payload":{"file":"original.png"}}`)
	response, payload = e.api(t, http.MethodPut, "/media/api/v1/refs/test/key", referenceBody)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("putReference = %d %s", response.StatusCode, payload)
	}
	putReference := decodeRaw(t, payload)
	assertKeys(t, "putReference", putReference, "ref", "asset")
	assertReferenceObject(t, "putReference.ref", rawObject(t, "putReference.ref", putReference["ref"]))
	assertMediaRowObject(t, "putReference.asset", rawObject(t, "putReference.asset", putReference["asset"]))

	// listMedia only returns referenced assets, so it runs after the put.
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/media", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("listMedia = %d %s", response.StatusCode, payload)
	}
	list := decodeRaw(t, payload)
	assertKeys(t, "listMedia", list, "items", "limit", "offset")
	assertKind(t, "listMedia.items", list["items"], "array")
	assertKind(t, "listMedia.limit", list["limit"], "number")
	assertKind(t, "listMedia.offset", list["offset"], "number")
	assertMediaRowObject(t, "listMedia.items[0]",
		firstArrayObject(t, "listMedia.items", list["items"]))

	// An empty list stays an array rather than turning into null.
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/media?kind=document", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("empty listMedia = %d %s", response.StatusCode, payload)
	}
	emptyList := decodeRaw(t, payload)
	assertKind(t, "emptyListMedia.items", emptyList["items"], "array")
	if got := string(bytes.TrimSpace(emptyList["items"])); got != "[]" {
		t.Fatalf("emptyListMedia.items = %s, want []", got)
	}

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs/test/key", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("getReference = %d %s", response.StatusCode, payload)
	}
	getReference := decodeRaw(t, payload)
	assertKeys(t, "getReference", getReference, "ref", "asset")

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/capability-contract", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("capabilityContract = %d %s", response.StatusCode, payload)
	}
	contract := decodeRaw(t, payload)
	assertKeys(t, "capabilityContract", contract, "version", "audience", "purposes")
	assertKind(t, "capabilityContract.version", contract["version"], "number")
	assertKind(t, "capabilityContract.audience", contract["audience"], "string")
	contractPurpose := firstArrayObject(t, "capabilityContract.purposes", contract["purposes"])
	assertHasKeys(t, "capabilityContract.purposes[0]", contractPurpose,
		"name", "description", "audience", "defaultTtlSeconds", "maxTtlSeconds",
		"claimSchema", "revocable", "requireIntrospection", "maxMintsPerMinute")
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("capabilityContract Cache-Control = %q", response.Header.Get("Cache-Control"))
	}

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/refs?namespace=test&prefix=key", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("listReferences = %d %s", response.StatusCode, payload)
	}
	references := decodeRaw(t, payload)
	assertKeys(t, "listReferences", references, "items", "total", "limit", "offset")
	assertKind(t, "listReferences.items", references["items"], "array")
	assertKind(t, "listReferences.total", references["total"], "number")
	item := firstArrayObject(t, "listReferences.items", references["items"])
	assertKeys(t, "listReferences.items[0]", item, "ref", "asset")
	assertReferenceObject(t, "listReferences.items[0].ref", rawObject(t, "listReferences.items[0].ref", item["ref"]))
	assertMediaRowObject(t, "listReferences.items[0].asset", rawObject(t, "listReferences.items[0].asset", item["asset"]))

	// The HMAC issuance endpoints are absent (no alias).
	response, _ = e.api(t, http.MethodPost, "/media/api/v1/media/"+mediaID+"/sign", []byte(`{}`))
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("sign endpoint = %d, want 404", response.StatusCode)
	}
	response, _ = e.api(t, http.MethodPost, "/media/api/v1/upload-grants", []byte(`{}`))
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("upload-grants endpoint = %d, want 404", response.StatusCode)
	}

	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/refs/test/key", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deleteReference = %d %s", response.StatusCode, payload)
	}
	deletedRef := decodeRaw(t, payload)
	assertKeys(t, "deleteReference", deletedRef, "success")
	assertBoolean(t, "deleteReference.success", deletedRef["success"], true)

	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/media/"+mediaID, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deleteMedia = %d %s", response.StatusCode, payload)
	}
	deletedMedia := decodeRaw(t, payload)
	assertKeys(t, "deleteMedia", deletedMedia, "success", "purged")
	assertBoolean(t, "deleteMedia.success", deletedMedia["success"], true)
	assertKind(t, "deleteMedia.purged", deletedMedia["purged"], "boolean")
}

func TestContractMediaSettingsStatsAndGC(t *testing.T) {
	e := newEnv(t)

	response, payload := e.api(t, http.MethodGet, "/media/api/v1/settings", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("getSettings = %d %s", response.StatusCode, payload)
	}
	settingsBody := decodeRaw(t, payload)
	assertKeys(t, "getSettings", settingsBody, "settings", "definitions", "variants")
	settings := rawObject(t, "getSettings.settings", settingsBody["settings"])
	if len(settings) == 0 {
		t.Fatal("getSettings.settings is empty")
	}
	assertNumberFields(t, "getSettings.settings", settings)
	assertKind(t, "getSettings.definitions", settingsBody["definitions"], "array")
	definition := firstArrayObject(t, "getSettings.definitions", settingsBody["definitions"])
	assertHasKeys(t, "getSettings.definitions[0]", definition, "key", "label", "default", "min", "max")
	assertOnlyKeys(t, "getSettings.definitions[0]", definition,
		"key", "label", "default", "min", "max", "unit")
	assertKind(t, "getSettings.definitions[0].key", definition["key"], "string")
	assertKind(t, "getSettings.definitions", settingsBody["definitions"], "array")
	assertKind(t, "getSettings.variants", settingsBody["variants"], "array")
	variant := firstArrayObject(t, "getSettings.variants", settingsBody["variants"])
	assertKeys(t, "getSettings.variants[0]", variant, "name", "width")
	assertKind(t, "getSettings.variants[0].name", variant["name"], "string")
	assertKind(t, "getSettings.variants[0].width", variant["width"], "number")

	response, payload = e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(`{"rate_limit_public":500}`))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patchSettings = %d %s", response.StatusCode, payload)
	}
	patched := decodeRaw(t, payload)
	assertKeys(t, "patchSettings", patched, "settings")
	assertNumberFields(t, "patchSettings.settings", rawObject(t, "patchSettings.settings", patched["settings"]))

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d %s", response.StatusCode, payload)
	}
	stats := decodeRaw(t, payload)
	assertKeys(t, "stats", stats,
		"uptimeSeconds", "counters", "storage", "settings", "maintenance",
		"pendingFileDeletions", "references", "missingFiles")
	assertKind(t, "stats.uptimeSeconds", stats["uptimeSeconds"], "number")
	assertKeys(t, "stats.counters", rawObject(t, "stats.counters", stats["counters"]),
		"requests", "rateLimited", "overloaded", "uploadsCompleted", "transforms")
	assertNumberFields(t, "stats.counters", rawObject(t, "stats.counters", stats["counters"]))
	storage := rawObject(t, "stats.storage", stats["storage"])
	assertKeys(t, "stats.storage", storage, "bytes", "media", "assets", "derivatives")
	for _, key := range []string{"bytes", "media", "assets"} {
		assertKind(t, "stats.storage."+key, storage[key], "number")
	}
	derivativeStats := rawObject(t, "stats.storage.derivatives", storage["derivatives"])
	assertKeys(t, "stats.storage.derivatives", derivativeStats, "pending", "running", "ready", "failed", "bytes")
	assertNumberFields(t, "stats.storage.derivatives", derivativeStats)
	maintenance := rawObject(t, "stats.maintenance", stats["maintenance"])
	assertHasKeys(t, "stats.maintenance", maintenance,
		"lastRunAt", "lastSuccessAt", "runs", "failures", "missingFiles")
	assertOnlyKeys(t, "stats.maintenance", maintenance,
		"lastRunAt", "lastSuccessAt", "lastError", "runs", "failures", "missingFiles")
	for _, key := range []string{"runs", "failures", "missingFiles"} {
		assertKind(t, "stats.maintenance."+key, maintenance[key], "number")
	}
	for _, key := range []string{"pendingFileDeletions", "references", "missingFiles"} {
		assertKind(t, "stats."+key, stats[key], "number")
	}
	assertNumberFields(t, "stats.settings", rawObject(t, "stats.settings", stats["settings"]))

	response, payload = e.api(t, http.MethodPost, "/media/api/v1/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("maintenanceGC = %d %s", response.StatusCode, payload)
	}
	gc := decodeRaw(t, payload)
	if _, partial := gc["result"]; partial {
		assertKeys(t, "maintenanceGC.partial", gc, "result", "errors")
		assertKeys(t, "maintenanceGC.partial.result", rawObject(t, "result", gc["result"]), gcResultKeys...)
		assertKind(t, "maintenanceGC.partial.errors", gc["errors"], "array")
	} else {
		assertKeys(t, "maintenanceGC", gc, gcResultKeys...)
		assertNumberFields(t, "maintenanceGC", gc)
	}
}
