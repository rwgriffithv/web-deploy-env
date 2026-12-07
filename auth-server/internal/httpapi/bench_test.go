package httpapi

import (
	"bytes"
	"net/http/httptest"
	"testing"
)

// benchRequest drives the handler in-process (no loopback client noise) so
// CPU and allocation profiles reflect the service itself.
func benchRequest(b *testing.B, env *testEnv, method, path string, body []byte, headers map[string]string) {
	b.Helper()
	handler := env.server.Handler()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code >= 500 {
			b.Fatalf("%s %s returned %d: %s", method, path, recorder.Code, recorder.Body.String())
		}
	}
}

func BenchmarkConfig(b *testing.B) {
	env := newTestEnv(b)
	benchRequest(b, env, "GET", "/auth/api/v1/config", nil, nil)
}

func BenchmarkLogin(b *testing.B) {
	env := newTestEnv(b)
	env.createUser(b, "bench", "password123")
	payload := []byte(`{"identifier":"bench","password":"password123"}`)
	benchRequest(b, env, "POST", "/auth/api/v1/login", payload, nil)
}

func BenchmarkIntrospect(b *testing.B) {
	env := newTestEnv(b)
	env.createUser(b, "bench", "password123")
	_, body := env.login(b, "bench", "password123")
	access, _ := body["accessToken"].(string)
	payload := []byte(`{"accessToken":"` + access + `"}`)
	benchRequest(b, env, "POST", "/auth/api/v1/introspect", payload, serviceHeaders())
}

func BenchmarkListEvents(b *testing.B) {
	env := newTestEnv(b)
	env.createUser(b, "bench", "password123")
	benchRequest(b, env, "GET", "/auth/api/v1/events?limit=20", nil, serviceHeaders())
}
