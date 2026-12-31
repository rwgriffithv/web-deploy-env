package jwt

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/keys"
)

func testManager(t *testing.T) *keys.Manager {
	t.Helper()
	manager, err := keys.Open(filepath.Join(t.TempDir(), "keys"))
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func testClaims(now time.Time) Claims {
	return Claims{
		Issuer:    "https://auth.test",
		Subject:   "sub-1",
		Audience:  "app",
		Scope:     "profile:read profile:write",
		ClientID:  "app",
		SessionID: "sid-1",
		TokenUse:  "access",
		JTI:       "jti-1",
		IssuedAt:  now.Unix(),
		NotBefore: now.Unix(),
		ExpiresAt: now.Unix() + 900,
	}
}

func testOptions(now time.Time) VerifyOptions {
	return VerifyOptions{
		Issuer: "https://auth.test", Audience: "app", TokenUse: "access",
		Typ: "at+jwt", Leeway: 0, Now: now,
	}
}

func TestSignAndVerify(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	raw, err := Sign(manager, Header{Typ: "at+jwt"}, testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		t.Fatalf("token parts = %d", len(parts))
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var header Header
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		t.Fatal(err)
	}
	if header.Alg != "EdDSA" || header.KID != manager.ActiveKID() || header.Typ != "at+jwt" {
		t.Fatalf("header: %+v", header)
	}

	claims, err := Verify(manager, raw, testOptions(now))
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != "sub-1" || claims.ClientID != "app" || claims.SessionID != "sid-1" ||
		claims.Scope != "profile:read profile:write" {
		t.Fatalf("claims: %+v", claims)
	}
	if claims.Claims == nil {
		t.Fatal("Claims map must be initialized")
	}
}

func TestVerifyRejectsWrongContext(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	raw, err := Sign(manager, Header{Typ: "at+jwt"}, testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		options VerifyOptions
	}{
		{"issuer", func() VerifyOptions { o := testOptions(now); o.Issuer = "https://other.test"; return o }()},
		{"audience", func() VerifyOptions { o := testOptions(now); o.Audience = "other"; return o }()},
		{"token use", func() VerifyOptions { o := testOptions(now); o.TokenUse = "capability"; return o }()},
		{"typ", func() VerifyOptions { o := testOptions(now); o.Typ = "cap+jwt"; return o }()},
		{"purpose", func() VerifyOptions { o := testOptions(now); o.Purpose = "raw_asset_fetch"; return o }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Verify(manager, raw, tc.options); !errors.Is(err, ErrInvalid) {
				t.Fatalf("verify = %v", err)
			}
		})
	}
}

func TestVerifyTimeBounds(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	raw, err := Sign(manager, Header{Typ: "at+jwt"}, testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	expiredAt := now.Add(901 * time.Second)
	if _, err := Verify(manager, raw, testOptions(expiredAt)); !errors.Is(err, ErrInvalid) {
		t.Fatal("an expired token must fail")
	}
	leeway := testOptions(expiredAt)
	leeway.Leeway = 60
	if _, err := Verify(manager, raw, leeway); err != nil {
		t.Fatalf("leeway must allow a recently expired token: %v", err)
	}

	claims := testClaims(now)
	claims.NotBefore = now.Unix() + 100
	future, err := Sign(manager, Header{Typ: "at+jwt"}, claims)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(manager, future, testOptions(now)); !errors.Is(err, ErrInvalid) {
		t.Fatal("a token that is not yet valid must fail")
	}
	futureOptions := testOptions(now)
	futureOptions.Leeway = 200
	if _, err := Verify(manager, future, futureOptions); err != nil {
		t.Fatalf("leeway must allow a just-issued token: %v", err)
	}
}

func TestVerifyRejectsMalformedAndTampered(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	raw, err := Sign(manager, Header{Typ: "at+jwt"}, testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(raw, ".")
	payload := parts[1]
	tamperedPayload := base64.RawURLEncoding.EncodeToString([]byte(
		strings.Replace(string(mustDecode(t, payload)), `"sub-1"`, `"sub-2"`, 1),
	))
	tamperedSignature := base64.RawURLEncoding.EncodeToString(make([]byte, 64))
	cases := map[string]string{
		"not a token":        "not-a-token",
		"two parts":          parts[0] + "." + parts[1],
		"empty part":         "." + parts[1] + "." + parts[2],
		"tampered payload":   parts[0] + "." + tamperedPayload + "." + parts[2],
		"tampered signature": parts[0] + "." + parts[1] + "." + tamperedSignature,
		"unknown kid":        parts[0] + "." + parts[1] + "." + parts[2],
		"none algorithm":     base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"x","typ":"at+jwt"}`)) + "." + parts[1] + "." + parts[2],
	}
	for name, candidate := range cases {
		t.Run(name, func(t *testing.T) {
			if name == "unknown kid" {
				other := testManager(t)
				if _, err := Verify(other, candidate, testOptions(now)); !errors.Is(err, ErrInvalid) {
					t.Fatalf("verify with another key set = %v", err)
				}
				return
			}
			if _, err := Verify(manager, candidate, testOptions(now)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("verify = %v", err)
			}
		})
	}
}

func mustDecode(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestVerifyWithoutTypAcceptsDefaultHeader(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	raw, err := Sign(manager, Header{}, testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	options := testOptions(now)
	options.Typ = ""
	if _, err := Verify(manager, raw, options); err != nil {
		t.Fatalf("default JWT typ: %v", err)
	}
}

func TestVerifyRequiresCoreClaims(t *testing.T) {
	manager := testManager(t)
	now := time.Unix(1_700_000_000, 0)
	cases := map[string]func(*Claims){
		"token use":  func(c *Claims) { c.TokenUse = "" },
		"jti":        func(c *Claims) { c.JTI = "" },
		"subject":    func(c *Claims) { c.Subject = "" },
		"expiration": func(c *Claims) { c.ExpiresAt = 0 },
		"issued at":  func(c *Claims) { c.IssuedAt = 0 },
		"exp before iat": func(c *Claims) {
			c.ExpiresAt = c.IssuedAt
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			claims := testClaims(now)
			mutate(&claims)
			raw, err := Sign(manager, Header{Typ: "at+jwt"}, claims)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Verify(manager, raw, testOptions(now)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("verify = %v", err)
			}
		})
	}
}

func TestNewID(t *testing.T) {
	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !pattern.MatchString(NewID()) {
		t.Fatal("NewID must produce an RFC 4122 v4 UUID")
	}
	first, second := NewID(), NewID()
	if first == second {
		t.Fatal("NewID must be random")
	}
}
