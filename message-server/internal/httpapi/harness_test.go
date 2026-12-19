package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
)

const testAPIToken = "test-message-api-token"

type env struct {
	server *Server
	http   *httptest.Server
	cfg    config.Config
	auth   *authcaptest.Harness
	clock  time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, nil)
}

func newEnvWith(t *testing.T, overrides map[string]string) *env {
	t.Helper()
	dir := t.TempDir()
	values := map[string]string{
		"MESSAGE_DATA_DIR":              filepath.Join(dir, "message"),
		"MESSAGE_DB_PATH":               filepath.Join(dir, "message", "db", "message.db"),
		"MESSAGE_API_TOKEN":             testAPIToken,
		"MESSAGE_SMTP_HOST":             "smtp.example.com",
		"MESSAGE_SMTP_PORT":             "587",
		"MESSAGE_SMTP_FROM":             "noreply@example.com",
		"MESSAGE_SMTP_TLS":              "starttls",
		"MESSAGE_EMAIL_ALLOWED_ORIGINS": "https://app.example",
		"LOG_LEVEL":                     "silent",
	}
	for key, value := range overrides {
		if value == "<unset>" {
			delete(values, key)
		} else {
			values[key] = value
		}
	}
	cfg, err := config.Load(func(name string) string { return values[name] })
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	auth := authcaptest.New(t)
	verifier := authcap.ServiceVerifier(auth.Verifier)
	if _, customAuth := overrides["AUTH_SERVICE_URL"]; customAuth {
		custom, err := authcap.New(authcap.Options{
			AuthServiceURL: cfg.AuthServiceURL,
			JWKSURL:        cfg.AuthJWKSURL,
			ClockSkew:      time.Duration(cfg.AuthClockSkewSeconds) * time.Second,
		})
		if err != nil {
			t.Fatalf("auth verifier: %v", err)
		}
		verifier = custom
	}
	server, err := New(cfg, verifier)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	server.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	e := &env{
		server: server,
		cfg:    cfg,
		auth:   auth,
		clock:  time.Unix(1_800_000_000, 0).UTC(),
	}
	server.now = func() time.Time { return e.clock }
	server.started = e.clock
	e.http = httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		e.http.Close()
		_ = server.CloseDB()
	})
	return e
}

func (e *env) do(t *testing.T, method, path string, headers map[string]string, body []byte) (*http.Response, []byte) {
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
	if got := response.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("%s %s Cache-Control = %q, want no-store", method, path, got)
	}
	if got := response.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("%s %s Content-Type = %q, want application/json", method, path, got)
	}
	for _, forbidden := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials"} {
		if value := response.Header.Get(forbidden); value != "" {
			t.Fatalf("%s %s set forbidden header %s: %q", method, path, forbidden, value)
		}
	}
	return response, payload
}

func (e *env) service(t *testing.T, method, path string, body []byte) (*http.Response, []byte) {
	t.Helper()
	headers := map[string]string{"Authorization": "Bearer " + testAPIToken}
	if body != nil {
		headers["Content-Type"] = "application/json"
	}
	return e.do(t, method, path, headers, body)
}

func (e *env) capability(t *testing.T, method, path, token string, body []byte) (*http.Response, []byte) {
	t.Helper()
	headers := map[string]string{"Authorization": "Capability " + token}
	if body != nil {
		headers["Content-Type"] = "application/json"
	}
	return e.do(t, method, path, headers, body)
}

func (e *env) anonymous(t *testing.T, method, path string, body []byte) (*http.Response, []byte) {
	t.Helper()
	var headers map[string]string
	if body != nil {
		headers = map[string]string{"Content-Type": "application/json"}
	}
	return e.do(t, method, path, headers, body)
}

func (e *env) signRead(subject, box string) string {
	return e.auth.Sign("message_read", map[string]any{"box": box}, func(c *authkitjwt.Claims) {
		c.Subject = "user:" + subject
		c.ClientID = "app-client"
	})
}

func (e *env) signSend(subject string, maxRecipients int) string {
	return e.auth.Sign("message_send", map[string]any{"max_recipients": maxRecipients}, func(c *authkitjwt.Claims) {
		c.Subject = "user:" + subject
		c.ClientID = "app-client"
	})
}

func (e *env) signReadGroupScope(subject, scope string) string {
	return e.auth.Sign("message_read", map[string]any{"box": "none", "group_scope": scope}, func(c *authkitjwt.Claims) {
		c.Subject = "user:" + subject
		c.ClientID = "app-client"
	})
}

func (e *env) signGroupManage(subject, scope string, maxMembers int) string {
	return e.auth.Sign("message_group_manage", map[string]any{"scope": scope, "max_members": maxMembers}, func(c *authkitjwt.Claims) {
		c.Subject = "user:" + subject
		c.ClientID = "app-client"
	})
}

func (e *env) signAddress(subject string) string {
	return e.auth.Sign("message_address", map[string]any{"action": "manage"}, func(c *authkitjwt.Claims) {
		c.Subject = "user:" + subject
		c.ClientID = "app-client"
	})
}

func decodeJSON(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(payload, &object); err != nil {
		t.Fatalf("decode JSON %q: %v", payload, err)
	}
	return object
}

func wantError(t *testing.T, response *http.Response, payload []byte, status int, code string) {
	t.Helper()
	if response.StatusCode != status {
		t.Fatalf("status = %d, want %d; body = %s", response.StatusCode, status, payload)
	}
	object := decodeJSON(t, payload)
	if len(object) != 1 || object["error"] != code {
		t.Fatalf("error body = %s, want {\"error\":%q}", payload, code)
	}
}

func sendPayload(t *testing.T, recipients []string, key string, mutators ...func(map[string]any)) []byte {
	t.Helper()
	payload := map[string]any{
		"recipients":     recipients,
		"kind":           "qa_reply",
		"subject":        "Your question was answered",
		"body":           "An admin replied in the app.",
		"idempotencyKey": key,
	}
	for _, mutate := range mutators {
		mutate(payload)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func wantKeys(t *testing.T, label string, object map[string]any, keys ...string) {
	t.Helper()
	if len(object) != len(keys) {
		t.Fatalf("%s keys = %v, want %v", label, sortedKeys(object), keys)
	}
	for _, key := range keys {
		if _, ok := object[key]; !ok {
			t.Fatalf("%s missing key %q (got %v)", label, key, sortedKeys(object))
		}
	}
}

func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// Direct service send helper used by tests that only need stored rows.
func (e *env) serviceSend(t *testing.T, sourceApp string, recipients []string, key string, mutators ...func(map[string]any)) map[string]any {
	t.Helper()
	body := sendPayload(t, recipients, key, func(p map[string]any) {
		if sourceApp != "" {
			p["sourceApp"] = sourceApp
		}
	}, func(p map[string]any) {
		for _, m := range mutators {
			m(p)
		}
	})
	response, payload := e.service(t, http.MethodPost, "/message/api/v1/service/messages", body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service send = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)
}

func (e *env) capabilitySend(t *testing.T, subject string, recipients []string, key string, mutators ...func(map[string]any)) map[string]any {
	t.Helper()
	body := sendPayload(t, recipients, key, mutators...)
	response, payload := e.capability(t, http.MethodPost, "/message/api/v1/messages", e.signSend(subject, 100), body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("capability send = %d %s", response.StatusCode, payload)
	}
	return decodeJSON(t, payload)
}
