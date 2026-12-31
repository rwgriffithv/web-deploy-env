package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	authjwt "github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/jwt"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/verifier"
)

func doDuplicateAuthorization(t *testing.T, env *testEnv, values ...string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, env.http.URL+"/auth/api/v1/admin/users", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values {
		req.Header.Add("Authorization", value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed
}

func TestAuthorizationCredentialMapping(t *testing.T) {
	env := newTestEnv(t)

	if status, body := env.do(t, "GET", "/auth/api/v1/admin/users", nil,
		map[string]string{"Authorization": "Bearer a b"}); status != 401 || body["error"] != "unauthorized" {
		t.Fatalf("malformed management bearer = %d %v", status, body)
	}
	if status, body := doDuplicateAuthorization(t, env, "Bearer test-api-token", "Bearer test-api-token"); status != 401 || body["error"] != "unauthorized" {
		t.Fatalf("duplicate management Authorization = %d %v", status, body)
	}
	if status, body := env.do(t, "GET", "/auth/api/v1/admin/users", nil,
		map[string]string{"Authorization": "bearer test-api-token"}); status != 200 {
		t.Fatalf("lowercase management bearer = %d %v", status, body)
	}
	if status, body := env.do(t, "POST", "/auth/api/v1/introspect", map[string]any{
		"token": "x", "audience": "app",
	}, map[string]string{"Authorization": "Bearer a b"}); status != 401 || body["error"] != "unauthorized" {
		t.Fatalf("malformed service bearer = %d %v", status, body)
	}

	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")
	status, login := env.login(t, "alice", "password123", "app")
	if status != 200 {
		t.Fatalf("login = %d %v", status, login)
	}
	sessionToken := mustString(t, login, "sessionToken")

	if status, body := env.do(t, "GET", "/auth/api/v1/sessions/current", nil,
		map[string]string{"Authorization": "Bearer a b"}); status != 401 || body["error"] != "invalid_session" {
		t.Fatalf("malformed session bearer = %d %v", status, body)
	}
	if status, body := env.do(t, "GET", "/auth/api/v1/sessions/current", nil,
		map[string]string{"Authorization": "bearer " + sessionToken}); status != 200 {
		t.Fatalf("lowercase session bearer = %d %v", status, body)
	}
	if status, body := env.do(t, "DELETE", "/auth/api/v1/sessions/current", nil,
		map[string]string{"Authorization": "Bearer a b"}); status != 200 {
		t.Fatalf("malformed logout = %d %v", status, body)
	}
	if status, body := env.do(t, "GET", "/auth/api/v1/sessions/current", nil,
		bearer(sessionToken)); status != 200 {
		t.Fatalf("malformed logout revoked session: %d %v", status, body)
	}

	status, purpose := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/raw_asset_fetch", map[string]any{
		"audience": "storage-proxy",
		"claimSchema": map[string]any{
			"properties": map[string]any{"object_key": map[string]any{"type": "string"}},
		},
	}, serviceHeaders())
	if status != 200 {
		t.Fatalf("create purpose = %d %v", status, purpose)
	}
	status, body := env.do(t, "POST", "/auth/api/v1/capabilities", map[string]any{
		"purpose": "raw_asset_fetch", "claims": map[string]any{"object_key": "a"},
	}, map[string]string{"Authorization": "Bearer a b"})
	if status != 401 || body["error"] != "unauthorized" {
		t.Fatalf("malformed capability-mint bearer = %d %v, want 401 unauthorized", status, body)
	}
}

func TestCapabilityIntrospectionRejectsInvalidIdentity(t *testing.T) {
	env := newTestEnv(t)
	verifier := env.createServiceClient(t, "verifier", true, "storage")
	status, purpose := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/raw_asset_fetch", map[string]any{
		"audience": "storage-proxy",
		"claimSchema": map[string]any{
			"properties": map[string]any{"object_key": map[string]any{"type": "string"}},
		},
	}, serviceHeaders())
	if status != 200 {
		t.Fatalf("create purpose = %d %v", status, purpose)
	}

	now := time.Now().Unix()
	base := func() authjwt.Claims {
		return authjwt.Claims{
			Issuer:    env.server.issuer(),
			Subject:   "client:ingest",
			Audience:  "storage-proxy",
			ClientID:  "ingest",
			Purpose:   "raw_asset_fetch",
			TokenUse:  "capability",
			JTI:       "jti-1",
			IssuedAt:  now - 10,
			NotBefore: now - 10,
			ExpiresAt: now + 300,
			Claims:    map[string]any{"object_key": "a"},
		}
	}
	sign := func(claims authjwt.Claims) string {
		t.Helper()
		raw, err := authjwt.Sign(env.server.keys, authjwt.Header{Typ: "cap+jwt"}, claims)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	introspect := func(raw string) bool {
		t.Helper()
		status, body := env.do(t, "POST", "/auth/api/v1/capabilities/introspect", map[string]any{
			"token": raw, "audience": "storage-proxy", "purpose": "raw_asset_fetch",
		}, bearer(verifier))
		if status != 200 {
			t.Fatalf("introspect = %d %v", status, body)
		}
		active, _ := body["active"].(bool)
		return active
	}

	if !introspect(sign(base())) {
		t.Fatal("valid service capability must introspect active")
	}

	cases := map[string]func(*authjwt.Claims){
		"user without sid":       func(c *authjwt.Claims) { c.Subject = "user:alice"; c.SessionID = "" },
		"unknown subject prefix": func(c *authjwt.Claims) { c.Subject = "bot:alice"; c.SessionID = "" },
		"client with sid": func(c *authjwt.Claims) {
			c.Subject = "client:ingest"
			c.SessionID = "sid-1"
		},
		"overlong subject": func(c *authjwt.Claims) {
			c.Subject = "client:" + strings.Repeat("a", 123)
		},
		"empty client id": func(c *authjwt.Claims) { c.ClientID = "" },
		"space client id": func(c *authjwt.Claims) { c.ClientID = "bad client" },
		"overlong client id": func(c *authjwt.Claims) {
			c.ClientID = strings.Repeat("c", 129)
		},
		"control jti": func(c *authjwt.Claims) { c.JTI = "jti\x01" },
		"space jti":   func(c *authjwt.Claims) { c.JTI = "jti bad" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			claims := base()
			mutate(&claims)
			if introspect(sign(claims)) {
				t.Fatal("invalid identity introspected active")
			}
		})
	}
}

func TestCapabilityMintParsesMalformedBearerBeforeSecretLookup(t *testing.T) {
	env := newTestEnv(t)
	status, purpose := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/raw_asset_fetch", map[string]any{
		"audience": "storage-proxy",
		"claimSchema": map[string]any{
			"properties": map[string]any{"object_key": map[string]any{"type": "string"}},
		},
	}, serviceHeaders())
	if status != 200 {
		t.Fatalf("create purpose = %d %v", status, purpose)
	}
	body, err := json.Marshal(map[string]any{
		"purpose": "raw_asset_fetch", "claims": map[string]any{"object_key": "a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, env.http.URL+"/auth/api/v1/capabilities", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer malformed token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)
	if resp.StatusCode != 401 || parsed["error"] != "unauthorized" {
		t.Fatalf("mint with malformed bearer = %d %s", resp.StatusCode, raw)
	}
}

func TestAuthMintedCapabilitiesVerifyWithSharedVerifier(t *testing.T) {
	env := newTestEnv(t)
	minter := env.createServiceClient(t, "ingest", false, "storage")
	env.createClient(t, "app", "first_party", false, []string{"app"}, map[string][]string{"app": {"profile:read"}})
	env.createUser(t, "alice", "password123")
	status, login := env.login(t, "alice", "password123", "app")
	if status != 200 {
		t.Fatalf("login = %d %v", status, login)
	}
	sessionToken := mustString(t, login, "sessionToken")

	schema := map[string]any{
		"properties": map[string]any{"object_key": map[string]any{"type": "string"}},
	}
	status, purpose := env.do(t, "PUT", "/auth/api/v1/admin/capability-purposes/raw_asset_fetch", map[string]any{
		"audience":       "storage-proxy",
		"claimSchema":    schema,
		"serviceMinters": []string{"ingest"},
		"sessionMinters": []string{"app"},
	}, serviceHeaders())
	if status != 200 {
		t.Fatalf("create purpose = %d %v", status, purpose)
	}
	mint := func(token string) string {
		t.Helper()
		status, body := env.do(t, "POST", "/auth/api/v1/capabilities", map[string]any{
			"purpose": "raw_asset_fetch", "claims": map[string]any{"object_key": "a"},
		}, bearer(token))
		if status != 201 {
			t.Fatalf("mint capability = %d %v", status, body)
		}
		return mustString(t, body, "token")
	}

	serviceToken := mint(minter)
	userToken := mint(sessionToken)

	sharedVerifier, err := verifier.New(verifier.Options{
		Contract: contract.Contract{
			Version:  1,
			Audience: "storage-proxy",
			Purposes: []contract.Purpose{{
				Name:              "raw_asset_fetch",
				Audience:          "storage-proxy",
				DefaultTTLSeconds: 300,
				MaxTTLSeconds:     600,
				ClaimSchema:       json.RawMessage(`{"properties":{"object_key":{"type":"string"}}}`),
				MaxMintsPerMinute: 60,
			}},
		},
		Audience:       "storage-proxy",
		AuthServiceURL: env.http.URL,
		JWKSURL:        env.http.URL + "/auth/api/v1/jwks.json",
		HTTPClient:     env.http.Client(),
		ClockSkew:      30 * time.Second,
		Now:            time.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	serviceClaims, err := sharedVerifier.Verify(context.Background(), serviceToken, "raw_asset_fetch")
	if err != nil {
		t.Fatalf("verify service capability: %v", err)
	}
	if serviceClaims.Subject != "client:ingest" || serviceClaims.SessionID != "" {
		t.Fatalf("service claims = %+v", serviceClaims)
	}
	userClaims, err := sharedVerifier.Verify(context.Background(), userToken, "raw_asset_fetch")
	if err != nil {
		t.Fatalf("verify user capability: %v", err)
	}
	if !strings.HasPrefix(userClaims.Subject, "user:") || userClaims.SessionID == "" {
		t.Fatalf("user claims = %+v", userClaims)
	}
}
