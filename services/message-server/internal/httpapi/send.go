package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"unicode"
	"unicode/utf8"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

// visibleString reports whether value is 1..max visible code points: valid
// UTF-8 with no whitespace or control/format characters.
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

func runeLenBetween(value string, minRunes, maxRunes int) bool {
	if !utf8.ValidString(value) {
		return false
	}
	count := utf8.RuneCountInString(value)
	return count >= minRunes && count <= maxRunes
}

func validHTTPURL(raw string, maxRunes int) bool {
	if raw == "" || !runeLenBetween(raw, 1, maxRunes) {
		return false
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

// parseEnvelopeContent validates the opaque outer envelope and routing
// metadata. It never parses decoded envelope bytes.
func parseEnvelopeContent(fields map[string]json.RawMessage,
	allowSenderDisplayName bool,
) (store.ConversationContent, string, error) {
	key, err := requiredStringField(fields, "idempotencyKey")
	if err != nil {
		return store.ConversationContent{}, "", err
	}
	if !visibleString(key, 128) || utf8.RuneCountInString(key) < 8 {
		return store.ConversationContent{}, "", apierr.New(400, "invalid_request")
	}
	protection, err := requiredStringField(fields, "contentProtection")
	if err != nil {
		return store.ConversationContent{}, "", err
	}
	if protection != store.ContentProtectionE2EE &&
		protection != store.ContentProtectionManaged &&
		protection != store.ContentProtectionPlaintext {
		return store.ConversationContent{}, "", store.ErrContentProtectionUnsupported
	}
	envelope, err := requiredStringField(fields, "contentEnvelope")
	if err != nil {
		return store.ConversationContent{}, "", err
	}
	if err := store.ValidateContentEnvelope(envelope); err != nil {
		return store.ConversationContent{}, "", err
	}
	notificationPath, err := optionalStringField(fields, "notificationPath")
	if err != nil {
		return store.ConversationContent{}, "", err
	}
	if notificationPath != nil {
		if err := store.ValidateNotificationPath(*notificationPath); err != nil {
			return store.ConversationContent{}, "", err
		}
	}
	var senderDisplayName *string
	if allowSenderDisplayName {
		raw, err := optionalStringField(fields, "senderDisplayName")
		if err != nil {
			return store.ConversationContent{}, "", err
		}
		if raw != nil {
			clean, err := store.ValidateSenderDisplayName(*raw)
			if err != nil {
				return store.ConversationContent{}, "", err
			}
			senderDisplayName = &clean
		}
	}
	content := store.ConversationContent{
		ContentProtection: protection,
		ContentEnvelope:   envelope,
		NotificationPath:  notificationPath,
		SenderDisplayName: senderDisplayName,
	}
	return content, key, nil
}

func computeMessageHash(payload store.MessageSendHashPayload) (string, error) {
	hash, err := store.MessageSendRequestHash(payload)
	if err != nil {
		return "", apierr.New(400, "invalid_request")
	}
	return hash, nil
}

func (s *Server) sendServiceMessage(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "sourceApp", "recipients", "idempotencyKey",
		"contentProtection", "contentEnvelope", "notificationPath"); err != nil {
		return err
	}
	sourceApp, err := requiredStringField(fields, "sourceApp")
	if err != nil || !visibleString(sourceApp, 128) {
		return apierr.New(400, "invalid_request")
	}
	rawRecipients, present := fields["recipients"]
	if !present {
		return apierr.New(400, "invalid_request")
	}
	recipients, err := stringArrayField(rawRecipients)
	if err != nil || len(recipients) < 1 || len(recipients) > 100 {
		return apierr.New(400, "invalid_request")
	}
	seen := map[string]bool{}
	for _, recipient := range recipients {
		if !visibleString(recipient, 128) || seen[recipient] {
			return apierr.New(400, "invalid_request")
		}
		seen[recipient] = true
	}
	content, key, err := parseEnvelopeContent(fields, false)
	if err != nil {
		return err
	}
	if content.ContentProtection != store.ContentProtectionPlaintext {
		return store.ErrContentProtectionUnsupported
	}
	hash, err := computeMessageHash(store.MessageSendHashPayload{
		SourceApp:         sourceApp,
		Recipients:        recipients,
		ContentProtection: content.ContentProtection,
		ContentEnvelope:   content.ContentEnvelope,
		NotificationPath:  content.NotificationPath,
	})
	if err != nil {
		return err
	}
	principal := "service:" + sourceApp
	if err := s.acquireSend(r.Context(), principal); err != nil {
		return err
	}
	result, err := s.db.SendMessage(r.Context(), store.SendInput{
		SourceApp:         sourceApp,
		SenderPrincipal:   principal,
		SenderKind:        store.SenderKindService,
		ContentProtection: content.ContentProtection,
		ContentEnvelope:   content.ContentEnvelope,
		NotificationPath:  content.NotificationPath,
		RequestHash:       hash,
		IdempotencyKey:    key,
		Recipients:        recipients,
		EmailEnabled:      s.cfg.SMTP.Enabled(),
		Now:               s.nowUnix(),
	})
	if err != nil {
		return err
	}
	status := http.StatusCreated
	if result.Replay {
		status = http.StatusOK
	}
	deliveries := result.Deliveries
	if deliveries == nil {
		deliveries = []store.Delivery{}
	}
	s.writeJSON(w, status, sendResponse{
		Message:          *result.Message,
		Deliveries:       deliveries,
		IdempotentReplay: result.Replay,
	})
	return nil
}

func (s *Server) sendGrant(r *http.Request) (*authcap.SendGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header)
	if err != nil {
		return nil, err
	}
	return s.verifier.VerifySend(r.Context(), tokenValue)
}
