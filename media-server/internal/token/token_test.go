package token

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
)

func newRequest(authorization string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	return request
}

const secret = "test-secret"

func TestUploadGrantRoundTrip(t *testing.T) {
	now := time.Now()
	raw := CreateUploadGrant(secret, 1024, 5*time.Minute, now)
	grant, err := VerifyUploadGrant(secret, raw, now)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if grant.Purpose != "upload" || grant.MaxBytes != 1024 {
		t.Fatalf("unexpected grant: %+v", grant)
	}
	if grant.Exp <= now.Unix() {
		t.Fatalf("grant should not be expired: %d", grant.Exp)
	}
}

func TestUploadGrantRejectsTamperedAndExpired(t *testing.T) {
	now := time.Now()
	raw := CreateUploadGrant(secret, 1024, 5*time.Minute, now)
	parts := splitGrant(t, raw)
	if _, err := VerifyUploadGrant(secret, parts[0]+".AAAA", now); err == nil {
		t.Fatal("expected tampered grant to fail")
	}
	expired := CreateUploadGrant(secret, 1024, -time.Minute, now)
	if _, err := VerifyUploadGrant(secret, expired, now); err == nil {
		t.Fatal("expected expired grant to fail")
	}
	if _, err := VerifyUploadGrant("other-secret", raw, now); err == nil {
		t.Fatal("expected wrong secret to fail")
	}
}

func splitGrant(t *testing.T, raw string) [2]string {
	t.Helper()
	for i := 0; i < len(raw); i++ {
		if raw[i] == '.' {
			return [2]string{raw[:i], raw[i+1:]}
		}
	}
	t.Fatalf("grant has no separator: %q", raw)
	return [2]string{}
}

func TestUploadGrantFromHeader(t *testing.T) {
	now := time.Now()
	raw := CreateUploadGrant(secret, 10, time.Minute, now)
	if _, err := UploadGrantFromHeader("Upload "+raw, secret); err != nil {
		t.Fatalf("single space: %v", err)
	}
	if _, err := UploadGrantFromHeader("Upload   "+raw, secret); err != nil {
		t.Fatalf("multiple spaces: %v", err)
	}
	_, err := UploadGrantFromHeader("Bearer "+raw, secret)
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 401 || apiErr.Message != "upload_grant_required" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSignedURL(t *testing.T) {
	now := time.Now()
	exp := now.Add(time.Minute).Unix()
	path := "/media/private/abc/original.png"
	sig := SignURLPath(secret, path, exp)
	if !VerifySignedURL(secret, path, exp, sig, now) {
		t.Fatal("valid signature rejected")
	}
	if VerifySignedURL(secret, path, exp-120, sig, now) {
		t.Fatal("expired signature accepted")
	}
	if VerifySignedURL(secret, path, exp, sig, time.Unix(exp+1, 0)) {
		t.Fatal("signature accepted after expiry")
	}
	tampered := "0" + sig[1:]
	if sig[0] == '0' {
		tampered = "1" + sig[1:]
	}
	if VerifySignedURL(secret, path, exp, tampered, now) {
		t.Fatal("tampered signature accepted")
	}
	if VerifySignedURL(secret, path+"/other", exp, sig, now) {
		t.Fatal("wrong path accepted")
	}
}

func TestSafeEqual(t *testing.T) {
	if !SafeEqual("abc", "abc") {
		t.Fatal("equal strings")
	}
	if SafeEqual("abc", "abd") || SafeEqual("abc", "abcd") {
		t.Fatal("unequal strings")
	}
}

func TestRequireAPIToken(t *testing.T) {
	request := newRequest("")
	if err := RequireAPIToken(request, ""); err == nil {
		t.Fatal("expected not-configured error")
	}
	request = newRequest("Bearer wrong")
	if err := RequireAPIToken(request, "right"); err == nil {
		t.Fatal("expected unauthorized")
	}
	request = newRequest("Bearer right")
	if err := RequireAPIToken(request, "right"); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
}
