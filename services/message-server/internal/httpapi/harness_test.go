package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

const testAPIToken = "test-message-api-token"
const testCursorKey = "0123456789abcdef0123456789abcdef"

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
		"MESSAGE_DATA_DIR":   filepath.Join(dir, "message"),
		"MESSAGE_DB_PATH":    filepath.Join(dir, "message", "db", "message.db"),
		"MESSAGE_API_TOKEN":  testAPIToken,
		"MESSAGE_CURSOR_KEY": testCursorKey,
		"PUBLIC_ORIGIN":      "https://app.example",
		"MESSAGE_SMTP_HOST":  "smtp.example.com",
		"MESSAGE_SMTP_PORT":  "587",
		"MESSAGE_SMTP_FROM":  "noreply@example.com",
		"MESSAGE_SMTP_TLS":   "starttls",
		"LOG_LEVEL":          "error",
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
	return e.auth.Sign("message_box", map[string]any{"box": box}, func(c *authkitjwt.Claims) {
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
	claims := map[string]any{"box": "none", "group_scope": scope}
	if scope == "" {
		claims = map[string]any{"box": "none"}
	}
	return e.auth.Sign("message_box", claims, func(c *authkitjwt.Claims) {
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
	return e.auth.Sign("message_notifications", map[string]any{"action": "manage"}, func(c *authkitjwt.Claims) {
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

func encodeEnvelope(raw string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

const testEnvelope = "eyJ2IjoxfQ" // {"v":1} canonical unpadded base64url

func withFields(base map[string]any, mutators ...func(map[string]any)) []byte {
	for _, mutate := range mutators {
		mutate(base)
	}
	encoded, err := json.Marshal(base)
	if err != nil {
		panic(err)
	}
	return encoded
}

func envelopeFields(key string, mutators ...func(map[string]any)) []byte {
	return withFields(map[string]any{
		"idempotencyKey":    key,
		"contentProtection": "plaintext",
		"contentEnvelope":   testEnvelope,
		"moderationText":    "",
	}, mutators...)
}

func serviceSendPayload(recipients []string, key string, mutators ...func(map[string]any)) []byte {
	return withFields(map[string]any{
		"sourceApp":         "sys-app",
		"recipients":        recipients,
		"idempotencyKey":    key,
		"contentProtection": "plaintext",
		"contentEnvelope":   testEnvelope,
	}, mutators...)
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

func (e *env) serviceSend(t *testing.T, sourceApp string, recipients []string, key string, mutators ...func(map[string]any)) map[string]any {
	t.Helper()
	body := serviceSendPayload(recipients, key, func(p map[string]any) {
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

func groupPayload(label, displayName, protection, policy, visibility string, limit int, extra ...func(map[string]any)) []byte {
	return withFields(map[string]any{
		"label":             label,
		"displayName":       displayName,
		"contentProtection": protection,
		"postPolicy":        policy,
		"memberVisibility":  visibility,
		"memberLimit":       limit,
	}, extra...)
}

func (e *env) createGroup(t *testing.T, token string, payload []byte) map[string]any {
	t.Helper()
	response, raw := e.capability(t, http.MethodPost, "/message/api/v1/groups", token, payload)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create group = %d %s", response.StatusCode, raw)
	}
	return decodeJSON(t, raw)
}

func (e *env) sendGroup(t *testing.T, token, groupID string, payload []byte) map[string]any {
	t.Helper()
	response, raw := e.capability(t, http.MethodPost, "/message/api/v1/groups/"+groupID+"/messages", token, payload)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("group send = %d %s", response.StatusCode, raw)
	}
	return decodeJSON(t, raw)
}

func jsonMarshal(value any) ([]byte, error) {
	return json.Marshal(value)
}

func (e *env) listAllEmailJobs(t *testing.T) []store.EmailJob {
	t.Helper()
	jobs, _, err := e.server.db.ListEmailJobs(context.Background(), store.EmailJobListFilter{State: "all", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

// triggerGCWait posts a manual GC trigger and polls status until the run is
// terminal, returning the terminal run object.
func (e *env) triggerGCWait(t *testing.T) map[string]any {
	t.Helper()
	response, payload := e.service(t, http.MethodPost, "/message/api/v1/admin/maintenance/gc", nil)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("gc trigger = %d %s", response.StatusCode, payload)
	}
	triggered := decodeJSON(t, payload)
	wantKeys(t, "gcTrigger", triggered, "run")
	run := triggered["run"].(map[string]any)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if run["state"] != "running" {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("gc run did not finish: %v", run)
		}
		time.Sleep(time.Millisecond)
		response, payload = e.service(t, http.MethodGet, "/message/api/v1/admin/maintenance/gc", nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("gc status = %d %s", response.StatusCode, payload)
		}
		status := decodeJSON(t, payload)
		wantKeys(t, "gcStatus", status, "run")
		if status["run"] == nil {
			t.Fatalf("gc status missing run: %s", payload)
		}
		run = status["run"].(map[string]any)
	}
}
