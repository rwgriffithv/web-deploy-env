package token

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
)

func newRequest(authorization ...string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, value := range authorization {
		request.Header.Add("Authorization", value)
	}
	return request
}

func TestRequireAPIToken(t *testing.T) {
	tests := []struct {
		name          string
		configured    string
		authorization []string
		wantErr       error
	}{
		{name: "not configured", configured: "", authorization: []string{"Bearer right"}, wantErr: ErrAPITokenNotConfigured},
		{name: "missing header", configured: "right", wantErr: ErrUnauthorized},
		{name: "wrong token", configured: "right", authorization: []string{"Bearer wrong"}, wantErr: ErrUnauthorized},
		{name: "wrong scheme", configured: "right", authorization: []string{"Basic right"}, wantErr: ErrUnauthorized},
		{name: "case-insensitive scheme", configured: "right", authorization: []string{"bearer right"}},
		{name: "leading trailing OWS", configured: "right", authorization: []string{" \tBearER \t right \t"}},
		{name: "duplicate header values", configured: "right", authorization: []string{"Bearer right", "Bearer right"}, wantErr: ErrUnauthorized},
		{name: "extra token", configured: "right", authorization: []string{"Bearer right extra"}, wantErr: ErrUnauthorized},
		{name: "empty credential", configured: "right", authorization: []string{"Bearer"}, wantErr: ErrUnauthorized},
		{name: "tab separated credential before", configured: "right", authorization: []string{"Bearer\tright"}},
		{name: "internal space", configured: "r ight", authorization: []string{"Bearer r ight"}, wantErr: ErrUnauthorized},
		{name: "non-visible credential", configured: "right", authorization: []string{"Bearer right\x7f"}, wantErr: ErrUnauthorized},
		{name: "non-ascii whitespace", configured: "right", authorization: []string{"Bearer\u00a0right"}, wantErr: ErrUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := RequireAPIToken(newRequest(tc.authorization...), tc.configured)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				var apiErr *apierr.Error
				if !errors.As(err, &apiErr) {
					t.Fatalf("error %v is not an apierr", err)
				}
			}
		})
	}
}
