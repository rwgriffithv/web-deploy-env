package httpapi_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
)

func TestSuccessfulRequestsDoNotLog(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	api := newTestAPIWithLogger(t, config.Config{APIToken: testToken}, nil, nil, logger)

	for _, path := range []string{
		"/speech/healthz",
		"/speech/api/v1/capability-contract",
		"/speech/client/v1/speech-client.js",
	} {
		token := ""
		if path != "/speech/healthz" {
			token = testToken
		}
		recorder := api.do(t, http.MethodGet, path, token, "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d: %s", path, recorder.Code, recorder.Body.String())
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("successful requests were logged: %s", logs.String())
	}
}

func TestRequestFailureLogsStandardFieldsWithoutBody(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	api := newTestAPIWithLogger(t, config.Config{APIToken: testToken}, nil, nil, logger)
	if err := api.db.Close(); err != nil {
		t.Fatal(err)
	}
	const body = `{"label":"SECRET LABEL SENTINEL","enabled":true,"phrases":["SECRET PHRASE SENTINEL"]}`
	recorder := api.do(t, http.MethodPut, "/speech/api/v1/phrase-profiles/secret-test", testToken, body)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	output := logs.String()
	for _, field := range []string{
		`"msg":"request failed"`,
		`"err":`,
		`"method":"PUT"`,
		`"path":"/speech/api/v1/phrase-profiles/secret-test"`,
	} {
		if !strings.Contains(output, field) {
			t.Fatalf("missing %s in log line: %s", field, output)
		}
	}
	if strings.Contains(output, "SECRET LABEL SENTINEL") || strings.Contains(output, "SECRET PHRASE SENTINEL") {
		t.Fatalf("logs contain request body content: %s", output)
	}
}
