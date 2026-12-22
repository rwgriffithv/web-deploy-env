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

// CanonicalSendPayload is the normalized fixed field set hashed for
// idempotency. Absent optional values are empty/nil; recipients are sorted by
// the hasher. The idempotency key, source_app, and sender_principal are
// deliberately excluded.
type CanonicalSendPayload struct {
	Recipients     []string
	Kind           string
	Subject        string
	Body           string
	Data           json.RawMessage
	ActionURL      string
	SourceRef      string
	ForwardToEmail bool
}

// CanonicalizeDataJSON validates that raw is a JSON object (unless absent or
// null) and returns its canonical encoding with sorted keys and no extra
// whitespace. Numbers keep their exact JSON token; strings keep exact code
// points.
func CanonicalizeDataJSON(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("data must be a JSON object")
	}
	value, err := decodeCanonicalInput(trimmed)
	if err != nil {
		return nil, err
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, errors.New("data must be a JSON object")
	}
	var out bytes.Buffer
	if err := writeCanonicalJSON(&out, value); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func decodeCanonicalInput(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing JSON data")
	}
	return value, nil
}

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

// RequestHash returns sha256("v1:" + canonicalJSON) over the fixed send field
// list. Recipients are sorted; empty optional values are omitted; data is
// canonical object JSON.
func RequestHash(payload CanonicalSendPayload) (string, error) {
	recipients := append([]string(nil), payload.Recipients...)
	sort.Strings(recipients)

	var data []byte
	if len(payload.Data) > 0 {
		trimmed := bytes.TrimSpace(payload.Data)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			canonical, err := CanonicalizeDataJSON(trimmed)
			if err != nil {
				return "", err
			}
			data = canonical
		}
	}

	var canonical bytes.Buffer
	canonical.WriteString(`{"recipients":[`)
	for i, recipient := range recipients {
		if i > 0 {
			canonical.WriteByte(',')
		}
		writeJSONString(&canonical, recipient)
	}
	canonical.WriteString(`],"kind":`)
	writeJSONString(&canonical, payload.Kind)
	canonical.WriteString(`,"subject":`)
	writeJSONString(&canonical, payload.Subject)
	canonical.WriteString(`,"body":`)
	writeJSONString(&canonical, payload.Body)
	if len(data) > 0 {
		canonical.WriteString(`,"data":`)
		canonical.Write(data)
	}
	if payload.ActionURL != "" {
		canonical.WriteString(`,"actionUrl":`)
		writeJSONString(&canonical, payload.ActionURL)
	}
	if payload.SourceRef != "" {
		canonical.WriteString(`,"sourceRef":`)
		writeJSONString(&canonical, payload.SourceRef)
	}
	canonical.WriteString(`,"forwardToEmail":`)
	if payload.ForwardToEmail {
		canonical.WriteString("true")
	} else {
		canonical.WriteString("false")
	}
	canonical.WriteByte('}')

	sum := sha256.Sum256([]byte("v1:" + canonical.String()))
	return hex.EncodeToString(sum[:]), nil
}

// ConversationHashPayload is the normalized v2 conversation operation object.
// Recipients are sorted by the hasher; nil/empty optional strings are omitted.
type ConversationHashPayload struct {
	Op               string
	AudienceID       string
	GroupID          string
	ThreadID         string
	RootMessageID    string
	ReplyToMessageID *string
	Label            *string
	Recipients       []string
	Kind             string
	Subject          string
	Body             string
	Data             []byte
	ActionURL        string
	SourceRef        string
	ForwardToEmail   bool
}

// ConversationRequestHash returns sha256("v2:" + canonicalJSON) over the
// route-discriminated conversation operation. The idempotency key, source app,
// and sender identity are excluded.
func ConversationRequestHash(payload ConversationHashPayload) (string, error) {
	object := map[string]any{
		"op":             payload.Op,
		"kind":           payload.Kind,
		"subject":        payload.Subject,
		"body":           payload.Body,
		"forwardToEmail": payload.ForwardToEmail,
	}
	switch payload.Op {
	case "audience_message":
		if payload.AudienceID == "" {
			return "", errors.New("audience_message requires audienceId")
		}
		object["audienceId"] = payload.AudienceID
		if payload.GroupID != "" || payload.ThreadID != "" || payload.RootMessageID != "" ||
			payload.ReplyToMessageID != nil || payload.Label != nil || len(payload.Recipients) > 0 {
			return "", errors.New("audience_message has invalid target fields")
		}
	case "group_message":
		if payload.GroupID == "" {
			return "", errors.New("group_message requires groupId")
		}
		object["groupId"] = payload.GroupID
		if payload.AudienceID != "" || payload.ThreadID != "" || payload.RootMessageID != "" || payload.ReplyToMessageID != nil {
			return "", errors.New("group_message has invalid target fields")
		}
		if len(payload.Recipients) > 0 {
			return "", errors.New("group_message does not accept recipients")
		}
	case "thread_create_root":
		if payload.RootMessageID == "" {
			return "", errors.New("thread_create_root requires rootMessageId")
		}
		object["rootMessageId"] = payload.RootMessageID
		if payload.AudienceID != "" || payload.GroupID != "" || payload.ThreadID != "" || payload.ReplyToMessageID != nil {
			return "", errors.New("thread_create_root has invalid target fields")
		}
	case "thread_create_standalone":
		if payload.AudienceID != "" || payload.GroupID != "" || payload.ThreadID != "" || payload.RootMessageID != "" ||
			payload.ReplyToMessageID != nil {
			return "", errors.New("thread_create_standalone has no target")
		}
		if len(payload.Recipients) == 0 {
			return "", errors.New("thread_create_standalone requires recipients")
		}
	case "thread_reply":
		if payload.ThreadID == "" {
			return "", errors.New("thread_reply requires threadId")
		}
		object["threadId"] = payload.ThreadID
		if payload.AudienceID != "" || payload.GroupID != "" || payload.RootMessageID != "" || payload.Label != nil {
			return "", errors.New("thread_reply has invalid target fields")
		}
	default:
		return "", fmt.Errorf("unknown conversation op %q", payload.Op)
	}
	if payload.Label != nil {
		object["label"] = *payload.Label
	}
	if len(payload.Recipients) > 0 {
		recipients := append([]string(nil), payload.Recipients...)
		sort.Strings(recipients)
		values := make([]any, len(recipients))
		for i, recipient := range recipients {
			values[i] = recipient
		}
		object["recipients"] = values
	}
	if payload.ReplyToMessageID != nil {
		object["replyToMessageId"] = *payload.ReplyToMessageID
	}
	if len(payload.Data) > 0 {
		trimmed := bytes.TrimSpace(payload.Data)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			canonical, err := CanonicalizeDataJSON(trimmed)
			if err != nil {
				return "", err
			}
			value, err := decodeCanonicalInput(canonical)
			if err != nil {
				return "", err
			}
			object["data"] = value
		}
	}
	if payload.ActionURL != "" {
		object["actionUrl"] = payload.ActionURL
	}
	if payload.SourceRef != "" {
		object["sourceRef"] = payload.SourceRef
	}
	var canonical bytes.Buffer
	if err := writeCanonicalJSON(&canonical, object); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte("v2:" + canonical.String()))
	return hex.EncodeToString(sum[:]), nil
}
