package token

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func newRequest(authorization string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	return request
}

func TestSafeEqual(t *testing.T) {
	if !SafeEqual("abc", "abc") {
		t.Fatal("equal strings")
	}
	if SafeEqual("abc", "abd") || SafeEqual("abc", "abcd") {
		t.Fatal("unequal strings")
	}
}

func TestRequireAPIToken(t *testing.T) {
	request := newRequest("")
	if err := RequireAPIToken(request, ""); err == nil {
		t.Fatal("expected not-configured error")
	}
	request = newRequest("Bearer wrong")
	if err := RequireAPIToken(request, "right"); err == nil {
		t.Fatal("expected unauthorized")
	}
	request = newRequest("Bearer right")
	if err := RequireAPIToken(request, "right"); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
}
