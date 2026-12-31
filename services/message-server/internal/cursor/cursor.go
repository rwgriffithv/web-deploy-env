// Package cursor seals and opens pagination cursors. Every cursor is an
// AES-256-GCM envelope over a small strict JSON payload, bound to its route
// (and message id for outbox lists) through the AEAD additional data.
package cursor

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxLength is the service-side cursor bound in bytes. Sealed cursors for
	// every route fit the parent application's 1024-character opaque bound.
	MaxLength = 2048

	keySize        = 32
	payloadVersion = 1

	hkdfSalt = "web-deploy-env/services/message-server/cursor/salt/v1"
	hkdfInfo = "web-deploy-env/services/message-server/cursor/key/v1"
)

// Route bindings. Outbox lists use distinct routes so a cursor minted for one
// list can never be replayed against the other.
const (
	RouteInbox                 = "inbox"
	RouteOutbox                = "outbox"
	RouteOutboxDeliveries      = "outbox_deliveries"
	RouteGroups                = "groups"
	RouteGroupMembers          = "group_members"
	RouteGroupMessages         = "group_messages"
	RouteThreadMessages        = "thread_messages"
	RouteThreadParticipants    = "thread_participants"
	RouteAdminFanout           = "admin_fanout"
	RouteAdminModerationEvents = "admin_moderation_events"
	RouteAdminEmailJobs        = "admin_email_jobs"
)

// ErrInvalid reports any malformed, tampered, expired, or route-mismatched
// cursor. Callers map it to invalid_cursor without distinguishing causes.
var ErrInvalid = errors.New("invalid cursor")

var (
	createdRoutes = map[string]bool{
		RouteOutbox:      true,
		RouteGroups:      true,
		RouteAdminFanout: true,
	}
	seqRoutes = map[string]bool{
		RouteGroupMessages:         true,
		RouteThreadMessages:        true,
		RouteAdminModerationEvents: true,
	}
	authSubRoutes = map[string]bool{
		RouteGroupMembers:       true,
		RouteThreadParticipants: true,
	}
	outboxRoutes = map[string]bool{
		RouteOutboxDeliveries: true,
	}
	emailJobStates = map[string]bool{
		"failed":  true,
		"skipped": true,
		"pending": true,
		"sending": true,
		"sent":    true,
		"all":     true,
	}
)

// DeriveKey derives the 32-byte cursor key from the cursor secret with
// HKDF-SHA256 and a fixed domain salt/info. A blank or short secret fails
// closed at this boundary.
func DeriveKey(secret string) ([]byte, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, errors.New("cursor secret is required")
	}
	if len(secret) < 32 {
		return nil, errors.New("cursor secret must be at least 32 bytes")
	}
	return hkdf.Key(sha256.New, []byte(secret), []byte(hkdfSalt), hkdfInfo, keySize)
}

// Codec seals and opens route-bound cursors with an injected AES-256 key.
type Codec struct {
	aead cipher.AEAD
}

// New builds a codec from a 32-byte key.
func New(key []byte) (*Codec, error) {
	if len(key) != keySize {
		return nil, errors.New("cursor key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Codec{aead: aead}, nil
}

// CreatedPosition is the keyset position for created-at lists.
type CreatedPosition struct {
	CreatedAt int64
	ID        string
}

// payload is the strict JSON shape sealed inside the envelope. Pointer fields
// distinguish missing/null keys from zero values; each route accepts exactly
// its own subset.
type payload struct {
	Version   int     `json:"v"`
	Route     string  `json:"route"`
	Seq       *int64  `json:"seq,omitempty"`
	MessageID *string `json:"messageId,omitempty"`
	AuthSub   *string `json:"authSub,omitempty"`
	CreatedAt *int64  `json:"createdAt,omitempty"`
	UpdatedAt *int64  `json:"updatedAt,omitempty"`
	ID        *string `json:"id,omitempty"`
}

// UpdatedPosition is the keyset position for updated-at descending lists.
type UpdatedPosition struct {
	UpdatedAt int64
	ID        string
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

func cursorAAD(route, messageID string) []byte {
	if messageID == "" {
		return []byte(route)
	}
	return []byte(route + "\x00" + messageID)
}

func (c *Codec) seal(route, messageID string, body payload) (string, error) {
	body.Version = payloadVersion
	body.Route = route
	plain, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, plain, cursorAAD(route, messageID))
	encoded := base64.RawURLEncoding.EncodeToString(sealed)
	if len(encoded) > MaxLength {
		return "", ErrInvalid
	}
	return encoded, nil
}

func (c *Codec) open(route, messageID, raw string) (*payload, error) {
	if raw == "" || len(raw) > MaxLength {
		return nil, ErrInvalid
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return nil, ErrInvalid
	}
	// Re-encoding enforces the canonical form (zero trailing bits and no
	// ignored newlines), matching the documented base64url contract.
	if base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return nil, ErrInvalid
	}
	nonceSize := c.aead.NonceSize()
	if len(decoded) < nonceSize+c.aead.Overhead() {
		return nil, ErrInvalid
	}
	plain, err := c.aead.Open(nil, decoded[:nonceSize], decoded[nonceSize:], cursorAAD(route, messageID))
	if err != nil {
		return nil, ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	var body payload
	if err := decoder.Decode(&body); err != nil {
		return nil, ErrInvalid
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, ErrInvalid
	}
	if body.Version != payloadVersion || body.Route != route {
		return nil, ErrInvalid
	}
	return &body, nil
}

// SealInbox encodes the newest-first inbox position (last delivery seq).
func (c *Codec) SealInbox(seq int64) (string, error) {
	if seq <= 0 {
		return "", ErrInvalid
	}
	return c.seal(RouteInbox, "", payload{Seq: &seq})
}

// OpenInbox validates and opens an inbox cursor.
func (c *Codec) OpenInbox(raw string) (int64, error) {
	body, err := c.open(RouteInbox, "", raw)
	if err != nil {
		return 0, err
	}
	if body.Seq == nil || *body.Seq <= 0 || body.MessageID != nil ||
		body.AuthSub != nil || body.CreatedAt != nil || body.UpdatedAt != nil || body.ID != nil {
		return 0, ErrInvalid
	}
	return *body.Seq, nil
}

// SealSeq encodes a group/thread message seq page position bound to its route.
func (c *Codec) SealSeq(route string, seq int64) (string, error) {
	if !seqRoutes[route] || seq <= 0 {
		return "", ErrInvalid
	}
	return c.seal(route, "", payload{Seq: &seq})
}

// OpenSeq validates and opens a route-bound message seq cursor.
func (c *Codec) OpenSeq(route, raw string) (int64, error) {
	if !seqRoutes[route] {
		return 0, ErrInvalid
	}
	body, err := c.open(route, "", raw)
	if err != nil {
		return 0, err
	}
	if body.Seq == nil || *body.Seq <= 0 || body.MessageID != nil ||
		body.AuthSub != nil || body.CreatedAt != nil || body.UpdatedAt != nil || body.ID != nil {
		return 0, ErrInvalid
	}
	return *body.Seq, nil
}

// SealOutbox encodes an outbox delivery or email-job page position bound to
// the route and owning message id.
func (c *Codec) SealOutbox(route, messageID string, seq int64) (string, error) {
	if !outboxRoutes[route] || !visibleString(messageID, 128) || seq <= 0 {
		return "", ErrInvalid
	}
	return c.seal(route, messageID, payload{Seq: &seq, MessageID: &messageID})
}

// OpenOutbox validates and opens an outbox cursor for the route and message.
func (c *Codec) OpenOutbox(route, messageID, raw string) (int64, error) {
	if !outboxRoutes[route] || !visibleString(messageID, 128) {
		return 0, ErrInvalid
	}
	body, err := c.open(route, messageID, raw)
	if err != nil {
		return 0, err
	}
	if body.Seq == nil || *body.Seq <= 0 || body.MessageID == nil ||
		*body.MessageID != messageID || body.AuthSub != nil ||
		body.CreatedAt != nil || body.UpdatedAt != nil || body.ID != nil {
		return 0, ErrInvalid
	}
	return *body.Seq, nil
}

// SealCreated encodes a created-at keyset position for one created-at route.
func (c *Codec) SealCreated(route string, position CreatedPosition) (string, error) {
	if !createdRoutes[route] || position.CreatedAt <= 0 || !visibleString(position.ID, 128) {
		return "", ErrInvalid
	}
	return c.seal(route, "", payload{
		CreatedAt: &position.CreatedAt,
		ID:        &position.ID,
	})
}

// OpenCreated validates and opens a created-at cursor for one route.
func (c *Codec) OpenCreated(route, raw string) (CreatedPosition, error) {
	if !createdRoutes[route] {
		return CreatedPosition{}, ErrInvalid
	}
	body, err := c.open(route, "", raw)
	if err != nil {
		return CreatedPosition{}, err
	}
	if body.CreatedAt == nil || *body.CreatedAt <= 0 ||
		body.ID == nil || !visibleString(*body.ID, 128) ||
		body.Seq != nil || body.MessageID != nil || body.AuthSub != nil ||
		body.UpdatedAt != nil {
		return CreatedPosition{}, ErrInvalid
	}
	return CreatedPosition{CreatedAt: *body.CreatedAt, ID: *body.ID}, nil
}

// SealEmailJobs encodes an updated-at keyset position bound to the admin email
// list route and its state filter.
func (c *Codec) SealEmailJobs(state string, position UpdatedPosition) (string, error) {
	if !emailJobStates[state] || position.UpdatedAt < 0 || !visibleString(position.ID, 128) {
		return "", ErrInvalid
	}
	return c.seal(RouteAdminEmailJobs, state, payload{
		UpdatedAt: &position.UpdatedAt,
		ID:        &position.ID,
	})
}

// OpenEmailJobs validates and opens an admin email list cursor for the same
// route and state filter.
func (c *Codec) OpenEmailJobs(state, raw string) (UpdatedPosition, error) {
	if !emailJobStates[state] {
		return UpdatedPosition{}, ErrInvalid
	}
	body, err := c.open(RouteAdminEmailJobs, state, raw)
	if err != nil {
		return UpdatedPosition{}, err
	}
	if body.UpdatedAt == nil || *body.UpdatedAt < 0 ||
		body.ID == nil || !visibleString(*body.ID, 128) ||
		body.Seq != nil || body.MessageID != nil || body.AuthSub != nil ||
		body.CreatedAt != nil {
		return UpdatedPosition{}, ErrInvalid
	}
	return UpdatedPosition{UpdatedAt: *body.UpdatedAt, ID: *body.ID}, nil
}

// SealAuthSub encodes an alphabetical directory position for one route.
func (c *Codec) SealAuthSub(route, authSub string) (string, error) {
	if !authSubRoutes[route] || !visibleString(authSub, 128) {
		return "", ErrInvalid
	}
	return c.seal(route, "", payload{AuthSub: &authSub})
}

// OpenAuthSub validates and opens a directory cursor for one route.
func (c *Codec) OpenAuthSub(route, raw string) (string, error) {
	if !authSubRoutes[route] {
		return "", ErrInvalid
	}
	body, err := c.open(route, "", raw)
	if err != nil {
		return "", err
	}
	if body.AuthSub == nil || !visibleString(*body.AuthSub, 128) ||
		body.Seq != nil || body.MessageID != nil || body.CreatedAt != nil ||
		body.UpdatedAt != nil || body.ID != nil {
		return "", ErrInvalid
	}
	return *body.AuthSub, nil
}
