package token

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
)

func TestBearerToken(t *testing.T) {
	if got := BearerToken("Bearer abc"); got != "abc" {
		t.Fatalf("bearer = %q", got)
	}
	for _, header := range []string{"", "Bearer", "Basic abc", "Bearer   ", "bearer abc"} {
		if got := BearerToken(header); got != "" {
			t.Fatalf("BearerToken(%q) = %q, want empty", header, got)
		}
	}
}

func TestRequireAPIToken(t *testing.T) {
	requestWith := func(header string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		return r
	}
	if err := RequireAPIToken(requestWith("Bearer anything"), ""); err == nil {
		t.Fatal("unset token accepted")
	} else {
		var apiErr *apierr.Error
		if !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.Message != "api_token_not_configured" {
			t.Fatalf("unset error = %v", err)
		}
	}
	for _, header := range []string{"", "Bearer wrong", "Basic secret", "secret"} {
		err := RequireAPIToken(requestWith(header), "secret")
		var apiErr *apierr.Error
		if !errors.As(err, &apiErr) || apiErr.Status != 401 || apiErr.Message != "unauthorized" {
			t.Fatalf("header %q error = %v", header, err)
		}
	}
	if err := RequireAPIToken(requestWith("Bearer secret"), "secret"); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	if !SafeEqual("abc", "abc") || SafeEqual("abc", "abd") || SafeEqual("abc", "abcd") {
		t.Fatal("SafeEqual behavior wrong")
	}
}
