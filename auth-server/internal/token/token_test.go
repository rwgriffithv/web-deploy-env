package token

import (
	"regexp"
	"testing"
)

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
	if SafeEqual("abc", "abd") || SafeEqual("abc", "abcd") || SafeEqual("", "abc") {
		t.Fatal("different strings")
	}
}
