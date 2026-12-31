package verifier_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwks"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/verifier"
)

type testSigner struct {
	kid string
	key ed25519.PrivateKey
}

func (s testSigner) Active() (string, ed25519.PrivateKey, error) {
	return s.kid, s.key, nil
}

type keyPair struct {
	public  ed25519.PublicKey
	private ed25519.PrivateKey
	kid     string
}

func newKeyPair(t *testing.T) keyPair {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := jwks.Thumbprint(public)
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{public: public, private: private, kid: kid}
}

func jwksDocument(t *testing.T, pairs ...keyPair) []byte {
	t.Helper()
	keys := make([]map[string]any, 0, len(pairs))
	for _, pair := range pairs {
		keys = append(keys, map[string]any{
			"kty": "OKP", "crv": "Ed25519",
			"x":   base64.RawURLEncoding.EncodeToString(pair.public),
			"kid": pair.kid, "alg": "EdDSA", "use": "sig",
		})
	}
	raw, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func localPurpose(name, claim string) contract.Purpose {
	return contract.Purpose{
		Name:              name,
		Audience:          "media",
		DefaultTTLSeconds: 600,
		MaxTTLSeconds:     3600,
		ClaimSchema:       json.RawMessage(`{"required":["` + claim + `"],"properties":{"` + claim + `":{"type":"string"}}}`),
		MaxMintsPerMinute: 60,
	}
}

func introspectionPurpose(name string) contract.Purpose {
	purpose := localPurpose(name, "scope_claim")
	purpose.RequireIntrospection = true
	return purpose
}

func mediaContract() contract.Contract {
	return contract.Contract{
		Version:  1,
		Audience: "media",
		Purposes: []contract.Purpose{localPurpose("media_read", "asset_id"), localPurpose("media_upload", "upload_id")},
	}
}

func baseClaims(issuer, audience, purpose string, now time.Time) jwt.Claims {
	return jwt.Claims{
		Issuer:    issuer,
		Subject:   "user:alice",
		Audience:  audience,
		ClientID:  "client-1",
		SessionID: "session-1",
		Purpose:   purpose,
		TokenUse:  "capability",
		JTI:       "jti-1",
		IssuedAt:  now.Add(-10 * time.Second).Unix(),
		NotBefore: now.Add(-10 * time.Second).Unix(),
		ExpiresAt: now.Add(600 * time.Second).Unix(),
		Claims:    map[string]any{"asset_id": "asset-1"},
	}
}

func sign(t *testing.T, pair keyPair, pairKid string, claims jwt.Claims, typ string) string {
	t.Helper()
	if typ == "" {
		typ = "cap+jwt"
	}
	raw, err := jwt.Sign(testSigner{kid: pairKid, key: pair.private}, jwt.Header{Typ: typ}, claims)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type fakeAuth struct {
	server      *httptest.Server
	issuer      string
	configCount atomic.Int64
	jwksCount   atomic.Int64
	introspect  func(w http.ResponseWriter, r *http.Request)
	configFail  atomic.Bool
	jwksFail    atomic.Bool
	mu          sync.Mutex
	jwksBody    []byte
}

func newFakeAuth(t *testing.T, body []byte) *fakeAuth {
	t.Helper()
	auth := &fakeAuth{jwksBody: body}
	auth.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			auth.configCount.Add(1)
			if auth.configFail.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer":  auth.server.URL,
				"jwksUrl": auth.server.URL + "/jwks.json",
			})
		case "/jwks.json":
			auth.jwksCount.Add(1)
			if auth.jwksFail.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			auth.mu.Lock()
			raw := append([]byte(nil), auth.jwksBody...)
			auth.mu.Unlock()
			w.Header().Set("Cache-Control", "max-age=300")
			_, _ = w.Write(raw)
		case "/auth/api/v1/capabilities/introspect":
			auth.mu.Lock()
			handler := auth.introspect
			auth.mu.Unlock()
			if handler == nil {
				http.NotFound(w, r)
				return
			}
			handler(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	auth.issuer = auth.server.URL
	t.Cleanup(auth.server.Close)
	return auth
}

func (a *fakeAuth) setJWKS(body []byte) {
	a.mu.Lock()
	a.jwksBody = body
	a.mu.Unlock()
}

func (a *fakeAuth) setIntrospect(handler func(http.ResponseWriter, *http.Request)) {
	a.mu.Lock()
	a.introspect = handler
	a.mu.Unlock()
}

func newVerifier(t *testing.T, auth *fakeAuth, options verifier.Options, now time.Time) *verifier.Verifier {
	t.Helper()
	if options.Contract.Version == 0 {
		options.Contract = mediaContract()
	}
	if options.Audience == "" {
		options.Audience = "media"
	}
	if options.AuthServiceURL == "" {
		options.AuthServiceURL = auth.server.URL
	}
	if options.JWKSURL == "" {
		options.JWKSURL = auth.server.URL + "/jwks.json"
	}
	if options.HTTPClient == nil {
		options.HTTPClient = auth.server.Client()
	}
	if options.Now == nil {
		options.Now = func() time.Time { return now }
	}
	v, err := verifier.New(options)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestNewValidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	auth := newFakeAuth(t, jwksDocument(t, newKeyPair(t)))
	valid := verifier.Options{
		Contract:       mediaContract(),
		Audience:       "media",
		AuthServiceURL: auth.server.URL,
		JWKSURL:        auth.server.URL + "/jwks.json",
		HTTPClient:     auth.server.Client(),
		Now:            func() time.Time { return now },
	}
	if _, err := verifier.New(valid); err != nil {
		t.Fatalf("valid verifier: %v", err)
	}
	cases := map[string]func(*verifier.Options){
		"missing auth url": func(o *verifier.Options) { o.AuthServiceURL = "" },
		"missing jwks url": func(o *verifier.Options) { o.JWKSURL = "" },
		"missing audience": func(o *verifier.Options) { o.Audience = "" },
		"negative skew":    func(o *verifier.Options) { o.ClockSkew = -time.Second },
		"invalid contract": func(o *verifier.Options) { o.Contract.Version = 0 },
		"missing introspection secret": func(o *verifier.Options) {
			o.Contract = contract.Contract{
				Version:  1,
				Audience: "media",
				Purposes: []contract.Purpose{introspectionPurpose("media_introspect")},
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			options := valid
			change(&options)
			if _, err := verifier.New(options); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	t.Run("unused secret accepted", func(t *testing.T) {
		options := valid
		options.IntrospectionSecret = "configured-but-unused"
		if _, err := verifier.New(options); err != nil {
			t.Fatalf("unused secret rejected: %v", err)
		}
	})
	t.Run("required secret accepted", func(t *testing.T) {
		options := valid
		options.Contract = contract.Contract{
			Version:  1,
			Audience: "media",
			Purposes: []contract.Purpose{introspectionPurpose("media_introspect")},
		}
		options.IntrospectionSecret = "configured"
		if _, err := verifier.New(options); err != nil {
			t.Fatalf("required secret rejected: %v", err)
		}
	})
}

func TestVerifyLocalMatrix(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pair := newKeyPair(t)
	auth := newFakeAuth(t, jwksDocument(t, pair))
	v := newVerifier(t, auth, verifier.Options{}, now)
	validToken := sign(t, pair, pair.kid, baseClaims(auth.issuer, "media", "media_read", now), "")
	claims, err := v.Verify(context.Background(), validToken, "media_read")
	if err != nil {
		t.Fatalf("valid token: %v", err)
	}
	if claims.Subject != "user:alice" || claims.ClientID != "client-1" || claims.JTI != "jti-1" {
		t.Fatalf("claims = %+v", claims)
	}

	if _, err := v.Verify(context.Background(), "", "media_read"); err != verifier.ErrInvalid {
		t.Fatalf("empty token err = %v", err)
	}
	if _, err := v.Verify(context.Background(), strings.Repeat("a", verifier.MaxTokenBytes+1), "media_read"); err != verifier.ErrInvalid {
		t.Fatalf("oversized token err = %v", err)
	}
	if _, err := v.Verify(context.Background(), validToken); err != verifier.ErrInvalid {
		t.Fatalf("no allowed purpose err = %v", err)
	}
	if _, err := v.Verify(context.Background(), validToken, "media_upload"); err != verifier.ErrInvalid {
		t.Fatalf("disallowed purpose err = %v", err)
	}

	other := newKeyPair(t)
	wrongSignature := sign(t, other, pair.kid, baseClaims(auth.issuer, "media", "media_read", now), "")
	wrongKID := sign(t, pair, "wrong-kid", baseClaims(auth.issuer, "media", "media_read", now), "")

	mutations := map[string]func(*jwt.Claims){
		"wrong signature": func(*jwt.Claims) {},
		"wrong issuer":    func(c *jwt.Claims) { c.Issuer = "https://wrong.example" },
		"wrong audience":  func(c *jwt.Claims) { c.Audience = "other" },
		"wrong purpose":   func(c *jwt.Claims) { c.Purpose = "other_purpose" },
		"wrong token use": func(c *jwt.Claims) { c.TokenUse = "access" },
		"expired":         func(c *jwt.Claims) { c.ExpiresAt = now.Add(-time.Hour).Unix() },
		"future nbf":      func(c *jwt.Claims) { c.NotBefore = now.Add(time.Hour).Unix() },
		"future iat":      func(c *jwt.Claims) { c.IssuedAt = now.Add(time.Hour).Unix() },
		"bad schema": func(c *jwt.Claims) {
			c.Claims = map[string]any{"asset_id": float64(1)}
		},
		"unknown claim": func(c *jwt.Claims) {
			c.Claims["extra"] = "x"
		},
		"user without sid": func(c *jwt.Claims) { c.SessionID = "" },
		"client with sid": func(c *jwt.Claims) {
			c.Subject = "client:svc"
			c.SessionID = "sid"
		},
		"unknown subject prefix": func(c *jwt.Claims) { c.Subject = "bot:alice" },
		"empty client id":        func(c *jwt.Claims) { c.ClientID = "" },
		"space client id":        func(c *jwt.Claims) { c.ClientID = "bad client" },
		"empty jti":              func(c *jwt.Claims) { c.JTI = "" },
		"control jti":            func(c *jwt.Claims) { c.JTI = "bad\x01jti" },
		"overlong subject": func(c *jwt.Claims) {
			c.Subject = "user:" + strings.Repeat("a", 124)
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			claims := baseClaims(auth.issuer, "media", "media_read", now)
			mutate(&claims)
			token := wrongSignature
			if name != "wrong signature" {
				token = sign(t, pair, pair.kid, claims, "")
			}
			if _, err := v.Verify(context.Background(), token, "media_read"); err != verifier.ErrInvalid {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
	t.Run("wrong typ", func(t *testing.T) {
		token := sign(t, pair, pair.kid, baseClaims(auth.issuer, "media", "media_read", now), "JWT")
		if _, err := v.Verify(context.Background(), token, "media_read"); err != verifier.ErrInvalid {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
	})
	t.Run("unknown kid", func(t *testing.T) {
		if _, err := v.Verify(context.Background(), wrongKID, "media_read"); err != verifier.ErrInvalid {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
	})
}

func TestVerifyUnknownKIDRefreshAndClassification(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	currentTime := now
	var clockMu sync.Mutex
	nowFunc := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	oldPair := newKeyPair(t)
	newPair := newKeyPair(t)
	auth := newFakeAuth(t, jwksDocument(t, oldPair))
	v := newVerifier(t, auth, verifier.Options{ClockSkew: 0, Now: nowFunc}, now)

	// Force the first successful JWKS fetch at a known cache state.
	oldToken := sign(t, oldPair, oldPair.kid, baseClaims(auth.issuer, "media", "media_read", now), "")
	if _, err := v.Verify(context.Background(), oldToken, "media_read"); err != nil {
		t.Fatal(err)
	}
	if auth.jwksCount.Load() != 1 {
		t.Fatalf("initial jwks fetches = %d", auth.jwksCount.Load())
	}

	// Advance beyond the successful-refresh cooldown while the cache is fresh.
	clockMu.Lock()
	currentTime = now.Add(31 * time.Second)
	clockMu.Unlock()
	auth.setJWKS(jwksDocument(t, oldPair, newPair))
	newToken := sign(t, newPair, newPair.kid, baseClaims(auth.issuer, "media", "media_read", now), "")
	if _, err := v.Verify(context.Background(), newToken, "media_read"); err != nil {
		t.Fatalf("rotated token: %v", err)
	}
	if auth.jwksCount.Load() != 2 {
		t.Fatalf("rotated jwks fetches = %d", auth.jwksCount.Load())
	}

	// A still-unknown kid inside the fresh-success cooldown stays invalid and
	// performs no fetch.
	_, err := v.Verify(context.Background(), sign(t, newKeyPair(t), "still-missing", baseClaims(auth.issuer, "media", "media_read", now), ""), "media_read")
	if err != verifier.ErrInvalid {
		t.Fatalf("fresh cooldown err = %v, want ErrInvalid", err)
	}
	if auth.jwksCount.Load() != 2 {
		t.Fatalf("fresh cooldown fetched: %d", auth.jwksCount.Load())
	}
}

func TestVerifyUnknownKIDFailureIsUnavailable(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	currentTime := now
	var clockMu sync.Mutex
	nowFunc := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	oldPair := newKeyPair(t)
	newPair := newKeyPair(t)
	auth := newFakeAuth(t, jwksDocument(t, oldPair))
	v := newVerifier(t, auth, verifier.Options{Now: nowFunc}, now)
	oldToken := sign(t, oldPair, oldPair.kid, baseClaims(auth.issuer, "media", "media_read", now), "")
	if _, err := v.Verify(context.Background(), oldToken, "media_read"); err != nil {
		t.Fatal(err)
	}
	// Advance beyond the successful-refresh cooldown, then fail the forced
	// refresh for a rotated unknown kid.
	clockMu.Lock()
	currentTime = now.Add(31 * time.Second)
	clockMu.Unlock()
	auth.jwksFail.Store(true)
	token := sign(t, newPair, newPair.kid, baseClaims(auth.issuer, "media", "media_read", now), "")
	for i := 0; i < 2; i++ {
		if _, err := v.Verify(context.Background(), token, "media_read"); err != verifier.ErrUnavailable {
			t.Fatalf("attempt %d err = %v, want ErrUnavailable", i, err)
		}
	}
	if auth.jwksCount.Load() != 2 {
		t.Fatalf("failure cooldown fetched extra: %d", auth.jwksCount.Load())
	}
}

func TestVerifyExplicitAudience(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pair := newKeyPair(t)
	auth := newFakeAuth(t, jwksDocument(t, pair))
	v := newVerifier(t, auth, verifier.Options{Audience: "custom-speech"}, now)
	claims := baseClaims(auth.issuer, "custom-speech", "media_read", now)
	if _, err := v.Verify(context.Background(), sign(t, pair, pair.kid, claims, ""), "media_read"); err != nil {
		t.Fatalf("custom audience token: %v", err)
	}
	claims.Audience = "media"
	if _, err := v.Verify(context.Background(), sign(t, pair, pair.kid, claims, ""), "media_read"); err != verifier.ErrInvalid {
		t.Fatalf("contract audience should not be substituted: err = %v", err)
	}
}

func TestVerifyIntrospection(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	auth := newFakeAuth(t, jwksDocument(t, newKeyPair(t)))
	contract := contract.Contract{
		Version:  1,
		Audience: "media",
		Purposes: []contract.Purpose{introspectionPurpose("media_introspect")},
	}
	token := sign(t, newKeyPair(t), "untrusted-local-key", baseClaims(auth.issuer, "media", "media_introspect", now), "")
	var requestAuthorization string
	var requestBody map[string]any
	auth.setIntrospect(func(w http.ResponseWriter, r *http.Request) {
		requestAuthorization = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&requestBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active": true, "sub": "user:alice", "clientId": "client-1",
			"purpose": "media_introspect", "audience": "media", "jti": "jti-1",
			"sessionId": "session-1", "issuedAt": now.Unix() - 10, "expiresAt": now.Unix() + 600,
			"claims": map[string]any{"scope_claim": "ok"},
		})
	})
	v := newVerifier(t, auth, verifier.Options{
		Contract:            contract,
		IntrospectionSecret: "service-secret",
	}, now)
	claims, err := v.Verify(context.Background(), token, "media_introspect")
	if err != nil {
		t.Fatalf("introspection valid: %v", err)
	}
	if claims.Subject != "user:alice" || claims.ClientID != "client-1" || claims.SessionID != "session-1" {
		t.Fatalf("claims = %+v", claims)
	}
	if requestAuthorization != "Bearer service-secret" {
		t.Fatalf("authorization = %q", requestAuthorization)
	}
	if requestBody["token"] != token || requestBody["audience"] != "media" || requestBody["purpose"] != "media_introspect" {
		t.Fatalf("request body = %v", requestBody)
	}

	response := func(w http.ResponseWriter, payload map[string]any) {
		_ = json.NewEncoder(w).Encode(payload)
	}
	base := map[string]any{
		"active": true, "sub": "user:alice", "clientId": "client-1",
		"purpose": "media_introspect", "audience": "media", "jti": "jti-1",
		"sessionId": "session-1", "issuedAt": now.Unix() - 10, "expiresAt": now.Unix() + 600,
		"claims": map[string]any{"scope_claim": "ok"},
	}
	mutate := func(change func(map[string]any)) map[string]any {
		out := map[string]any{}
		for key, value := range base {
			out[key] = value
		}
		change(out)
		return out
	}
	cases := []struct {
		name string
		err  error
		set  func(http.ResponseWriter, *http.Request)
	}{
		{
			name: "inactive",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, map[string]any{"active": false})
			},
		},
		{
			name: "unauthorized",
			err:  verifier.ErrUnavailable,
			set: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "denied-body", http.StatusUnauthorized)
			},
		},
		{
			name: "rate limited",
			err:  verifier.ErrUnavailable,
			set: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "slow-down-body", http.StatusTooManyRequests)
			},
		},
		{
			name: "server error",
			err:  verifier.ErrUnavailable,
			set: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "server-body", http.StatusInternalServerError)
			},
		},
		{
			name: "malformed json",
			err:  verifier.ErrUnavailable,
			set: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"active":`))
			},
		},
		{
			name: "timeout",
			err:  verifier.ErrUnavailable,
			set: func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(100 * time.Millisecond):
				case <-r.Context().Done():
				}
			},
		},
		{
			name: "wrong purpose",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) { m["purpose"] = "other" }))
			},
		},
		{
			name: "wrong audience",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) { m["audience"] = "other" }))
			},
		},
		{
			name: "expired",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) {
					m["issuedAt"] = now.Unix() - 100
					m["expiresAt"] = now.Unix() - 10
				}))
			},
		},
		{
			name: "future issued",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) { m["issuedAt"] = now.Unix() + 10 }))
			},
		},
		{
			name: "bad interval",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) {
					m["issuedAt"] = now.Unix() + 1
					m["expiresAt"] = now.Unix() + 1
				}))
			},
		},
		{
			name: "pair mismatch",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) { m["sessionId"] = "" }))
			},
		},
		{
			name: "missing jti",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) { m["jti"] = "" }))
			},
		},
		{
			name: "bad schema",
			err:  verifier.ErrInvalid,
			set: func(w http.ResponseWriter, r *http.Request) {
				response(w, mutate(func(m map[string]any) { m["claims"] = map[string]any{} }))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth.setIntrospect(tc.set)
			client := auth.server.Client()
			if tc.name == "timeout" {
				client = &http.Client{Timeout: 20 * time.Millisecond}
			}
			verifyOptions := verifier.Options{
				Contract:            contract,
				IntrospectionSecret: "service-secret",
				HTTPClient:          client,
				Now:                 func() time.Time { return now },
			}
			v := newVerifier(t, auth, verifyOptions, now)
			_, err := v.Verify(context.Background(), token, "media_introspect")
			if err != tc.err {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
		})
	}
}

func TestVerifyIssuerCanceledWaiter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pair := newKeyPair(t)
	jwksRaw := jwksDocument(t, pair)
	started := make(chan struct{})
	release := make(chan struct{})
	var configCalls atomic.Int64
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			if configCalls.Add(1) == 1 {
				close(started)
				<-release
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": server.URL, "jwksUrl": server.URL + "/jwks.json",
			})
		case "/jwks.json":
			w.Header().Set("Cache-Control", "max-age=300")
			_, _ = w.Write(jwksRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	v, err := verifier.New(verifier.Options{
		Contract:       mediaContract(),
		Audience:       "media",
		AuthServiceURL: server.URL,
		JWKSURL:        server.URL + "/jwks.json",
		HTTPClient:     server.Client(),
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	token := sign(t, pair, pair.kid, baseClaims(server.URL, "media", "media_read", now), "")
	first := make(chan error, 1)
	go func() {
		_, err := v.Verify(context.Background(), token, "media_read")
		first <- err
	}()
	<-started
	waitCtx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() {
		_, err := v.Verify(waitCtx, token, "media_read")
		waiter <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first Verify: %v", err)
	}
	if err := <-waiter; err != verifier.ErrUnavailable {
		t.Fatalf("canceled waiter err = %v, want ErrUnavailable", err)
	}
	if configCalls.Load() != 1 {
		t.Fatalf("config calls = %d, want 1", configCalls.Load())
	}
	if _, err := v.Verify(context.Background(), token, "media_read"); err != nil {
		t.Fatalf("later Verify: %v", err)
	}
	if configCalls.Load() != 1 {
		t.Fatalf("later Verify refetched config: %d", configCalls.Load())
	}
}

func TestVerifyIssuerCacheAndRetry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	currentTime := now
	var clockMu sync.Mutex
	nowFunc := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	pair := newKeyPair(t)
	auth := newFakeAuth(t, jwksDocument(t, pair))
	auth.configFail.Store(true)
	v := newVerifier(t, auth, verifier.Options{
		Now: nowFunc,
	}, now)
	token := sign(t, pair, pair.kid, baseClaims(auth.issuer, "media", "media_read", now), "")
	if _, err := v.Verify(context.Background(), token, "media_read"); err != verifier.ErrUnavailable {
		t.Fatalf("config failure err = %v", err)
	}
	if auth.configCount.Load() != 1 {
		t.Fatalf("config fetches = %d", auth.configCount.Load())
	}
	if _, err := v.Verify(context.Background(), token, "media_read"); err != verifier.ErrUnavailable {
		t.Fatalf("retry-delay err = %v", err)
	}
	if auth.configCount.Load() != 1 {
		t.Fatalf("retry delay refetched config: %d", auth.configCount.Load())
	}
	clockMu.Lock()
	currentTime = now.Add(6 * time.Second)
	clockMu.Unlock()
	auth.configFail.Store(false)
	if _, err := v.Verify(context.Background(), token, "media_read"); err != nil {
		t.Fatalf("recovered verify: %v", err)
	}
	if auth.configCount.Load() != 2 {
		t.Fatalf("config fetches after recovery = %d", auth.configCount.Load())
	}

	t.Run("concurrent first call fetches once", func(t *testing.T) {
		auth2 := newFakeAuth(t, jwksDocument(t, pair))
		v2 := newVerifier(t, auth2, verifier.Options{Now: func() time.Time { return now }}, now)
		token2 := sign(t, pair, pair.kid, baseClaims(auth2.issuer, "media", "media_read", now), "")
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := v2.Verify(context.Background(), token2, "media_read")
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent verify: %v", err)
			}
		}
		if auth2.configCount.Load() != 1 || auth2.jwksCount.Load() != 1 {
			t.Fatalf("config=%d jwks=%d, want 1/1", auth2.configCount.Load(), auth2.jwksCount.Load())
		}
	})
}

func TestVerifyIssuerSlowFailureAnchorsRetryAtCompletion(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	currentTime := now
	nowFunc := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	setTime := func(value time.Time) {
		clockMu.Lock()
		currentTime = value
		clockMu.Unlock()
	}
	pair := newKeyPair(t)
	jwksRaw := jwksDocument(t, pair)
	started := make(chan struct{})
	release := make(chan struct{})
	var configCalls atomic.Int64
	var configFail atomic.Bool
	configFail.Store(true)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/config":
			if configCalls.Add(1) == 1 {
				close(started)
				<-release
			}
			if configFail.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": server.URL, "jwksUrl": server.URL + "/jwks.json",
			})
		case "/jwks.json":
			w.Header().Set("Cache-Control", "max-age=300")
			_, _ = w.Write(jwksRaw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	v, err := verifier.New(verifier.Options{
		Contract:         mediaContract(),
		Audience:         "media",
		AuthServiceURL:   server.URL,
		JWKSURL:          server.URL + "/jwks.json",
		HTTPClient:       server.Client(),
		Now:              nowFunc,
		IssuerRetryDelay: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	token := sign(t, pair, pair.kid, baseClaims(server.URL, "media", "media_read", now), "")
	first := make(chan error, 1)
	go func() {
		_, err := v.Verify(context.Background(), token, "media_read")
		first <- err
	}()
	<-started
	setTime(now.Add(6 * time.Second))
	close(release)
	if err := <-first; err != verifier.ErrUnavailable {
		t.Fatalf("first Verify err = %v, want ErrUnavailable", err)
	}
	if _, err := v.Verify(context.Background(), token, "media_read"); err != verifier.ErrUnavailable {
		t.Fatalf("cooldown Verify err = %v, want ErrUnavailable", err)
	}
	if configCalls.Load() != 1 {
		t.Fatalf("config fetches during cooldown = %d, want 1", configCalls.Load())
	}
	configFail.Store(false)
	setTime(now.Add(11 * time.Second))
	if _, err := v.Verify(context.Background(), token, "media_read"); err != nil {
		t.Fatalf("after cooldown Verify: %v", err)
	}
	if configCalls.Load() != 2 {
		t.Fatalf("config fetches after cooldown = %d, want 2", configCalls.Load())
	}
}
