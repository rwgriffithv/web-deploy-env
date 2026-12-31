package jwt_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
)

const testKID = "test-key"

type signer struct {
	kid     string
	private ed25519.PrivateKey
}

func (s signer) Active() (string, ed25519.PrivateKey, error) {
	return s.kid, s.private, nil
}

type keySource map[string]ed25519.PublicKey

func (source keySource) PublicKey(kid string) (ed25519.PublicKey, bool) {
	key, ok := source[kid]
	return key, ok
}

func testKeys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return public, private
}

func testClaims(now time.Time) jwt.Claims {
	return jwt.Claims{
		Issuer:    "https://auth.example",
		Subject:   "user:test",
		Audience:  "media",
		ClientID:  "client",
		Purpose:   "media_read_asset",
		TokenUse:  "capability",
		JTI:       "jti",
		IssuedAt:  now.Unix(),
		NotBefore: now.Unix(),
		ExpiresAt: now.Add(5 * time.Minute).Unix(),
		Claims:    map[string]any{"asset_id": "asset"},
	}
}

func options(now time.Time) jwt.VerifyOptions {
	return jwt.VerifyOptions{
		Issuer:   "https://auth.example",
		Audience: "media",
		Purpose:  "media_read_asset",
		TokenUse: "capability",
		Typ:      "cap+jwt",
		Leeway:   30,
		Now:      now,
	}
}

func TestSignAndVerify(t *testing.T) {
	public, private := testKeys(t)
	now := time.Now()
	raw, err := jwt.Sign(signer{kid: testKID, private: private}, jwt.Header{Typ: "cap+jwt"}, testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	claims, err := jwt.Verify(keySource{testKID: public}, raw, options(now))
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.Subject != "user:test" || claims.Claims["asset_id"] != "asset" {
		t.Fatalf("claims = %+v", claims)
	}

	// Trailing issuer slashes normalize on both sides.
	values := options(now)
	values.Issuer = "https://auth.example/"
	if _, err := jwt.Verify(keySource{testKID: public}, raw, values); err != nil {
		t.Fatalf("trailing issuer slash: %v", err)
	}
}

func TestVerifyFailures(t *testing.T) {
	public, private := testKeys(t)
	otherPublic, otherPrivate := testKeys(t)
	now := time.Now()
	raw, err := jwt.Sign(signer{kid: testKID, private: private}, jwt.Header{Typ: "cap+jwt"}, testClaims(now))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(raw, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var base map[string]any
	if err := json.Unmarshal(payload, &base); err != nil {
		t.Fatal(err)
	}

	mutate := func(change func(map[string]any)) string {
		copied := map[string]any{}
		for key, value := range base {
			copied[key] = value
		}
		change(copied)
		encoded, err := json.Marshal(copied)
		if err != nil {
			t.Fatal(err)
		}
		body := parts[0] + "." + base64.RawURLEncoding.EncodeToString(encoded)
		signature := ed25519.Sign(private, []byte(body))
		return body + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
	nowUnix := now.Unix()

	cases := map[string]struct {
		token   string
		options jwt.VerifyOptions
		source  jwt.KeySource
		unknown bool
	}{
		"wrong signature": {token: raw, options: options(now), source: keySource{testKID: otherPublic}},
		"unknown kid": {
			token:   mustSign(t, signer{kid: "other", private: private}, testClaims(now)),
			options: options(now), source: keySource{testKID: public}, unknown: true,
		},
		"expired": {
			token:   mutate(func(c map[string]any) { c["exp"] = nowUnix - 60 }),
			options: options(now), source: keySource{testKID: public},
		},
		"future nbf": {
			token:   mutate(func(c map[string]any) { c["nbf"] = nowUnix + 120 }),
			options: options(now), source: keySource{testKID: public},
		},
		"future iat": {
			token:   mutate(func(c map[string]any) { c["iat"] = nowUnix + 120 }),
			options: options(now), source: keySource{testKID: public},
		},
		"exp before iat": {
			token:   mutate(func(c map[string]any) { c["exp"] = c["iat"] }),
			options: options(now), source: keySource{testKID: public},
		},
		"missing exp": {
			token:   mutate(func(c map[string]any) { delete(c, "exp") }),
			options: options(now), source: keySource{testKID: public},
		},
		"fractional iat": {
			token:   mutate(func(c map[string]any) { c["iat"] = float64(nowUnix) + 0.5 }),
			options: options(now), source: keySource{testKID: public},
		},
		"wrong issuer":   {token: raw, options: jwt.VerifyOptions{Issuer: "https://other", Now: now}, source: keySource{testKID: public}},
		"wrong audience": {token: raw, options: jwt.VerifyOptions{Audience: "other", Now: now}, source: keySource{testKID: public}},
		"wrong purpose":  {token: raw, options: jwt.VerifyOptions{Purpose: "media_upload", Now: now}, source: keySource{testKID: public}},
		"wrong typ":      {token: raw, options: jwt.VerifyOptions{Typ: "at+jwt", Now: now}, source: keySource{testKID: public}},
		"missing jti": {
			token:   mutate(func(c map[string]any) { delete(c, "jti") }),
			options: options(now), source: keySource{testKID: public},
		},
		"missing subject": {
			token:   mutate(func(c map[string]any) { delete(c, "sub") }),
			options: options(now), source: keySource{testKID: public},
		},
	}
	_ = otherPrivate
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := jwt.Verify(tc.source, tc.token, tc.options)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !errors.Is(err, jwt.ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			if tc.unknown && !errors.Is(err, jwt.ErrUnknownKID) {
				t.Fatalf("err = %v, want ErrUnknownKID", err)
			}
		})
	}
}

func mustSign(t *testing.T, value jwt.Signer, claims jwt.Claims) string {
	t.Helper()
	raw, err := jwt.Sign(value, jwt.Header{Typ: "cap+jwt"}, claims)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVerifyStructureAndHeaderAllowlist(t *testing.T) {
	public, private := testKeys(t)
	now := time.Now()
	valid := mustSign(t, signer{kid: testKID, private: private}, testClaims(now))

	header := func(value map[string]any) string {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(valid, ".")
		return base64.RawURLEncoding.EncodeToString(encoded) + "." + parts[1] + "." + parts[2]
	}
	cases := map[string]string{
		"not a token":    "nope",
		"two parts":      strings.Join(strings.Split(valid, ".")[:2], "."),
		"empty part":     "." + strings.Split(valid, ".")[1] + "." + strings.Split(valid, ".")[2],
		"none algorithm": header(map[string]any{"alg": "none", "kid": testKID, "typ": "cap+jwt"}),
		"hmac algorithm": header(map[string]any{"alg": "HS256", "kid": testKID, "typ": "cap+jwt"}),
		"bad kid":        header(map[string]any{"alg": "EdDSA", "kid": "bad kid", "typ": "cap+jwt"}),
		"jku header":     header(map[string]any{"alg": "EdDSA", "kid": testKID, "typ": "cap+jwt", "jku": "https://evil"}),
		"x5u header":     header(map[string]any{"alg": "EdDSA", "kid": testKID, "typ": "cap+jwt", "x5u": "https://evil"}),
		"jwk header":     header(map[string]any{"alg": "EdDSA", "kid": testKID, "typ": "cap+jwt", "jwk": map[string]any{}}),
		"crit header":    header(map[string]any{"alg": "EdDSA", "kid": testKID, "typ": "cap+jwt", "crit": []string{"x"}}),
		"oversized":      strings.Repeat("a", 9000),
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := jwt.Verify(keySource{testKID: public}, token, options(now)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestVerifyRejectsNonCanonicalSegments(t *testing.T) {
	public, private := testKeys(t)
	now := time.Now()
	valid := mustSign(t, signer{kid: testKID, private: private}, testClaims(now))
	parts := strings.Split(valid, ".")

	paddedJSON := func(value any) []byte {
		t.Helper()
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for len(encoded)%3 == 0 {
			encoded = append(encoded, ' ')
		}
		return encoded
	}
	nonCanonicalEncoded := func(encoded string) string {
		t.Helper()
		rem := len(encoded) % 4
		if rem != 2 && rem != 3 {
			t.Fatalf("encoded length %d has no trailing bits", len(encoded))
		}
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		index := strings.IndexByte(alphabet, encoded[len(encoded)-1])
		if index < 0 {
			t.Fatal("invalid base64url alphabet")
		}
		return encoded[:len(encoded)-1] + string(alphabet[index^1])
	}
	nonCanonical := func(value []byte) string {
		t.Helper()
		return nonCanonicalEncoded(base64.RawURLEncoding.EncodeToString(value))
	}
	signSegments := func(header, payload string) string {
		t.Helper()
		signingInput := header + "." + payload
		signature := ed25519.Sign(private, []byte(signingInput))
		return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
	headerJSON := paddedJSON(map[string]any{"alg": "EdDSA", "kid": testKID, "typ": "cap+jwt"})
	headerSegment := base64.RawURLEncoding.EncodeToString(headerJSON)
	payloadJSON := paddedJSON(testClaims(now))
	payloadSegment := base64.RawURLEncoding.EncodeToString(payloadJSON)
	nonCanonicalSignature := nonCanonicalEncoded(parts[2])

	cases := map[string]string{
		"non-canonical header trailing bits":  signSegments(nonCanonical(headerJSON), payloadSegment),
		"non-canonical payload trailing bits": signSegments(headerSegment, nonCanonical(payloadJSON)),
		"non-canonical signature trailing bits": parts[0] + "." + parts[1] + "." +
			nonCanonicalSignature,
		"newline in header":  signSegments(headerSegment[:4]+"\n"+headerSegment[4:], payloadSegment),
		"newline in payload": signSegments(headerSegment, payloadSegment[:4]+"\n"+payloadSegment[4:]),
		"newline in signature": parts[0] + "." + parts[1] + "." +
			parts[2][:4] + "\n" + parts[2][4:],
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := jwt.Verify(keySource{testKID: public}, token, options(now)); !errors.Is(err, jwt.ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestNewID(t *testing.T) {
	first := jwt.NewID()
	second := jwt.NewID()
	if len(first) != 36 || len(second) != 36 || first == second {
		t.Fatalf("ids = %q %q", first, second)
	}
}
