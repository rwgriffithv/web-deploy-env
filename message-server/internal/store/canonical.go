package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
)

// canonicalBuffer is a small bytes.Buffer alias so protocol helpers avoid a
// second bytes import.
type canonicalBuffer = bytes.Buffer

func newStrictJSONDecoder(raw []byte) *json.Decoder {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder
}

func ensureJSONEOF(d *json.Decoder) error {
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON")
	}
	return nil
}

// writeCanonicalJSON deterministically encodes JSON values with sorted object
// keys, no extra whitespace, and no HTML escaping.
func writeCanonicalJSON(out *bytes.Buffer, value any) error {
	switch typed := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		if typed {
			out.WriteString("true")
		} else {
			out.WriteString("false")
		}
	case string:
		writeJSONString(out, typed)
	case json.Number:
		out.WriteString(typed.String())
	case float64:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return err
		}
		out.Write(encoded)
	case int:
		out.WriteString(fmt.Sprintf("%d", typed))
	case int64:
		out.WriteString(fmt.Sprintf("%d", typed))
	case []any:
		out.WriteByte('[')
		for i, item := range typed {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeCanonicalJSON(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case []string:
		out.WriteByte('[')
		for i, item := range typed {
			if i > 0 {
				out.WriteByte(',')
			}
			writeJSONString(out, item)
		}
		out.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				out.WriteByte(',')
			}
			writeJSONString(out, key)
			out.WriteByte(':')
			if err := writeCanonicalJSON(out, typed[key]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return fmt.Errorf("unsupported JSON value %T", value)
	}
	return nil
}

// writeJSONString encodes a JSON string without HTML escaping so hashes keep
// exact code points independent of output target.
func writeJSONString(out *bytes.Buffer, value string) {
	var scratch bytes.Buffer
	encoder := json.NewEncoder(&scratch)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	out.Write(bytes.TrimSuffix(scratch.Bytes(), []byte("\n")))
}

func canonicalJSON(value any) (string, error) {
	var out bytes.Buffer
	if err := writeCanonicalJSON(&out, value); err != nil {
		return "", err
	}
	return out.String(), nil
}

func sha256HexRaw(input string) string {
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])
}

// EnvelopeSHA256 computes SHA-256 over the exact canonical envelope string
// (transiently, never stored).
func EnvelopeSHA256(envelope string) string {
	sum := sha256.Sum256([]byte(envelope))
	return hex.EncodeToString(sum[:])
}

func sortedStringsCopy(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

// MessageSendHashPayload enumerates the canonical send-route metadata hashed
// for idempotency. Sender display snapshot is intentionally excluded.
type MessageSendHashPayload struct {
	SourceApp         string
	GroupID           string
	RootMessageID     string
	ThreadID          string
	ReplyToMessageID  string
	AudienceID        string
	Recipients        []string
	ContentProtection string
	ContentEnvelope   string
	NotificationPath  *string
}

func optionalHashString(value string) string {
	if value == "" {
		return "null"
	}
	var out bytes.Buffer
	writeJSONString(&out, value)
	return out.String()
}

func hashString(value string) string {
	var out bytes.Buffer
	writeJSONString(&out, value)
	return out.String()
}

// MessageSendRequestHash returns the canonical SHA-256 request hash used to
// detect same-key/idempotency conflicts across send routes.
func MessageSendRequestHash(payload MessageSendHashPayload) (string, error) {
	var recipients string
	if payload.Recipients == nil {
		recipients = "null"
	} else {
		sorted := sortedUnique(payload.Recipients)
		var out bytes.Buffer
		if err := writeCanonicalJSON(&out, sorted); err != nil {
			return "", err
		}
		recipients = out.String()
	}
	notification := "null"
	if payload.NotificationPath != nil {
		notification = hashString(*payload.NotificationPath)
	}
	encoded := `{"sourceApp":` + hashString(payload.SourceApp) +
		`,"groupId":` + optionalHashString(payload.GroupID) +
		`,"rootMessageId":` + optionalHashString(payload.RootMessageID) +
		`,"threadId":` + optionalHashString(payload.ThreadID) +
		`,"replyToMessageId":` + optionalHashString(payload.ReplyToMessageID) +
		`,"recipients":` + recipients +
		`,"audienceId":` + optionalHashString(payload.AudienceID) +
		`,"contentProtection":` + hashString(payload.ContentProtection) +
		`,"envelopeSha256":` + hashString(EnvelopeSHA256(payload.ContentEnvelope)) +
		`,"notificationPath":` + notification + `}`
	return sha256HexRaw(encoded), nil
}

func sortedUnique(values []string) []string {
	if values == nil {
		return []string{}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

// GroupCreateHashPayload enumerates create-time metadata for creator-scoped
// clientKey replay/conflict detection.
type GroupCreateHashPayload struct {
	SourceApp         string
	Label             string
	Kind              string
	DisplayName       string
	ContentProtection string
	PostPolicy        string
	MemberVisibility  string
	MemberLimit       int
	InitialMembers    []string
}

func GroupCreateRequestHash(payload GroupCreateHashPayload) (string, error) {
	members := sortedUnique(payload.InitialMembers)
	var out bytes.Buffer
	if err := writeCanonicalJSON(&out, members); err != nil {
		return "", err
	}
	encoded := `{"sourceApp":` + hashString(payload.SourceApp) +
		`,"label":` + hashString(payload.Label) +
		`,"kind":` + hashString(payload.Kind) +
		`,"displayName":` + hashString(payload.DisplayName) +
		`,"contentProtection":` + hashString(payload.ContentProtection) +
		`,"postPolicy":` + hashString(payload.PostPolicy) +
		`,"memberVisibility":` + hashString(payload.MemberVisibility) +
		`,"memberLimit":` + fmt.Sprintf("%d", payload.MemberLimit) +
		`,"initialMembers":` + out.String() + `}`
	return sha256HexRaw(encoded), nil
}
