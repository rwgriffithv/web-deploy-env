// Package authcaptest builds a real speech capability verifier backed by an
// in-process auth config/JWKS server. It is test support only; production
// services never import it.
package authcaptest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authkitjwks "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwks"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
)

// Audience is the capability audience the harness verifier expects.
const Audience = "speech"

// Harness owns a verifier and the signing key its JWKS advertises.
type Harness struct {
	Verifier *authcap.Verifier
	Server   *httptest.Server
	Issuer   string

	t       testing.TB
	private ed25519.PrivateKey
	kid     string
}

type signer struct {
	kid     string
	private ed25519.PrivateKey
}

func (s signer) Active() (string, ed25519.PrivateKey, error) {
	return s.kid, s.private, nil
}

// New starts an in-process auth endpoint and returns a verifier configured to
// trust its JWKS.
func New(t testing.TB) *Harness {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := authkitjwks.Thumbprint(public)
	if err != nil {
		t.Fatal(err)
	}
	document, err := json.Marshal(map[string]any{
		"keys": []map[string]string{{
			"kty": "OKP",
			"crv": "Ed25519",
			"x":   base64.RawURLEncoding.EncodeToString(public),
			"kid": kid,
			"alg": "EdDSA",
			"use": "sig",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var issuer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + issuer + `","jwksUrl":"` + issuer + `/auth/api/v1/jwks.json"}`))
		case "/auth/api/v1/jwks.json":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "max-age=300")
			_, _ = w.Write(document)
		default:
			http.NotFound(w, r)
		}
	}))
	issuer = server.URL
	verifier, err := authcap.New(authcap.Options{
		Contract:       authcontract.ReleaseContract(),
		AuthServiceURL: server.URL,
		JWKSURL:        server.URL + "/auth/api/v1/jwks.json",
		Audience:       Audience,
		ClockSkew:      60 * time.Second,
		HTTPClient:     server.Client(),
	})
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	return &Harness{Verifier: verifier, Server: server, Issuer: issuer, t: t, private: private, kid: kid}
}

// Sign creates a valid session-minted capability with the harness key.
// Configure is optional and runs before signing, so tests can override times or
// identity fields.
func (h *Harness) Sign(purpose string, claims map[string]any, configure func(*authkitjwt.Claims)) string {
	h.t.Helper()
	now := time.Now()
	value := authkitjwt.Claims{
		Issuer:    h.Issuer,
		Subject:   "user:test",
		Audience:  Audience,
		ClientID:  "test-client",
		SessionID: "test-session",
		Purpose:   purpose,
		TokenUse:  "capability",
		JTI:       authkitjwt.NewID(),
		IssuedAt:  now.Unix(),
		NotBefore: now.Unix(),
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
		Claims:    claims,
	}
	if configure != nil {
		configure(&value)
	}
	token, err := authkitjwt.Sign(signer{kid: h.kid, private: h.private}, authkitjwt.Header{Typ: "cap+jwt"}, value)
	if err != nil {
		h.t.Fatal(err)
	}
	return token
}

// SignServiceMinted creates a capability as an auth service mint would: no
// session and a client: subject.
func (h *Harness) SignServiceMinted(purpose string, claims map[string]any) string {
	h.t.Helper()
	return h.Sign(purpose, claims, func(c *authkitjwt.Claims) {
		c.Subject = "client:service"
		c.SessionID = ""
	})
}

// SignWithHeader lets tests build non-capability or malformed JOSE headers.
func (h *Harness) SignWithHeader(header authkitjwt.Header, claims authkitjwt.Claims) string {
	h.t.Helper()
	if claims.Issuer == "" {
		claims.Issuer = h.Issuer
	}
	if claims.JTI == "" {
		claims.JTI = authkitjwt.NewID()
	}
	if claims.IssuedAt == 0 {
		now := time.Now()
		claims.IssuedAt = now.Unix()
		claims.NotBefore = claims.IssuedAt
		claims.ExpiresAt = now.Add(10 * time.Minute).Unix()
	}
	token, err := authkitjwt.Sign(signer{kid: h.kid, private: h.private}, header, claims)
	if err != nil {
		h.t.Fatal(err)
	}
	return token
}

// SignWithKey creates a token signed by an untrusted key.
func (h *Harness) SignWithKey(purpose string, claims map[string]any) string {
	h.t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.signWith(purpose, claims, h.kid, private)
}

// SignUnknownKID signs with the trusted key but an unresolvable kid, exercising
// the verifier's refresh-then-reject path.
func (h *Harness) SignUnknownKID(purpose string, claims map[string]any) string {
	h.t.Helper()
	return h.signWith(purpose, claims, "unknown-kid", h.private)
}

func (h *Harness) signWith(purpose string, claims map[string]any, kid string, private ed25519.PrivateKey) string {
	now := time.Now()
	value := authkitjwt.Claims{
		Issuer:    h.Issuer,
		Subject:   "user:test",
		Audience:  Audience,
		ClientID:  "test-client",
		SessionID: "test-session",
		Purpose:   purpose,
		TokenUse:  "capability",
		JTI:       authkitjwt.NewID(),
		IssuedAt:  now.Unix(),
		NotBefore: now.Unix(),
		ExpiresAt: now.Add(10 * time.Minute).Unix(),
		Claims:    claims,
	}
	token, err := authkitjwt.Sign(signer{kid: kid, private: private}, authkitjwt.Header{Typ: "cap+jwt"}, value)
	if err != nil {
		h.t.Fatal(err)
	}
	return token
}

// Kid returns the trusted key id.
func (h *Harness) Kid() string { return h.kid }
