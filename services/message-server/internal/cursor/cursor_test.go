package cursor

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

const (
	testSecretA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testSecretB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func testCodec(t *testing.T, secret string) *Codec {
	t.Helper()
	key, err := DeriveKey(secret)
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("key length = %d, want 32", len(key))
	}
	codec, err := New(key)
	if err != nil {
		t.Fatalf("new codec: %v", err)
	}
	return codec
}

func TestDeriveKeyAndNewValidation(t *testing.T) {
	keyA, err := DeriveKey(testSecretA)
	if err != nil {
		t.Fatal(err)
	}
	keyA2, err := DeriveKey("  " + testSecretA + "  ")
	if err != nil || string(keyA) != string(keyA2) {
		t.Fatalf("key derivation not deterministic/trimmed: %v", err)
	}
	keyB, err := DeriveKey(testSecretB)
	if err != nil || string(keyA) == string(keyB) {
		t.Fatalf("different secrets derived same key: %v", err)
	}
	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := DeriveKey(blank); err == nil {
			t.Fatalf("blank secret %q accepted", blank)
		}
	}
	for _, short := range []string{"short", "0123456789abcdef0123456789abcde"} {
		if _, err := DeriveKey(short); err == nil {
			t.Fatalf("short secret %q accepted", short)
		}
	}
	for _, key := range [][]byte{nil, make([]byte, 16), make([]byte, 33)} {
		if _, err := New(key); err == nil {
			t.Fatalf("key length %d accepted", len(key))
		}
	}
}

func TestRoundTripsAndRandomNonces(t *testing.T) {
	c := testCodec(t, testSecretA)
	other := testCodec(t, testSecretB)

	inboxA, err := c.SealInbox(41)
	if err != nil {
		t.Fatal(err)
	}
	inboxB, err := c.SealInbox(41)
	if err != nil {
		t.Fatal(err)
	}
	if inboxA == inboxB {
		t.Fatal("same payload sealed twice produced identical cursor (nonce reuse)")
	}
	plain, err := base64.RawURLEncoding.DecodeString(inboxA)
	if err != nil || strings.Contains(string(plain), `"route"`) {
		t.Fatalf("cursor leaked plaintext payload: %q, %v", plain, err)
	}
	if seq, err := c.OpenInbox(inboxA); err != nil || seq != 41 {
		t.Fatalf("open inbox = %d, %v", seq, err)
	}
	if _, err := other.OpenInbox(inboxA); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong key open inbox = %v, want ErrInvalid", err)
	}

	for _, route := range []string{RouteOutbox, RouteGroups, RouteAdminFanout} {
		sealed, err := c.SealCreated(route, CreatedPosition{CreatedAt: 1800000000, ID: "id-123"})
		if err != nil {
			t.Fatalf("seal created %s: %v", route, err)
		}
		got, err := c.OpenCreated(route, sealed)
		if err != nil || got.CreatedAt != 1800000000 || got.ID != "id-123" {
			t.Fatalf("open created %s = %+v, %v", route, got, err)
		}
		if _, err := c.OpenCreated(RouteGroups, sealed); route != RouteGroups && !errors.Is(err, ErrInvalid) {
			t.Fatalf("created route confusion %s -> groups = %v, want ErrInvalid", route, err)
		}
	}
	for _, route := range []string{RouteGroupMessages, RouteThreadMessages} {
		sealed, err := c.SealSeq(route, 42)
		if err != nil {
			t.Fatalf("seal seq %s: %v", route, err)
		}
		got, err := c.OpenSeq(route, sealed)
		if err != nil || got != 42 {
			t.Fatalf("open seq %s = %d, %v", route, got, err)
		}
		if _, err := c.OpenSeq(RouteGroupMessages, sealed); route != RouteGroupMessages && !errors.Is(err, ErrInvalid) {
			t.Fatalf("seq route confusion %s -> group_messages = %v, want ErrInvalid", route, err)
		}
	}
	for _, route := range []string{RouteInbox, RouteOutboxDeliveries, RouteGroups, RouteThreadParticipants} {
		if _, err := c.SealSeq(route, 1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("seal seq wrong route %s = %v", route, err)
		}
	}

	for _, route := range []string{RouteGroupMembers, RouteThreadParticipants} {
		sealed, err := c.SealAuthSub(route, "auth-sub-1")
		if err != nil {
			t.Fatalf("seal authSub %s: %v", route, err)
		}
		got, err := c.OpenAuthSub(route, sealed)
		if err != nil || got != "auth-sub-1" {
			t.Fatalf("open authSub %s = %q, %v", route, got, err)
		}
		if _, err := c.OpenAuthSub(RouteGroupMembers, sealed); route != RouteGroupMembers && !errors.Is(err, ErrInvalid) {
			t.Fatalf("authSub route confusion %s -> group_members = %v, want ErrInvalid", route, err)
		}
	}

	deliveries, err := c.SealOutbox(RouteOutboxDeliveries, "msg-1", 9)
	if err != nil {
		t.Fatal(err)
	}
	if seq, err := c.OpenOutbox(RouteOutboxDeliveries, "msg-1", deliveries); err != nil || seq != 9 {
		t.Fatalf("open deliveries cursor = %d, %v", seq, err)
	}
	if _, err := c.OpenOutbox(RouteOutbox, "msg-1", deliveries); !errors.Is(err, ErrInvalid) {
		t.Fatalf("outbox route confusion = %v, want ErrInvalid", err)
	}
	if _, err := c.OpenOutbox(RouteOutboxDeliveries, "msg-2", deliveries); !errors.Is(err, ErrInvalid) {
		t.Fatalf("outbox message binding = %v, want ErrInvalid", err)
	}
	if _, err := c.SealOutbox(RouteGroups, "msg-1", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal outbox non-outbox route = %v", err)
	}
}

func TestTamperAndMalformedCursorsRejected(t *testing.T) {
	c := testCodec(t, testSecretA)
	valid, err := c.SealInbox(7)
	if err != nil {
		t.Fatal(err)
	}
	tampered := []byte(valid)
	if tampered[len(tampered)/2] == 'A' {
		tampered[len(tampered)/2] = 'B'
	} else {
		tampered[len(tampered)/2] = 'A'
	}
	unsealedList := base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","createdAt":1,"id":"x"}`))
	unsealedSeq := base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"route":"inbox","seq":7}`))
	bad := []string{
		"",
		"not-base64!",
		"a",
		string(tampered),
		valid + "=",
		strings.Repeat("A", MaxLength+1),
		unsealedList,
		unsealedSeq,
	}
	for _, raw := range bad {
		if _, err := c.OpenInbox(raw); !errors.Is(err, ErrInvalid) {
			t.Fatalf("open inbox %q = %v, want ErrInvalid", raw, err)
		}
	}

	if _, err := c.SealInbox(0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal inbox seq 0 = %v", err)
	}
	if _, err := c.SealInbox(-1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal inbox seq -1 = %v", err)
	}
	if _, err := c.SealOutbox(RouteOutboxDeliveries, "msg-1", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal outbox seq 0 = %v", err)
	}
	if _, err := c.SealOutbox(RouteInbox, "msg-1", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal outbox with inbox route = %v", err)
	}
	if _, err := c.SealOutbox(RouteOutboxDeliveries, "bad id", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal outbox invalid message id = %v", err)
	}
	if _, err := c.SealCreated(RouteInbox, CreatedPosition{CreatedAt: 1, ID: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal created with inbox route = %v", err)
	}
	if _, err := c.SealCreated(RouteGroups, CreatedPosition{CreatedAt: 0, ID: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal created zero createdAt = %v", err)
	}
	if _, err := c.SealCreated(RouteGroups, CreatedPosition{CreatedAt: 1, ID: ""}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal created empty id = %v", err)
	}
	if _, err := c.SealAuthSub(RouteThreadMessages, "a"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal authSub wrong route = %v", err)
	}
	if _, err := c.SealAuthSub(RouteGroupMembers, "has space"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal authSub whitespace = %v", err)
	}
	if _, err := c.SealAuthSub(RouteGroupMembers, strings.Repeat("x", 129)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("seal authSub overlong = %v", err)
	}

	// Forged payloads with valid AEAD but wrong shapes must fail validation.
	forgedInbox, err := c.seal(RouteInbox, "", payload{Seq: int64Ptr(0)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.OpenInbox(forgedInbox); !errors.Is(err, ErrInvalid) {
		t.Fatalf("inbox seq 0 payload = %v, want ErrInvalid", err)
	}
	forgedInboxExtra, err := c.seal(RouteInbox, "", payload{Seq: int64Ptr(1), ID: strPtr("x")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.OpenInbox(forgedInboxExtra); !errors.Is(err, ErrInvalid) {
		t.Fatalf("inbox extra field payload = %v, want ErrInvalid", err)
	}
	forgedOutbox, err := c.seal(RouteOutboxDeliveries, "msg-1", payload{
		Seq: int64Ptr(1), MessageID: strPtr("msg-2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.OpenOutbox(RouteOutboxDeliveries, "msg-1", forgedOutbox); !errors.Is(err, ErrInvalid) {
		t.Fatalf("outbox mismatched messageId payload = %v, want ErrInvalid", err)
	}
	forgedAuthSub, err := c.seal(RouteGroupMembers, "", payload{
		AuthSub: strPtr("alice"), ID: strPtr("x"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.OpenAuthSub(RouteGroupMembers, forgedAuthSub); !errors.Is(err, ErrInvalid) {
		t.Fatalf("authSub extra field payload = %v, want ErrInvalid", err)
	}
}

func int64Ptr(value int64) *int64 { return &value }
func strPtr(value string) *string { return &value }

func TestNonCanonicalBase64URLRejected(t *testing.T) {
	c := testCodec(t, testSecretA)
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for seq := int64(1); seq < 1000; seq++ {
		valid, err := c.SealInbox(seq)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(valid)
		if err != nil {
			t.Fatal(err)
		}
		if len(decoded)%3 == 0 {
			continue
		}
		last := valid[len(valid)-1]
		index := strings.IndexByte(alphabet, last)
		if index < 0 || index+1 >= len(alphabet) {
			t.Fatalf("unexpected final cursor character %q", last)
		}
		// The canonical final symbol has zero trailing bits; the next alphabet
		// character keeps the significant bits and sets one.
		nonCanonical := valid[:len(valid)-1] + string(alphabet[index+1])
		if nonCanonical == valid {
			t.Fatalf("non-canonical cursor %q equals canonical %q", nonCanonical, valid)
		}
		sameBytes, err := base64.RawURLEncoding.DecodeString(nonCanonical)
		if err != nil || string(sameBytes) != string(decoded) {
			t.Fatalf("non-canonical variant should decode to the same bytes: %v", err)
		}
		if _, err := c.OpenInbox(nonCanonical); !errors.Is(err, ErrInvalid) {
			t.Fatalf("non-canonical cursor accepted: %v", err)
		}
		wrapped := valid[:len(valid)/2] + "\n" + valid[len(valid)/2:]
		if _, err := c.OpenInbox(wrapped); !errors.Is(err, ErrInvalid) {
			t.Fatalf("cursor with ignored newline accepted: %v", err)
		}
		return
	}
	t.Fatal("could not construct a cursor with trailing base64 bits")
}

func TestMaximumShapeSealedCursorsFitParentBound(t *testing.T) {
	c := testCodec(t, testSecretA)
	longID := strings.Repeat("x", 128)
	cases := map[string]func() (string, error){
		"inbox": func() (string, error) { return c.SealInbox(1<<62 - 1) },
		"outbox_deliveries": func() (string, error) {
			return c.SealOutbox(RouteOutboxDeliveries, longID, 1<<62-1)
		},
		"groups": func() (string, error) {
			return c.SealCreated(RouteGroups, CreatedPosition{CreatedAt: 1<<62 - 1, ID: longID})
		},
		"group_members": func() (string, error) {
			return c.SealAuthSub(RouteGroupMembers, strings.Repeat("é", 128))
		},
		"group_messages": func() (string, error) {
			return c.SealSeq(RouteGroupMessages, 1<<62-1)
		},
	}
	for name, seal := range cases {
		sealed, err := seal()
		if err != nil {
			t.Fatalf("%s seal: %v", name, err)
		}
		if len(sealed) > 1024 {
			t.Fatalf("%s sealed length = %d, want <= 1024", name, len(sealed))
		}
		if len(sealed) > MaxLength {
			t.Fatalf("%s sealed length = %d, want <= %d", name, len(sealed), MaxLength)
		}
	}
}
