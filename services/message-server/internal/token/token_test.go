package token

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
)

func requestWith(values ...string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	for _, value := range values {
		r.Header.Add("Authorization", value)
	}
	return r
}

func TestRequireAPIToken(t *testing.T) {
	if err := RequireAPIToken(requestWith("Bearer anything"), ""); err == nil {
		t.Fatal("unset token accepted")
	} else {
		var apiErr *apierr.Error
		if !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.Message != "api_token_not_configured" {
			t.Fatalf("unset error = %v", err)
		}
	}
	for _, values := range [][]string{
		nil,
		{"Bearer wrong"},
		{"Basic secret"},
		{"secret"},
		{"Bearer"},
		{"Bearer secret extra"},
		{"Bearer sec\rret"},
		{"Bearer sec\xc3\xa9ret"},
		{"Bearer secret", "Bearer secret"},
	} {
		err := RequireAPIToken(requestWith(values...), "secret")
		var apiErr *apierr.Error
		if !errors.As(err, &apiErr) || apiErr.Status != 401 || apiErr.Message != "unauthorized" {
			t.Fatalf("header %q error = %v", values, err)
		}
	}
	for _, values := range [][]string{
		{"Bearer secret"},
		{"bearer secret"},
		{"Bearer  secret"},
		{"  Bearer\t secret \t"},
	} {
		if err := RequireAPIToken(requestWith(values...), "secret"); err != nil {
			t.Fatalf("valid header %q rejected: %v", values, err)
		}
	}
}
