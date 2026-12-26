package capability

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxIdentityLength bounds principal subjects and identity claim values in
// bytes, including the subject prefix.
const MaxIdentityLength = 128

// ErrInvalidPrincipal reports a subject or identity claim that violates the
// shared principal encoding rules.
var ErrInvalidPrincipal = errors.New("invalid capability principal")

// PrincipalKind identifies the two principal encodings: session-minted users
// and service-minted clients.
type PrincipalKind string

const (
	PrincipalKindUser   PrincipalKind = "user"
	PrincipalKindClient PrincipalKind = "client"
)

// ValidVisible reports whether value is non-empty visible UTF-8 text within
// MaxIdentityLength bytes. Control characters and whitespace are rejected.
func ValidVisible(value string) bool {
	if value == "" || len(value) > MaxIdentityLength || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// UserSubject constructs a session-minted user principal.
func UserSubject(authSub string) (string, error) {
	if !ValidVisible(authSub) || len("user:")+len(authSub) > MaxIdentityLength {
		return "", ErrInvalidPrincipal
	}
	return "user:" + authSub, nil
}

// ClientSubject constructs a service-minted client principal.
func ClientSubject(clientID string) (string, error) {
	if !ValidVisible(clientID) || len("client:")+len(clientID) > MaxIdentityLength {
		return "", ErrInvalidPrincipal
	}
	return "client:" + clientID, nil
}

// ValidatePrincipal enforces the pair invariant: user principals require a
// non-empty session id, and client principals require an empty session id. It
// returns the principal kind; it does not decide whether a route accepts that
// kind.
func ValidatePrincipal(subject, sessionID string) (PrincipalKind, error) {
	if subject == "" || len(subject) > MaxIdentityLength || !utf8.ValidString(subject) {
		return "", ErrInvalidPrincipal
	}
	switch {
	case strings.HasPrefix(subject, "user:"):
		if !ValidVisible(strings.TrimPrefix(subject, "user:")) {
			return "", ErrInvalidPrincipal
		}
		if !ValidVisible(sessionID) {
			return "", ErrInvalidPrincipal
		}
		return PrincipalKindUser, nil
	case strings.HasPrefix(subject, "client:"):
		if !ValidVisible(strings.TrimPrefix(subject, "client:")) {
			return "", ErrInvalidPrincipal
		}
		if sessionID != "" {
			return "", ErrInvalidPrincipal
		}
		return PrincipalKindClient, nil
	default:
		return "", ErrInvalidPrincipal
	}
}
