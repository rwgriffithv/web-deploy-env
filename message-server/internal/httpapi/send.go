package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"unicode"
	"unicode/utf8"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

var kindPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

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

type sendRequest struct {
	Recipients     *[]string       `json:"recipients"`
	Kind           *string         `json:"kind"`
	Subject        *string         `json:"subject"`
	Body           *string         `json:"body"`
	Data           json.RawMessage `json:"data"`
	ActionURL      *string         `json:"actionUrl"`
	SourceRef      *string         `json:"sourceRef"`
	IdempotencyKey *string         `json:"idempotencyKey"`
	ForwardToEmail *bool           `json:"forwardToEmail"`
	SourceApp      *string         `json:"sourceApp"`
}

type parsedSend struct {
	recipients     []string
	kind           string
	subject        string
	body           string
	data           []byte
	actionURL      *string
	sourceRef      *string
	idempotencyKey string
	forward        bool
	sourceApp      string
	payload        store.CanonicalSendPayload
	requestHash    string
}

func parseSendRequest(w http.ResponseWriter, r *http.Request, service bool) (*parsedSend, error) {
	var request sendRequest
	if err := decodeStrict(w, r, &request); err != nil {
		return nil, err
	}
	if request.Recipients == nil || request.Kind == nil || request.Subject == nil ||
		request.Body == nil || request.IdempotencyKey == nil {
		return nil, apierr.New(400, "invalid_request")
	}
	recipients := *request.Recipients
	if len(recipients) < 1 || len(recipients) > 100 {
		return nil, apierr.New(400, "invalid_request")
	}
	seen := make(map[string]struct{}, len(recipients))
	for _, recipient := range recipients {
		if !visibleString(recipient, 128) {
			return nil, apierr.New(400, "invalid_request")
		}
		if _, exists := seen[recipient]; exists {
			return nil, apierr.New(400, "invalid_request")
		}
		seen[recipient] = struct{}{}
	}
	kind := *request.Kind
	if !kindPattern.MatchString(kind) {
		return nil, apierr.New(400, "invalid_request")
	}
	subject := *request.Subject
	if !runeLenBetween(subject, 1, 200) {
		return nil, apierr.New(400, "invalid_request")
	}
	body := *request.Body
	if !runeLenBetween(body, 1, 65536) {
		return nil, apierr.New(400, "invalid_request")
	}
	key := *request.IdempotencyKey
	if !visibleString(key, 128) || utf8.RuneCountInString(key) < 8 {
		return nil, apierr.New(400, "invalid_request")
	}

	var data []byte
	trimmedData := bytes.TrimSpace(request.Data)
	if len(trimmedData) > 0 && string(trimmedData) != "null" {
		if len(trimmedData) > 16384 {
			return nil, apierr.New(400, "invalid_request")
		}
		canonical, err := store.CanonicalizeDataJSON(trimmedData)
		if err != nil || len(canonical) > 16384 {
			return nil, apierr.New(400, "invalid_request")
		}
		data = canonical
	}

	var actionURL *string
	if request.ActionURL != nil && *request.ActionURL != "" {
		value := *request.ActionURL
		if !validHTTPURL(value, 2048) {
			return nil, apierr.New(400, "invalid_request")
		}
		actionURL = &value
	}
	var sourceRef *string
	if request.SourceRef != nil && *request.SourceRef != "" {
		value := *request.SourceRef
		if !runeLenBetween(value, 1, 128) {
			return nil, apierr.New(400, "invalid_request")
		}
		sourceRef = &value
	}
	forward := false
	if request.ForwardToEmail != nil {
		forward = *request.ForwardToEmail
	}

	var sourceApp string
	if service {
		if request.SourceApp == nil || !visibleString(*request.SourceApp, 128) {
			return nil, apierr.New(400, "invalid_request")
		}
		sourceApp = *request.SourceApp
	} else if request.SourceApp != nil {
		// User routes derive source_app from the verified capability client_id
		// and never trust or accept a request field.
		return nil, apierr.New(400, "invalid_request")
	}

	actionValue := ""
	if actionURL != nil {
		actionValue = *actionURL
	}
	sourceRefValue := ""
	if sourceRef != nil {
		sourceRefValue = *sourceRef
	}
	payload := store.CanonicalSendPayload{
		Recipients:     append([]string(nil), recipients...),
		Kind:           kind,
		Subject:        subject,
		Body:           body,
		Data:           data,
		ActionURL:      actionValue,
		SourceRef:      sourceRefValue,
		ForwardToEmail: forward,
	}
	hash, err := store.RequestHash(payload)
	if err != nil {
		return nil, apierr.New(400, "invalid_request")
	}
	return &parsedSend{
		recipients:     recipients,
		kind:           kind,
		subject:        subject,
		body:           body,
		data:           data,
		actionURL:      actionURL,
		sourceRef:      sourceRef,
		idempotencyKey: key,
		forward:        forward,
		sourceApp:      sourceApp,
		payload:        payload,
		requestHash:    hash,
	}, nil
}

func (p *parsedSend) input(sourceApp, principal, senderKind string, senderAuthSub *string, emailEnabled bool, now int64) store.SendInput {
	var authSubCopy *string
	if senderAuthSub != nil {
		value := *senderAuthSub
		authSubCopy = &value
	}
	return store.SendInput{
		SourceApp:       sourceApp,
		SenderPrincipal: principal,
		SenderKind:      senderKind,
		SenderAuthSub:   authSubCopy,
		Kind:            p.kind,
		Subject:         p.subject,
		Body:            p.body,
		Data:            p.data,
		ActionURL:       p.actionURL,
		SourceRef:       p.sourceRef,
		RequestHash:     p.requestHash,
		IdempotencyKey:  p.idempotencyKey,
		Recipients:      p.recipients,
		ForwardToEmail:  p.forward,
		EmailEnabled:    emailEnabled,
		Now:             now,
	}
}

func (s *Server) sendCapabilityMessage(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	tokenValue, err := authcap.CapabilityFromHeader(r.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	grant, err := s.verifier.VerifySend(r.Context(), tokenValue)
	if err != nil {
		return err
	}
	parsed, err := parseSendRequest(w, r, false)
	if err != nil {
		return err
	}
	if len(parsed.recipients) > grant.MaxRecipients {
		return authcap.ErrScope
	}
	if err := s.acquireSend(w, grant.Principal); err != nil {
		return err
	}
	result, err := s.db.SendMessage(r.Context(), parsed.input(
		grant.SourceApp, grant.Principal, store.SenderKindUser, &grant.AuthSub,
		s.cfg.SMTP.Enabled(), s.nowUnix(),
	))
	if err != nil {
		return err
	}
	return s.writeSendResult(w, result)
}

func (s *Server) sendServiceMessage(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	parsed, err := parseSendRequest(w, r, true)
	if err != nil {
		return err
	}
	principal := "service:" + parsed.sourceApp
	if err := s.acquireSend(w, principal); err != nil {
		return err
	}
	result, err := s.db.SendMessage(r.Context(), parsed.input(
		parsed.sourceApp, principal, store.SenderKindService, nil,
		s.cfg.SMTP.Enabled(), s.nowUnix(),
	))
	if err != nil {
		return err
	}
	return s.writeSendResult(w, result)
}

func (s *Server) writeSendResult(w http.ResponseWriter, result *store.SendResult) error {
	deliveries := result.Deliveries
	if deliveries == nil {
		deliveries = []store.Delivery{}
	}
	status := http.StatusCreated
	if result.Replay {
		status = http.StatusOK
	}
	s.writeJSON(w, status, sendResponse{
		Message:          *result.Message,
		Deliveries:       deliveries,
		IdempotentReplay: result.Replay,
	})
	return nil
}
