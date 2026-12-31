package httpauth_test

import (
	"net/http"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/httpauth"
)

func header(values ...string) http.Header {
	out := http.Header{}
	for _, value := range values {
		out.Add("Authorization", value)
	}
	return out
}

func TestParseAuthorization(t *testing.T) {
	t.Run("schemes are case-insensitive", func(t *testing.T) {
		variants := map[string][]string{
			"Bearer":     {"Bearer", "bearer", "bEaReR", "BEARER"},
			"Capability": {"Capability", "capability", "cApAbIlItY", "CAPABILITY"},
			"Upload":     {"Upload", "upload", "uPlOaD", "UPLOAD"},
		}
		for scheme, headerSchemes := range variants {
			for _, headerScheme := range headerSchemes {
				value := headerScheme + " opaque-credential_123"
				token, result := httpauth.ParseAuthorization(header(value), scheme)
				if result != httpauth.OK || token != "opaque-credential_123" {
					t.Fatalf("%q: token=%q result=%v", value, token, result)
				}
			}
		}
	})
	t.Run("OWS parsing", func(t *testing.T) {
		for _, value := range []string{
			"Bearer token",
			" \tBearer token\t ",
			"Bearer\t\ttoken",
			"\tBearer token",
		} {
			token, result := httpauth.ParseAuthorization(header(value), "Bearer")
			if result != httpauth.OK || token != "token" {
				t.Fatalf("%q: token=%q result=%v", value, token, result)
			}
		}
	})
	t.Run("no match", func(t *testing.T) {
		for _, values := range [][]string{
			nil,
			{""},
			{"Basic dXNlcjpwYXNz"},
			{"Capability token"},
		} {
			_, result := httpauth.ParseAuthorization(header(values...), "Bearer")
			if result != httpauth.NoMatch {
				t.Fatalf("%v: result=%v, want NoMatch", values, result)
			}
		}
	})
	t.Run("malformed", func(t *testing.T) {
		for _, values := range [][]string{
			{"Bearer token", "Bearer token2"},
			{"Bearer token extra"},
			{"Bearer "},
			{"Bearer"},
			{"Bearer\t"},
			{"Bearer tok en"},
			{"Bearer token\u00a0"},
			{"Bearer tok\u00a0en"},
			{"Bearer tok\x01en"},
			{"Bearer t\u00f6ken"},
			{"Bear\u00a0er token"},
			{"Bearer\x01token"},
		} {
			_, result := httpauth.ParseAuthorization(header(values...), "Bearer")
			if result != httpauth.Malformed {
				t.Fatalf("%v: result=%v, want Malformed", values, result)
			}
		}
	})
}

func TestEqualSecret(t *testing.T) {
	if !httpauth.EqualSecret("secret-value", "secret-value") {
		t.Fatal("equal secrets did not match")
	}
	if httpauth.EqualSecret("secret-value", "secret-valuE") {
		t.Fatal("different secrets matched")
	}
	if httpauth.EqualSecret("short", "longer") {
		t.Fatal("different length secrets matched")
	}
}
