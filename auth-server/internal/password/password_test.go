package password

import "testing"

func TestHashRoundTrip(t *testing.T) {
	first, err := Hash("s3cret-password")
	if err != nil {
		t.Fatal(err)
	}
	second, err := Hash("s3cret-password")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("each hash must use a fresh salt")
	}
	if !Verify("s3cret-password", first) || !Verify("s3cret-password", second) {
		t.Fatal("both hashes must verify the original password")
	}
	if Verify("other-password", first) {
		t.Fatal("different password must not verify")
	}
	if NeedsRehash(first) {
		t.Fatal("a fresh hash must match the current parameters")
	}
}

func TestVerifyRejectsMalformedAndLegacyHashes(t *testing.T) {
	for _, stored := range []string{
		"",
		"not-a-hash",
		"salt:hash",
		"$argon2id$v=19$m=19456,t=2,p=1$short",
		"$argon2id$v=19$m=999999,t=2,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA",
		"$argon2i$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA",
	} {
		if Verify("password", stored) {
			t.Fatalf("malformed hash %q must not verify", stored)
		}
	}
}
