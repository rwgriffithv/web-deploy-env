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
	benchRequest(b, env, "GET", "/config", nil, nil)
}

func BenchmarkLogin(b *testing.B) {
	env := newTestEnv(b)
	env.createClient(b, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(b, "bench", "password123")
	payload := []byte(`{"identifier":"bench","password":"password123","clientId":"app"}`)
	benchRequest(b, env, "POST", "/auth/api/v1/sessions", payload, nil)
}

func BenchmarkIntrospect(b *testing.B) {
	env := newTestEnv(b)
	env.createClient(b, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	verifier := env.createServiceClient(b, "verifier", true, "app")
	env.createUser(b, "bench", "password123")
	_, login := env.login(b, "bench", "password123", "app")
	sessionToken := mustString(b, login, "sessionToken")
	_, minted := env.do(b, "POST", "/auth/api/v1/sessions/current/access-tokens", map[string]any{
		"audience": "app", "scopes": []string{"profile:read"},
	}, bearer(sessionToken))
	accessToken := mustString(b, minted, "token")
	payload := []byte(`{"token":"` + accessToken + `","audience":"app"}`)
	benchRequest(b, env, "POST", "/auth/api/v1/introspect", payload, bearer(verifier))
}

func BenchmarkListEvents(b *testing.B) {
	env := newTestEnv(b)
	env.createUser(b, "bench", "password123")
	benchRequest(b, env, "GET", "/auth/api/v1/admin/events?limit=20", nil, serviceHeaders())
}
