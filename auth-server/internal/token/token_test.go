package token

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

const secret = "test-signing-secret"

func now() time.Time {
	return time.Unix(1_700_000_000, 0)
}

func TestAccessTokenRoundTrip(t *testing.T) {
	raw, expiresAt := CreateAccessToken(secret, UserClaims{Sub: "sub-1", Username: "alice", Name: "Alice", TV: 3}, 600, "fam-1", now())
	if expiresAt != now().Unix()+600 {
		t.Fatalf("expiresAt = %d", expiresAt)
	}
	claims, ok := VerifyAccessToken(secret, raw, now())
	if !ok {
		t.Fatal("fresh token must verify")
	}
	if claims.Sub != "sub-1" || claims.Username != "alice" || claims.Name != "Alice" || claims.TV != 3 || claims.Fam != "fam-1" {
		t.Fatalf("unexpected claims: %+v", claims)
	}
}

func TestAccessTokenRejectsInvalid(t *testing.T) {
	raw, _ := CreateAccessToken(secret, UserClaims{Sub: "s", Username: "u", Name: "n", TV: 1}, 600, "fam", now())
	if _, ok := VerifyAccessToken("wrong-secret", raw, now()); ok {
		t.Fatal("wrong secret must fail")
	}
	if _, ok := VerifyAccessToken(secret, raw, now().Add(time.Hour)); ok {
		t.Fatal("expired token must fail")
	}
	parts := strings.Split(raw, ".")
	if _, ok := VerifyAccessToken(secret, parts[0]+".deadbeef", now()); ok {
		t.Fatal("tampered signature must fail")
	}
	if _, ok := VerifyAccessToken(secret, "not-a-token", now()); ok {
		t.Fatal("malformed token must fail")
	}

	// A correctly signed token without a family binding is rejected.
	payload := `{"typ":"access","sub":"s","username":"u","name":"n","tv":1,"jti":"j","iat":1,"exp":9999999999}`
	encoded := encode([]byte(payload))
	if _, ok := VerifyAccessToken(secret, encoded+"."+hmacSum(secret, encoded), now()); ok {
		t.Fatal("token without fam must fail")
	}
}

func TestOpaqueTokens(t *testing.T) {
	first := GenerateOpaqueToken()
	second := GenerateOpaqueToken()
	if first == second {
		t.Fatal("opaque tokens must be unique")
	}
	if len(first) < 40 {
		t.Fatalf("opaque token too short: %d", len(first))
	}
	digest := HashOpaque(first)
	if len(digest) != 64 {
		t.Fatalf("digest must be hex sha256, got %d chars", len(digest))
	}
	if digest != HashOpaque(first) || digest == HashOpaque(second) {
		t.Fatal("digest must be deterministic and token-dependent")
	}
}

func TestUUIDFormat(t *testing.T) {
	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !pattern.MatchString(NewUUID()) {
		t.Fatal("NewUUID must produce an RFC 4122 v4 UUID")
	}
}

func TestSafeEqual(t *testing.T) {
	if !SafeEqual("abc", "abc") {
		t.Fatal("equal strings")
	}
	if SafeEqual("abc", "abd") || SafeEqual("abc", "abcd") {
		t.Fatal("different strings")
	}
}
