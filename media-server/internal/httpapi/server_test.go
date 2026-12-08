package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
)

const (
	apiToken      = "test-api-token"
	signingSecret = "test-signing-secret"
)

type env struct {
	server *Server
	http   *httptest.Server
	cfg    config.Config
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	values := map[string]string{
		"MEDIA_DATA_DIR":       filepath.Join(dir, "media"),
		"MEDIA_DB_PATH":        filepath.Join(dir, "sqlite", "media.db"),
		"MEDIA_TUS_DIR":        filepath.Join(dir, "tus"),
		"MEDIA_API_TOKEN":      apiToken,
		"MEDIA_SIGNING_SECRET": signingSecret,
		"MEDIA_MAX_UPLOAD_MB":  "1",
		"LOG_LEVEL":            "silent",
	}
	cfg, err := config.Load(func(name string) string { return values[name] })
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	server.StartMaintenance(context.Background())
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		_ = server.Close()
	})
	return &env{server: server, http: httpServer, cfg: cfg}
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
	if response.Header.Get("RateLimit-Limit") == "" {
		t.Fatal("missing rate limit header")
	}
	body := decode(t, payload)
	if len(body["definitions"].([]any)) == 0 {
		t.Fatal("missing definitions")
	}
	definitionKeys := map[string]bool{}
	for _, entry := range body["definitions"].([]any) {
		definitionKeys[entry.(map[string]any)["key"].(string)] = true
	}
	for _, key := range []string{"unreferenced_retention_days", "orphan_grace_hours", "temp_file_grace_hours", "upload_grant_grace_hours"} {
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
	if first.Header.Get("RateLimit-Limit") != "1" {
		t.Fatalf("limit header = %q", first.Header.Get("RateLimit-Limit"))
	}
	second, payload := e.request(t, http.MethodGet, path, nil, nil)
	if second.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second = %d %s", second.StatusCode, payload)
	}
	if second.Header.Get("Retry-After") == "" {
		t.Fatal("missing retry-after")
	}
	if decode(t, payload)["error"] != "rate_limited" {
		t.Fatalf("body = %s", payload)
	}
}
