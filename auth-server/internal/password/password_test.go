package password

import "testing"

// Produced by Node: crypto.scryptSync("password123", <base64 salt>, 64) and
// stored as `salt:hash`. Verifying it proves byte compatibility with the
// TypeScript implementation and existing databases.
const nodeGolden = "oc2QfhSZgwP6qpvJLHQoTyTSBEUF9VivpQeOhazeB1M=:ti0ZagqRg3EjaClUOeSvkxD4V0yYeMg0q3UtH6HSHX/OhY0aGsBkvT83lpXf/4Ymiic1XdkGQvNDjpDxprFWuA=="

func TestVerifyNodeGeneratedHash(t *testing.T) {
	if !Verify("password123", nodeGolden) {
		t.Fatal("must verify a hash produced by the TypeScript implementation")
	}
	if Verify("wrong-password", nodeGolden) {
		t.Fatal("wrong password must not verify")
	}
	if Verify("password123", "not-a-hash") {
		t.Fatal("malformed stored hash must not verify")
	}
}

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
}
