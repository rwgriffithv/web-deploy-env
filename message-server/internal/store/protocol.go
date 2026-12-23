package store

import (
	"encoding/base64"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Content protection enum (approved P16-A exact names).
const (
	ContentProtectionE2EE      = "e2ee"
	ContentProtectionManaged   = "managed"
	ContentProtectionPlaintext = "plaintext"
)

const (
	// Fixed Preset A outer envelope bounds (never runtime configurable).
	EnvelopeDecodedMaxBytes  = 131072
	EnvelopeEncodedMaxChars  = 174763
	NotificationPathMaxLen   = 2048
	SenderDisplayNameMax     = 128
	GroupDisplayNameMaxRunes = 80
	GroupDisplayNameMaxBytes = 320
	MaxMutedSenders          = 500
	MaxMuteEntryRunes        = 128
	MuteArrayMaxBytes        = 65536
)

var (
	ErrInvalidContentEnvelope       = errors.New("invalid_content_envelope")
	ErrInvalidNotificationPath      = errors.New("invalid_notification_path")
	ErrContentProtectionUnsupported = errors.New("content_protection_unsupported")
	ErrContentProtectionMismatch    = errors.New("content_protection_mismatch")
	ErrGroupMembersImmutable        = errors.New("group_members_immutable")
)

func validContentProtection(value string) bool {
	return value == ContentProtectionE2EE || value == ContentProtectionManaged || value == ContentProtectionPlaintext
}

// ValidateContentEnvelope verifies only the outer opaque envelope: canonical
// unpadded base64url, non-empty, encoded <= 174,763 chars, decoded <= 131,072
// bytes. The service never parses the decoded bytes.
func ValidateContentEnvelope(raw string) error {
	if len(raw) == 0 || len(raw) > EnvelopeEncodedMaxChars {
		return ErrInvalidContentEnvelope
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return ErrInvalidContentEnvelope
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(decoded) == 0 || len(decoded) > EnvelopeDecodedMaxBytes {
		return ErrInvalidContentEnvelope
	}
	if base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return ErrInvalidContentEnvelope
	}
	return nil
}

// ValidateNotificationPath enforces the approved P10 relative path-only
// metadata rule: <= 2048 bytes, single leading '/', no scheme/host/'//',
// backslash, control/whitespace, query, or fragment.
func ValidateNotificationPath(raw string) error {
	if len(raw) == 0 || len(raw) > NotificationPathMaxLen || !utf8.ValidString(raw) {
		return ErrInvalidNotificationPath
	}
	if raw[0] != '/' || (len(raw) > 1 && raw[1] == '/') {
		return ErrInvalidNotificationPath
	}
	for _, r := range raw {
		if r == '\\' || r == '?' || r == '#' || unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return ErrInvalidNotificationPath
		}
	}
	return nil
}

func hasRejectedGroupRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
}

// ValidateSenderDisplayName applies ASCII-space trim and the 1..128 visible
// character bound (rejects Cc/Cf/Zl/Zp).
func ValidateSenderDisplayName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidRequest
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" {
		return "", ErrInvalidRequest
	}
	count := 0
	for _, r := range trimmed {
		if hasRejectedGroupRune(r) {
			return "", ErrInvalidRequest
		}
		count++
		if count > SenderDisplayNameMax {
			return "", ErrInvalidRequest
		}
	}
	return trimmed, nil
}

// ValidateGroupDisplayName applies ASCII-space trim and the required bounded
// display name rule for every group (1..80 code points, <=320 UTF-8 bytes,
// reject Cc/Cf/Zl/Zp; interior spaces and other Zs allowed).
func ValidateGroupDisplayName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidRequest
	}
	trimmed := strings.Trim(raw, " ")
	if trimmed == "" || len(trimmed) > GroupDisplayNameMaxBytes || utf8.RuneCountInString(trimmed) > GroupDisplayNameMaxRunes {
		return "", ErrInvalidRequest
	}
	for _, r := range trimmed {
		if hasRejectedGroupRune(r) {
			return "", ErrInvalidRequest
		}
	}
	return trimmed, nil
}

// NormalizeMuteList validates and canonicalizes one per-category muted sender
// array: visible 1..128 chars, no duplicates, max 500 entries, sorted by UTF-8
// byte order, encoded as canonical no-whitespace JSON.
func NormalizeMuteList(values []string) (string, error) {
	if len(values) > MaxMutedSenders {
		return "", ErrInvalidRequest
	}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if value == "" || len(value) > MaxMuteEntryRunes*4 || !visibleOpaque(value) {
			return "", ErrInvalidRequest
		}
		if utf8.RuneCountInString(value) > MaxMuteEntryRunes {
			return "", ErrInvalidRequest
		}
		if seen[value] {
			return "", ErrInvalidRequest
		}
		seen[value] = true
	}
	sorted := append([]string(nil), values...)
	// Byte-order sort (Go string comparison is lexicographic UTF-8 bytes).
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	encoded, err := encodeCanonicalStringArray(sorted)
	if err != nil || len(encoded) > MuteArrayMaxBytes {
		return "", ErrInvalidRequest
	}
	return encoded, nil
}

func encodeCanonicalStringArray(values []string) (string, error) {
	// writeCanonicalJSON handles strings without HTML escaping.
	var buf canonicalBuffer
	if err := writeCanonicalJSON(&buf, stringSliceToAny(values)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func stringSliceToAny(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func parseMuteList(raw string) ([]string, error) {
	if len(raw) == 0 || len(raw) > MuteArrayMaxBytes {
		return nil, ErrInvalidRequest
	}
	decoder := newStrictJSONDecoder([]byte(raw))
	var values []string
	if err := decoder.Decode(&values); err != nil {
		return nil, ErrInvalidRequest
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return nil, ErrInvalidRequest
	}
	canonical, err := NormalizeMuteList(values)
	if err != nil {
		return nil, err
	}
	if canonical != raw {
		return nil, ErrInvalidRequest
	}
	return values, nil
}

func visibleOpaque(value string) bool {
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > 128 {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
