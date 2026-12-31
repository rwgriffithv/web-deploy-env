package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/client"
)

func TestGetConfig(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/config" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"issuer":"https://auth.example/","jwksUrl":"https://auth.example/jwks.json"}`))
	}))
	defer server.Close()

	value, err := client.New(server.URL+"/", "").GetConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if value.Issuer != "https://auth.example" {
		t.Fatalf("issuer = %q", value.Issuer)
	}
}

func TestGetConfigRejectsBadIssuer(t *testing.T) {
	for name, issuer := range map[string]string{
		"empty":      "",
		"relative":   "/auth",
		"path":       "https://auth.example/path",
		"query":      "https://auth.example?x=1",
		"fragment":   "https://auth.example#x",
		"userinfo":   "https://user:secret@auth.example",
		"bad scheme": "ftp://auth.example",
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer})
			}))
			defer server.Close()
			if _, err := client.New(server.URL, "").GetConfig(context.Background()); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestIntrospectCapability(t *testing.T) {
	var authorization, body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/api/v1/capabilities/introspect" {
			http.NotFound(w, r)
			return
		}
		authorization = map[string]any{"header": r.Header.Get("Authorization")}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active": true, "sub": "user:test", "clientId": "client",
			"purpose": "media_upload", "audience": "media", "jti": "jti",
			"issuedAt": 1, "expiresAt": 2, "claims": map[string]any{"max_bytes": 1},
		})
	}))
	defer server.Close()

	value, err := client.New(server.URL, "service-secret").IntrospectCapability(
		context.Background(), "token-value", "media", "media_upload")
	if err != nil {
		t.Fatal(err)
	}
	if !value.Active || value.Sub != "user:test" || value.IssuedAt != 1 || value.ExpiresAt != 2 {
		t.Fatalf("introspection = %+v", value)
	}
	if authorization["header"] != "Bearer service-secret" {
		t.Fatalf("authorization = %v", authorization["header"])
	}
	if body["token"] != "token-value" || body["audience"] != "media" || body["purpose"] != "media_upload" {
		t.Fatalf("request body = %v", body)
	}
}

func TestServiceError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"denied"}`, http.StatusForbidden)
	}))
	defer server.Close()
	_, err := client.New(server.URL, "secret").IntrospectCapability(
		context.Background(), "token", "media", "media_upload")
	var serviceErr *client.ServiceError
	if !errors.As(err, &serviceErr) || serviceErr.Status != http.StatusForbidden {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(serviceErr.Body, "denied") {
		t.Fatalf("body = %q", serviceErr.Body)
	}
	if strings.Contains(err.Error(), "denied") || strings.Contains(err.Error(), "{") {
		t.Fatalf("error text leaked response body: %q", err.Error())
	}
}
