package httpapi

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEncodeFailureLogsStandardFields(t *testing.T) {
	var logs bytes.Buffer
	server := &Server{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	recorder := httptest.NewRecorder()
	server.writeJSON(recorder, http.StatusCreated, map[string]any{"bad": make(chan int)})
	if recorder.Code != http.StatusInternalServerError || recorder.Body.String() != `{"error":"internal_error"}` {
		t.Fatalf("marshal failure = %d %q", recorder.Code, recorder.Body.String())
	}
	output := logs.String()
	for _, field := range []string{
		`"msg":"encode response failed"`,
		`"err":`,
		`"status":201`,
	} {
		if !strings.Contains(output, field) {
			t.Fatalf("missing %s in log line: %s", field, output)
		}
	}
}
