package password

import (
	"encoding/base64"
	"strings"
	"testing"
)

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
	if !strings.HasPrefix(first, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected PHC prefix: %q", first)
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

func TestParseAcceptsCanonicalHash(t *testing.T) {
	stored, err := Hash("password")
	if err != nil {
		t.Fatal(err)
	}
	info, salt, key, ok := parse(stored)
	if !ok {
		t.Fatalf("parse(%q) rejected a canonical hash", stored)
	}
	if info.memory != memoryKiB || info.iterations != iterations || info.parallelism != parallelism {
		t.Fatalf("params = %+v", info)
	}
	if len(salt) != saltLength || len(key) != keyLength {
		t.Fatalf("salt/key lengths = %d/%d", len(salt), len(key))
	}
}

func TestVerifyRejectsMalformedHashes(t *testing.T) {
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

func TestParseRejectsNonCanonicalHashes(t *testing.T) {
	canonical, err := Hash("password")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(canonical, "$")
	mutate := func(index int, value string) string {
		cloned := append([]string(nil), parts...)
		cloned[index] = value
		return strings.Join(cloned, "$")
	}
	swapParams := mutate(3, "t=2,m=19456,p=1")
	extraParam := mutate(3, parts[3]+",x=1")
	trailingParam := mutate(3, parts[3]+",")
	leadingZeroMem := mutate(3, "m=019456,t=2,p=1")
	leadingZeroTime := mutate(3, "m=19456,t=02,p=1")
	plusTime := mutate(3, "m=19456,t=+2,p=1")
	spaceMem := mutate(3, "m= 19456,t=2,p=1")
	negativeMem := mutate(3, "m=-19456,t=2,p=1")
	overflowMem := mutate(3, "m=999999999999999999999999,t=2,p=1")
	emptyMem := mutate(3, "m=,t=2,p=1")
	lowMem := mutate(3, "m=8191,t=2,p=1")
	highMem := mutate(3, "m=65537,t=2,p=1")
	lowIter := mutate(3, "m=19456,t=0,p=1")
	highIter := mutate(3, "m=19456,t=11,p=1")
	lowParallel := mutate(3, "m=19456,t=2,p=0")
	highParallel := mutate(3, "m=19456,t=2,p=17")
	hashTooShort := mutate(5, base64.RawStdEncoding.EncodeToString([]byte("short")))
	hashTooLong := mutate(5, base64.RawStdEncoding.EncodeToString(make([]byte, 65)))
	saltTooShort := mutate(4, base64.RawStdEncoding.EncodeToString([]byte("short")))
	saltTooLong := mutate(4, base64.RawStdEncoding.EncodeToString(make([]byte, 65)))
	cases := map[string]string{
		"algorithm":               mutate(1, "argon2i"),
		"version trailing":        mutate(2, "v=19x"),
		"version leading zero":    mutate(2, "v=019"),
		"version old":             mutate(2, "v=18"),
		"version plus":            mutate(2, "v=+19"),
		"version space":           mutate(2, "v= 19"),
		"version decimal":         mutate(2, "v=19.0"),
		"missing part":            strings.Join(parts[:5], "$"),
		"extra part":              canonical + "$extra",
		"leading dollar":          "$" + canonical,
		"swapped params":          swapParams,
		"extra param":             extraParam,
		"trailing comma":          trailingParam,
		"leading zero memory":     leadingZeroMem,
		"leading zero iterations": leadingZeroTime,
		"plus iterations":         plusTime,
		"space memory":            spaceMem,
		"negative memory":         negativeMem,
		"overflow memory":         overflowMem,
		"empty memory":            emptyMem,
		"memory below range":      lowMem,
		"memory above range":      highMem,
		"iterations below range":  lowIter,
		"iterations above range":  highIter,
		"parallel below range":    lowParallel,
		"parallel above range":    highParallel,
		"salt padding":            mutate(4, parts[4]+"="),
		"salt too short":          saltTooShort,
		"salt too long":           saltTooLong,
		"salt newline":            mutate(4, parts[4][:4]+"\n"+parts[4][4:]),
		"salt trailing bits":      mutate(4, mutateTrailingBits(parts[4])),
		"salt invalid char":       mutate(4, parts[4][:10]+"*"+parts[4][11:]),
		"hash padding":            mutate(5, parts[5]+"="),
		"hash too short":          hashTooShort,
		"hash too long":           hashTooLong,
		"hash trailing bits":      mutate(5, mutateTrailingBits(parts[5])),
		"hash invalid char":       mutate(5, parts[5][:10]+"*"+parts[5][11:]),
	}
	for name, stored := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, _, ok := parse(stored); ok {
				t.Fatalf("parse(%q) accepted non-canonical input", stored)
			}
			if Verify("password", stored) {
				t.Fatalf("Verify(%q) accepted non-canonical input", stored)
			}
			if !NeedsRehash(stored) {
				t.Fatalf("NeedsRehash(%q) = false for malformed input", stored)
			}
		})
	}
}

func TestNeedsRehashDetectsParameterChange(t *testing.T) {
	canonical, err := Hash("password")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(canonical, "$")
	parts[3] = "m=8192,t=2,p=1"
	changed := strings.Join(parts, "$")
	if _, _, _, ok := parse(changed); !ok {
		t.Fatalf("changed parameter hash should be canonical: %q", changed)
	}
	if !NeedsRehash(changed) {
		t.Fatal("different accepted parameters must require rehash")
	}
	if !NeedsRehash("not-a-hash") {
		t.Fatal("malformed hash must require rehash")
	}
}

func mutateTrailingBits(raw string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	last := raw[len(raw)-1]
	index := strings.IndexByte(alphabet, last)
	if index < 0 {
		return raw
	}
	// RawStdEncoding zero-pads the final symbol's unused low bits. Flipping the
	// lowest bit keeps the same decoded bytes only for non-strict decoders while
	// making the encoding non-canonical.
	return raw[:len(raw)-1] + string(alphabet[index^1])
}
