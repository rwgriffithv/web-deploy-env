package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/store"
)

const (
	userCursorVersion     = 1
	maxUserCursorLength   = 1024
	userCursorPayloadSize = 4
)

var errInvalidUserCursor = errors.New("invalid user cursor")

type userCursor struct {
	Deleted bool
	At      int64
	Sub     string
}

type userCursorWire struct {
	Version int    `json:"v"`
	Deleted bool   `json:"deleted"`
	At      int64  `json:"at"`
	Sub     string `json:"sub"`
}

func visibleString(value string, maxRunes int) bool {
	if value == "" || !utf8.ValidString(value) {
		return false
	}
	count := 0
	for _, r := range value {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return false
		}
		count++
		if count > maxRunes {
			return false
		}
	}
	return true
}

func encodeUserCursor(cursor userCursor) (string, error) {
	if cursor.At <= 0 || !visibleString(cursor.Sub, 128) {
		return "", errInvalidUserCursor
	}
	encoded, err := json.Marshal(userCursorWire{
		Version: userCursorVersion,
		Deleted: cursor.Deleted,
		At:      cursor.At,
		Sub:     cursor.Sub,
	})
	if err != nil {
		return "", err
	}
	raw := base64.RawURLEncoding.EncodeToString(encoded)
	if len(raw) > maxUserCursorLength {
		return "", errInvalidUserCursor
	}
	return raw, nil
}

func decodeUserCursor(raw string, expectedDeleted bool) (userCursor, error) {
	if raw == "" || len(raw) > maxUserCursorLength {
		return userCursor{}, errInvalidUserCursor
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return userCursor{}, errInvalidUserCursor
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return userCursor{}, errInvalidUserCursor
	}
	if base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return userCursor{}, errInvalidUserCursor
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	opening, err := decoder.Token()
	if err != nil {
		return userCursor{}, errInvalidUserCursor
	}
	if delim, ok := opening.(json.Delim); !ok || delim != '{' {
		return userCursor{}, errInvalidUserCursor
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return userCursor{}, errInvalidUserCursor
		}
		key, ok := keyToken.(string)
		if !ok {
			return userCursor{}, errInvalidUserCursor
		}
		if _, exists := fields[key]; exists {
			return userCursor{}, errInvalidUserCursor
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return userCursor{}, errInvalidUserCursor
		}
		fields[key] = value
	}
	closing, err := decoder.Token()
	if err != nil {
		return userCursor{}, errInvalidUserCursor
	}
	if delim, ok := closing.(json.Delim); !ok || delim != '}' {
		return userCursor{}, errInvalidUserCursor
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return userCursor{}, errInvalidUserCursor
	}
	if len(fields) != userCursorPayloadSize {
		return userCursor{}, errInvalidUserCursor
	}
	for _, key := range []string{"v", "deleted", "at", "sub"} {
		if _, ok := fields[key]; !ok {
			return userCursor{}, errInvalidUserCursor
		}
	}
	var (
		version *int
		deleted *bool
		at      *int64
		sub     *string
	)
	if err := json.Unmarshal(fields["v"], &version); err != nil || version == nil || *version != userCursorVersion {
		return userCursor{}, errInvalidUserCursor
	}
	if err := json.Unmarshal(fields["deleted"], &deleted); err != nil || deleted == nil {
		return userCursor{}, errInvalidUserCursor
	}
	if err := json.Unmarshal(fields["at"], &at); err != nil || at == nil || *at <= 0 {
		return userCursor{}, errInvalidUserCursor
	}
	if err := json.Unmarshal(fields["sub"], &sub); err != nil || sub == nil || !visibleString(*sub, 128) {
		return userCursor{}, errInvalidUserCursor
	}
	if *deleted != expectedDeleted {
		return userCursor{}, errInvalidUserCursor
	}
	return userCursor{Deleted: *deleted, At: *at, Sub: *sub}, nil
}

func userCursorFromIdentity(item store.IdentityUser, deleted bool) (userCursor, error) {
	rawTimestamp := item.CreatedAt
	if deleted {
		if item.DeletedAt == nil {
			return userCursor{}, errInvalidUserCursor
		}
		rawTimestamp = *item.DeletedAt
	}
	parsed, err := time.Parse(time.RFC3339Nano, rawTimestamp)
	if err != nil {
		return userCursor{}, errInvalidUserCursor
	}
	cursor := userCursor{Deleted: deleted, At: parsed.Unix(), Sub: item.Sub}
	if _, err := encodeUserCursor(cursor); err != nil {
		return userCursor{}, err
	}
	return cursor, nil
}

func hasDuplicateUserListParams(query map[string][]string) bool {
	for _, name := range []string{"cursor", "offset", "q", "username", "deleted", "limit"} {
		if len(query[name]) > 1 {
			return true
		}
	}
	return false
}

// queryHas reports raw presence of a query parameter, including an empty
// value such as "q=" or "offset=".
func queryHas(query map[string][]string, name string) bool {
	_, ok := query[name]
	return ok
}
