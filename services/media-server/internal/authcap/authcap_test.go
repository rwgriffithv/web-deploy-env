package authcap_test

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcaptest"
)

func TestVerifyReadScopes(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()

	asset := h.Sign("media_read_asset", map[string]any{"asset_id": strings.Repeat("a", 64)}, nil)
	grant, err := h.Verifier.VerifyRead(ctx, asset)
	if err != nil {
		t.Fatalf("asset: %v", err)
	}
	if grant.AssetID != strings.Repeat("a", 64) || grant.Purpose != "media_read_asset" {
		t.Fatalf("asset grant = %+v", grant)
	}

	reference := h.Sign("media_read_reference", map[string]any{
		"namespace": "app", "key": "background", "file": "original.png",
	}, nil)
	grant, err = h.Verifier.VerifyRead(ctx, reference)
	if err != nil {
		t.Fatalf("reference: %v", err)
	}
	if grant.Reference == nil || grant.Reference.Namespace != "app" ||
		grant.Reference.Key != "background" || grant.File != "original.png" {
		t.Fatalf("reference grant = %+v", grant)
	}

	namespace := h.Sign("media_read_namespace", map[string]any{
		"namespace": "app", "prefix": "library:",
	}, nil)
	grant, err = h.Verifier.VerifyRead(ctx, namespace)
	if err != nil {
		t.Fatalf("namespace: %v", err)
	}
	if grant.Namespace != "app" || grant.Prefix != "library:" {
		t.Fatalf("namespace grant = %+v", grant)
	}
}

func TestVerifyUpload(t *testing.T) {
	h := authcaptest.New(t)
	token := h.Sign("media_upload", map[string]any{
		"max_bytes": float64(1048576), "visibility": "private", "kind": "image",
	}, nil)
	grant, err := h.Verifier.VerifyUpload(context.Background(), token)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if grant.MaxBytes != 1048576 || grant.Visibility != "private" || grant.Kind != "image" {
		t.Fatalf("upload grant = %+v", grant)
	}
	if grant.LifetimeSeconds() != 600 {
		t.Fatalf("lifetime = %d", grant.LifetimeSeconds())
	}
}

func TestVerifyRejectsWrongPurposeAndClaims(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()

	upload := h.Sign("media_upload", map[string]any{
		"max_bytes": float64(1), "visibility": "public",
	}, nil)
	if _, err := h.Verifier.VerifyRead(ctx, upload); err != authcap.ErrInvalid {
		t.Fatalf("upload as read = %v", err)
	}

	cases := []struct {
		name   string
		token  string
		upload bool
	}{
		{name: "missing claim", token: h.Sign("media_read_asset", nil, nil)},
		{name: "unknown claim", token: h.Sign("media_read_asset", map[string]any{
			"asset_id": strings.Repeat("a", 64), "extra": true,
		}, nil)},
		{name: "bad asset", token: h.Sign("media_read_asset", map[string]any{"asset_id": "nope"}, nil)},
		{name: "bad namespace", token: h.Sign("media_read_namespace", map[string]any{
			"namespace": "Bad Namespace",
		}, nil)},
		{name: "fractional bytes", token: h.Sign("media_upload", map[string]any{
			"max_bytes": 1.5, "visibility": "public",
		}, nil), upload: true},
		{name: "bad visibility", token: h.Sign("media_upload", map[string]any{
			"max_bytes": float64(1), "visibility": "semi",
		}, nil), upload: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.upload {
				_, err = h.Verifier.VerifyUpload(ctx, tc.token)
			} else {
				_, err = h.Verifier.VerifyRead(ctx, tc.token)
			}
			if err != authcap.ErrInvalid {
				t.Fatalf("err = %v, want invalid", err)
			}
		})
	}
}

func TestVerifyPairedIdentities(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()
	assetClaims := map[string]any{"asset_id": strings.Repeat("a", 64)}
	uploadClaims := map[string]any{"max_bytes": float64(1048576), "visibility": "public"}

	asClient := func(c *authkitjwt.Claims) {
		c.Subject = "client:test-app"
		c.SessionID = ""
	}
	clientUpload := h.Sign("media_upload", uploadClaims, asClient)
	grant, err := h.Verifier.VerifyUpload(ctx, clientUpload)
	if err != nil || grant.Subject != "client:test-app" || grant.SessionID != "" {
		t.Fatalf("client upload grant = %+v, err = %v", grant, err)
	}

	asUser := func(c *authkitjwt.Claims) {
		c.Subject = "user:alice"
		c.SessionID = "session-1"
	}
	userRead := h.Sign("media_read_asset", assetClaims, asUser)
	read, err := h.Verifier.VerifyRead(ctx, userRead)
	if err != nil || read.Subject != "user:alice" || read.SessionID != "session-1" {
		t.Fatalf("user read grant = %+v, err = %v", read, err)
	}

	mismatches := []struct {
		name      string
		claims    map[string]any
		upload    bool
		configure func(*authkitjwt.Claims)
	}{
		{name: "user missing session", claims: assetClaims, configure: func(c *authkitjwt.Claims) {
			c.Subject = "user:alice"
			c.SessionID = ""
		}},
		{name: "client with session", claims: uploadClaims, upload: true, configure: func(c *authkitjwt.Claims) {
			c.Subject = "client:test-app"
			c.SessionID = "session-1"
		}},
		{name: "unknown prefix", claims: assetClaims, configure: func(c *authkitjwt.Claims) {
			c.Subject = "service:test"
		}},
	}
	for _, tc := range mismatches {
		t.Run(tc.name, func(t *testing.T) {
			token := h.Sign("media_read_asset", tc.claims, tc.configure)
			if tc.upload {
				token = h.Sign("media_upload", tc.claims, tc.configure)
				if _, err := h.Verifier.VerifyUpload(ctx, token); err != authcap.ErrInvalid {
					t.Fatalf("err = %v, want invalid", err)
				}
				return
			}
			if _, err := h.Verifier.VerifyRead(ctx, token); err != authcap.ErrInvalid {
				t.Fatalf("err = %v, want invalid", err)
			}
		})
	}
}

func TestVerifyRejectsJOSEAndTimingFailures(t *testing.T) {
	h := authcaptest.New(t)
	ctx := context.Background()
	claims := map[string]any{"asset_id": strings.Repeat("a", 64)}

	cases := map[string]string{
		"wrong signature": h.SignWithKey("media_read_asset", claims),
		"unknown kid":     h.SignUnknownKID("media_read_asset", claims),
		"wrong issuer": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.Issuer = "https://wrong.invalid"
		}),
		"wrong audience": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.Audience = "other"
		}),
		"wrong token use": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.TokenUse = "access"
		}),
		"expired": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			now := time.Now()
			c.IssuedAt = now.Add(-2 * time.Minute).Unix()
			c.NotBefore = c.IssuedAt
			c.ExpiresAt = now.Add(-time.Minute).Unix()
		}),
		"future nbf": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.NotBefore = time.Now().Add(2 * time.Minute).Unix()
		}),
		"exp before iat": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.ExpiresAt = c.IssuedAt
		}),
		"missing subject": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.Subject = ""
		}),
		"missing session": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.SessionID = ""
		}),
		"missing client": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.ClientID = ""
		}),
		"missing jti": h.Sign("media_read_asset", claims, func(c *authkitjwt.Claims) {
			c.JTI = ""
		}),
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := h.Verifier.VerifyRead(ctx, token); err != authcap.ErrInvalid {
				t.Fatalf("err = %v, want invalid", err)
			}
		})
	}

	// An access token is not a capability even with a valid signature.
	access := h.SignWithHeader(authkitjwt.Header{Typ: "at+jwt"}, authkitjwt.Claims{
		Subject: "user:test", SessionID: "test-session", Audience: "media", ClientID: "test-client",
		TokenUse: "access",
	})
	if _, err := h.Verifier.VerifyRead(ctx, access); err != authcap.ErrInvalid {
		t.Fatalf("access token = %v", err)
	}
}

func TestVerifyAuthUnavailable(t *testing.T) {
	verifier, err := authcap.New(authcap.Options{
		AuthServiceURL: "http://127.0.0.1:1",
		JWKSURL:        "http://127.0.0.1:1/jwks.json",
		ClockSkew:      0,
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"purpose":"media_read_asset"}`))
	token := "e30." + payload + ".c2ln"
	if _, err := verifier.VerifyRead(context.Background(), token); err != authcap.ErrUnavailable {
		t.Fatalf("err = %v, want unavailable", err)
	}
}

func TestVerifyUploadExpiredCapability(t *testing.T) {
	h := authcaptest.New(t)
	expired := h.Sign("media_upload", map[string]any{
		"max_bytes": float64(1048576), "visibility": "public",
	}, func(c *authkitjwt.Claims) {
		now := time.Now()
		c.IssuedAt = now.Add(-10 * time.Minute).Unix()
		c.NotBefore = c.IssuedAt
		c.ExpiresAt = now.Add(-2 * time.Minute).Unix()
	})
	if _, err := h.Verifier.VerifyUpload(context.Background(), expired); err != authcap.ErrExpired {
		t.Fatalf("expired upload err = %v, want ErrExpired", err)
	}
	// Within skew leeway the token is still valid.
	justExpired := h.Sign("media_upload", map[string]any{
		"max_bytes": float64(1048576), "visibility": "public",
	}, func(c *authkitjwt.Claims) {
		now := time.Now()
		c.IssuedAt = now.Add(-10 * time.Minute).Unix()
		c.NotBefore = c.IssuedAt
		c.ExpiresAt = now.Add(-10 * time.Second).Unix()
	})
	if grant, err := h.Verifier.VerifyUpload(context.Background(), justExpired); err != nil || grant == nil {
		t.Fatalf("within skew = %+v, %v", grant, err)
	}
}
