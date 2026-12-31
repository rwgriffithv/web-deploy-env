package authcap_test

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcaptest"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
)

func TestVerifyStream(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()

	stt := h.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": float64(600)}, nil)
	grant, err := h.Verifier.VerifyStream(ctx, stt)
	if err != nil {
		t.Fatal(err)
	}
	if grant.Purpose != authcontract.PurposeSTT || grant.MaxSessionSeconds != 600 ||
		grant.PhraseProfile != "" || !grant.SessionMinted() {
		t.Fatalf("stt grant = %+v", grant)
	}
	if grant.ExpiresAt-grant.IssuedAt != 600 {
		t.Fatalf("lifetime = %d", grant.ExpiresAt-grant.IssuedAt)
	}

	interrupt := h.Sign(authcontract.PurposeInterrupt, map[string]any{
		"phrase_profile": "interrupt", "max_session_seconds": float64(300),
	}, nil)
	grant, err = h.Verifier.VerifyStream(ctx, interrupt)
	if err != nil {
		t.Fatal(err)
	}
	if grant.Purpose != authcontract.PurposeInterrupt || grant.MaxSessionSeconds != 300 ||
		grant.PhraseProfile != "interrupt" || grant.JTI == "" || grant.Subject != "user:test" ||
		grant.ClientID != "test-client" || grant.SessionID != "test-session" {
		t.Fatalf("interrupt grant = %+v", grant)
	}

	phrases := h.Sign(authcontract.PurposePhrases, map[string]any{
		"phrase_profile": "commands", "max_session_seconds": float64(300),
	}, nil)
	grant, err = h.Verifier.VerifyStream(ctx, phrases)
	if err != nil {
		t.Fatal(err)
	}
	if grant.Purpose != authcontract.PurposePhrases || grant.MaxSessionSeconds != 300 ||
		grant.PhraseProfile != "commands" || grant.JTI == "" || grant.Subject != "user:test" ||
		grant.ClientID != "test-client" || grant.SessionID != "test-session" {
		t.Fatalf("phrases grant = %+v", grant)
	}

	for name, claims := range map[string]map[string]any{
		"missing-profile": {"max_session_seconds": float64(600)},
		"empty-profile":   {"phrase_profile": "", "max_session_seconds": float64(600)},
		"non-string":      {"phrase_profile": float64(1), "max_session_seconds": float64(600)},
	} {
		t.Run(name, func(t *testing.T) {
			token := h.Sign(authcontract.PurposePhrases, claims, nil)
			if _, err := h.Verifier.VerifyStream(ctx, token); err != authcap.ErrInvalid {
				t.Fatalf("VerifyStream() error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestVerifySynthesis(t *testing.T) {
	h := authcaptest.New(t)
	token := h.Sign(authcontract.PurposeTTS, map[string]any{
		"max_chars": float64(1000), "max_requests": float64(100),
	}, nil)
	grant, err := h.Verifier.VerifySynthesis(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	if grant.MaxChars != 1000 || grant.MaxRequests != 100 || !grant.SessionMinted() {
		t.Fatalf("tts grant = %+v", grant)
	}
}

func TestSessionMintedDistinguishesMintPrincipal(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()
	claims := map[string]any{"max_session_seconds": float64(600)}

	session := h.Sign(authcontract.PurposeSTT, claims, nil)
	grant, err := h.Verifier.VerifyStream(ctx, session)
	if err != nil || !grant.SessionMinted() {
		t.Fatalf("session token = %+v, %v", grant, err)
	}

	service := h.SignServiceMinted(authcontract.PurposeSTT, claims)
	grant, err = h.Verifier.VerifyStream(ctx, service)
	if err != nil {
		t.Fatal(err)
	}
	if grant.SessionMinted() {
		t.Fatal("service-minted token reported as session-minted")
	}
	if grant.Subject != "client:service" || grant.SessionID != "" {
		t.Fatalf("service grant = %+v", grant)
	}

	// The mint-principal invariant is enforced: a user: subject without a
	// session and a client: subject with a session are both rejected.
	for name, token := range map[string]string{
		"user-without-session": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.SessionID = ""
		}),
		"client-with-session": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.Subject = "client:service"
		}),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := h.Verifier.VerifyStream(ctx, token); err != authcap.ErrInvalid {
				t.Fatalf("err = %v, want invalid", err)
			}
		})
	}
}

func TestVerifyRejectsWrongPurpose(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()

	tts := h.Sign(authcontract.PurposeTTS, map[string]any{"max_chars": float64(1), "max_requests": float64(1)}, nil)
	if _, err := h.Verifier.VerifyStream(ctx, tts); err != authcap.ErrInvalid {
		t.Fatalf("tts as stream = %v", err)
	}
	stt := h.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": float64(60)}, nil)
	if _, err := h.Verifier.VerifySynthesis(ctx, stt); err != authcap.ErrInvalid {
		t.Fatalf("stt as synthesis = %v", err)
	}
	unknown := h.Sign("speech_unknown", map[string]any{"max_session_seconds": float64(60)}, nil)
	if _, err := h.Verifier.VerifyStream(ctx, unknown); err != authcap.ErrInvalid {
		t.Fatalf("unknown purpose = %v", err)
	}
}

func TestVerifyRejectsJOSEAndTimingFailures(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()
	claims := map[string]any{"max_session_seconds": float64(600)}

	cases := map[string]string{
		"wrong signature": h.SignWithKey(authcontract.PurposeSTT, claims),
		"unknown kid":     h.SignUnknownKID(authcontract.PurposeSTT, claims),
		"wrong issuer": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.Issuer = "https://wrong.invalid"
		}),
		"wrong audience": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.Audience = "other"
		}),
		"wrong token use": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.TokenUse = "access"
		}),
		"expired": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			now := time.Now()
			c.IssuedAt = now.Add(-2 * time.Minute).Unix()
			c.NotBefore = c.IssuedAt
			c.ExpiresAt = now.Add(-time.Minute).Unix()
		}),
		"future nbf": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.NotBefore = time.Now().Add(2 * time.Minute).Unix()
		}),
		"exp before iat": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.ExpiresAt = c.IssuedAt
		}),
		"missing subject": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.Subject = ""
		}),
		"missing client": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.ClientID = ""
		}),
		"missing jti": h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
			c.JTI = ""
		}),
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := h.Verifier.VerifyStream(ctx, token); err != authcap.ErrInvalid {
				t.Fatalf("err = %v, want invalid", err)
			}
		})
	}

	// An access token is not a capability even with a valid signature.
	access := h.SignWithHeader(authkitjwt.Header{Typ: "at+jwt"}, authkitjwt.Claims{
		Subject: "user:test", Audience: authcaptest.Audience, ClientID: "test-client",
		SessionID: "test-session", TokenUse: "access",
	})
	if _, err := h.Verifier.VerifyStream(ctx, access); err != authcap.ErrInvalid {
		t.Fatalf("access token = %v", err)
	}
}

func TestVerifyRejectsBadClaims(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()
	cases := []struct {
		name      string
		token     string
		synthesis bool
	}{
		{name: "stt missing max session", token: h.Sign(authcontract.PurposeSTT, nil, nil)},
		{name: "stt max session low", token: h.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": float64(59)}, nil)},
		{name: "stt max session high", token: h.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": float64(3601)}, nil)},
		{name: "stt unknown claim", token: h.Sign(authcontract.PurposeSTT, map[string]any{"max_session_seconds": float64(600), "extra": true}, nil)},
		{name: "interrupt missing profile", token: h.Sign(authcontract.PurposeInterrupt, map[string]any{"max_session_seconds": float64(600)}, nil)},
		{name: "interrupt bad profile", token: h.Sign(authcontract.PurposeInterrupt, map[string]any{"phrase_profile": "Interrupt", "max_session_seconds": float64(600)}, nil)},
		{name: "tts missing chars", token: h.Sign(authcontract.PurposeTTS, map[string]any{"max_requests": float64(1)}, nil), synthesis: true},
		{name: "tts missing requests", token: h.Sign(authcontract.PurposeTTS, map[string]any{"max_chars": float64(1)}, nil), synthesis: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.synthesis {
				_, err = h.Verifier.VerifySynthesis(ctx, tc.token)
			} else {
				_, err = h.Verifier.VerifyStream(ctx, tc.token)
			}
			if err != authcap.ErrInvalid {
				t.Fatalf("err = %v, want invalid", err)
			}
		})
	}
}

func TestVerifyAuthUnavailable(t *testing.T) {
	verifier, err := authcap.New(authcap.Options{
		Contract:       authcontract.ReleaseContract(),
		AuthServiceURL: "http://127.0.0.1:1",
		JWKSURL:        "http://127.0.0.1:1/jwks.json",
		Audience:       authcaptest.Audience,
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"purpose":"speech_stt"}`))
	token := "e30." + payload + ".c2ln"
	if _, err := verifier.VerifyStream(context.Background(), token); err != authcap.ErrUnavailable {
		t.Fatalf("err = %v, want unavailable", err)
	}
}

func TestRecognitionContractVerifierRejectsSynthesis(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()
	verifier, err := authcap.New(authcap.Options{
		Contract:       authcontract.RecognitionContract(),
		AuthServiceURL: h.Server.URL,
		JWKSURL:        h.Server.URL + "/auth/api/v1/jwks.json",
		Audience:       authcontract.Audience,
		HTTPClient:     h.Server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		purpose string
		claims  map[string]any
	}{
		{authcontract.PurposeSTT, map[string]any{"max_session_seconds": float64(600)}},
		{authcontract.PurposeInterrupt, map[string]any{"phrase_profile": "interrupt", "max_session_seconds": float64(600)}},
		{authcontract.PurposePhrases, map[string]any{"phrase_profile": "commands", "max_session_seconds": float64(600)}},
	} {
		token := h.Sign(tc.purpose, tc.claims, nil)
		if _, err := verifier.VerifyStream(ctx, token); err != nil {
			t.Fatalf("recognition purpose %s rejected: %v", tc.purpose, err)
		}
	}
	tts := h.Sign(authcontract.PurposeTTS, map[string]any{"max_chars": float64(100), "max_requests": float64(1)}, nil)
	if _, err := verifier.VerifySynthesis(ctx, tts); err != authcap.ErrInvalid {
		t.Fatalf("recognition-only verifier accepted speech_tts: %v", err)
	}
	if _, err := verifier.VerifyStream(ctx, tts); err != authcap.ErrInvalid {
		t.Fatalf("recognition-only verifier accepted speech_tts as stream: %v", err)
	}
}

func TestVerifierUsesExplicitAudience(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()
	verifier, err := authcap.New(authcap.Options{
		Contract:       authcontract.ReleaseContract(),
		AuthServiceURL: h.Server.URL,
		JWKSURL:        h.Server.URL + "/auth/api/v1/jwks.json",
		Audience:       "speech-custom",
		HTTPClient:     h.Server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"max_session_seconds": float64(600)}
	custom := h.Sign(authcontract.PurposeSTT, claims, func(c *authkitjwt.Claims) {
		c.Audience = "speech-custom"
	})
	if _, err := verifier.VerifyStream(ctx, custom); err != nil {
		t.Fatalf("custom-audience token rejected: %v", err)
	}
	defaultAudience := h.Sign(authcontract.PurposeSTT, claims, nil)
	if _, err := verifier.VerifyStream(ctx, defaultAudience); err != authcap.ErrInvalid {
		t.Fatalf("wrong-audience token error = %v, want invalid", err)
	}
}

func TestNewRequiresExposedContract(t *testing.T) {
	if _, err := authcap.New(authcap.Options{
		AuthServiceURL: "http://127.0.0.1:1",
		JWKSURL:        "http://127.0.0.1:1/jwks.json",
		Audience:       authcontract.Audience,
	}); err == nil {
		t.Fatal("verifier constructed without a contract")
	}
}
