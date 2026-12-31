package capability_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/capability"
)

func TestSubjectConstructors(t *testing.T) {
	user, err := capability.UserSubject("user-123")
	if err != nil || user != "user:user-123" {
		t.Fatalf("UserSubject = %q, %v", user, err)
	}
	client, err := capability.ClientSubject("client-123")
	if err != nil || client != "client:client-123" {
		t.Fatalf("ClientSubject = %q, %v", client, err)
	}
	validUser := strings.Repeat("a", capability.MaxIdentityLength-len("user:"))
	if _, err := capability.UserSubject(validUser); err != nil {
		t.Fatalf("max-length UserSubject: %v", err)
	}
	validClient := strings.Repeat("b", capability.MaxIdentityLength-len("client:"))
	if _, err := capability.ClientSubject(validClient); err != nil {
		t.Fatalf("max-length ClientSubject: %v", err)
	}

	invalid := []string{"", "has space", "line\nbreak", "tab\tvalue", "non\u00a0breaking", "\x7f", string([]byte{0xff})}
	for _, value := range invalid {
		if _, err := capability.UserSubject(value); !errors.Is(err, capability.ErrInvalidPrincipal) {
			t.Fatalf("UserSubject(%q) err = %v", value, err)
		}
		if _, err := capability.ClientSubject(value); !errors.Is(err, capability.ErrInvalidPrincipal) {
			t.Fatalf("ClientSubject(%q) err = %v", value, err)
		}
	}
	tooLongUser := strings.Repeat("a", capability.MaxIdentityLength-len("user:")+1)
	if _, err := capability.UserSubject(tooLongUser); !errors.Is(err, capability.ErrInvalidPrincipal) {
		t.Fatalf("overlong UserSubject err = %v", err)
	}
	tooLongClient := strings.Repeat("b", capability.MaxIdentityLength-len("client:")+1)
	if _, err := capability.ClientSubject(tooLongClient); !errors.Is(err, capability.ErrInvalidPrincipal) {
		t.Fatalf("overlong ClientSubject err = %v", err)
	}
}

func TestValidatePrincipal(t *testing.T) {
	testCases := []struct {
		name        string
		subject     string
		sessionID   string
		kind        capability.PrincipalKind
		wantInvalid bool
	}{
		{name: "user", subject: "user:alice", sessionID: "session-1", kind: capability.PrincipalKindUser},
		{name: "client", subject: "client:service", sessionID: "", kind: capability.PrincipalKindClient},
		{name: "user missing sid", subject: "user:alice", sessionID: "", wantInvalid: true},
		{name: "client with sid", subject: "client:service", sessionID: "session-1", wantInvalid: true},
		{name: "user empty payload", subject: "user:", sessionID: "session-1", wantInvalid: true},
		{name: "client empty payload", subject: "client:", sessionID: "", wantInvalid: true},
		{name: "unknown prefix", subject: "bot:x", sessionID: "", wantInvalid: true},
		{name: "no prefix", subject: "alice", sessionID: "session-1", wantInvalid: true},
		{name: "control subject", subject: "user:a\x01b", sessionID: "session-1", wantInvalid: true},
		{name: "space subject", subject: "user:a b", sessionID: "session-1", wantInvalid: true},
		{name: "control sid", subject: "user:alice", sessionID: "sid\x01", wantInvalid: true},
		{name: "space sid", subject: "user:alice", sessionID: "sid one", wantInvalid: true},
		{name: "invalid utf8", subject: "user:" + string([]byte{0xff}), sessionID: "session-1", wantInvalid: true},
		{
			name:        "subject over total bound",
			subject:     "user:" + strings.Repeat("a", capability.MaxIdentityLength-len("user:")+1),
			sessionID:   "session-1",
			wantInvalid: true,
		},
		{
			name:        "sid over bound",
			subject:     "user:alice",
			sessionID:   strings.Repeat("s", capability.MaxIdentityLength+1),
			wantInvalid: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			kind, err := capability.ValidatePrincipal(tc.subject, tc.sessionID)
			if tc.wantInvalid {
				if !errors.Is(err, capability.ErrInvalidPrincipal) {
					t.Fatalf("err = %v, want ErrInvalidPrincipal", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind != tc.kind {
				t.Fatalf("kind = %q, want %q", kind, tc.kind)
			}
		})
	}
}

func TestValidVisible(t *testing.T) {
	if !capability.ValidVisible("visible-value_123") {
		t.Fatal("expected visible ASCII to be accepted")
	}
	if capability.ValidVisible("") || capability.ValidVisible("has space") ||
		capability.ValidVisible("ctl\x00") || capability.ValidVisible(strings.Repeat("a", capability.MaxIdentityLength+1)) {
		t.Fatal("invalid visible value accepted")
	}
}
