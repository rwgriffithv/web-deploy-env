package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/mail"
	"net/url"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func validEmailAddress(raw string) bool {
	if len(raw) < 3 || len(raw) > 254 || strings.ContainsAny(raw, "\r\n") {
		return false
	}
	parsed, err := mail.ParseAddress(raw)
	return err == nil && parsed.Name == "" && parsed.Address == raw
}

func (s *Server) addresses(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		return apierr.New(404, "not_found")
	}
	grant, err := s.addressGrant(r)
	if err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
			return err
		}
		address, err := s.db.GetAddress(r.Context(), grant.AuthSub)
		if err != nil {
			return err
		}
		response := addressResponse{}
		if address != nil {
			value := address.Address
			response.Address = &value
			response.Verified = address.VerifiedAt != nil
		}
		s.writeJSON(w, http.StatusOK, response)
		return nil
	}
	if err := s.acquire(r.Context(), "address", grant.Principal); err != nil {
		return err
	}
	if r.Method == http.MethodDelete {
		if err := requireEmptyBody(w, r); err != nil {
			return err
		}
		if _, err := s.db.RemoveAddress(r.Context(), grant.AuthSub); err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, successResponse{Success: true})
		return nil
	}

	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "address", "verificationUrl"); err != nil {
		return err
	}
	address, err := requiredStringField(fields, "address")
	if err != nil {
		return err
	}
	verificationURL, err := requiredStringField(fields, "verificationUrl")
	if err != nil {
		return err
	}
	if !validEmailAddress(address) || !validHTTPURL(verificationURL, 2048) {
		return apierr.New(400, "invalid_request")
	}
	parsedBase, _ := url.Parse(verificationURL)
	if !s.cfg.SMTP.Enabled() {
		return apierr.New(409, "email_disabled")
	}
	if config.URLOrigin(parsedBase) != s.cfg.PublicOrigin {
		return apierr.New(400, "invalid_request")
	}

	rawToken := make([]byte, 32)
	if _, err := rand.Read(rawToken); err != nil {
		return err
	}
	tokenValue := base64.RawURLEncoding.EncodeToString(rawToken)
	hash := sha256.Sum256([]byte(tokenValue))
	tokenHash := hex.EncodeToString(hash[:])
	query := parsedBase.Query()
	query.Set("token", tokenValue)
	parsedBase.RawQuery = query.Encode()
	verification := parsedBase.String()

	now := s.nowUnix()
	if _, _, err := s.db.UpsertAddressAndEnqueueVerification(r.Context(), store.AddressUpsertInput{
		AuthSub:          grant.AuthSub,
		Address:          address,
		VerificationHash: tokenHash,
		VerificationURL:  verification,
		Now:              now,
		ExpiresAt:        now + 3600,
		CooldownSeconds:  s.settings.Get("verification_resend_cooldown_seconds"),
	}); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}

func (s *Server) confirmAddress(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	grant, err := s.addressGrant(r)
	if err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "token"); err != nil {
		return err
	}
	tokenValue, err := requiredStringField(fields, "token")
	if err != nil || tokenValue == "" || len(tokenValue) > 1024 {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquire(r.Context(), "address", grant.Principal); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(tokenValue))
	if ok, err := s.db.ConfirmAddress(r.Context(), grant.AuthSub, hex.EncodeToString(sum[:]), s.nowUnix()); err != nil {
		return err
	} else if !ok {
		return store.ErrInvalidVerification
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}

func parsePreferenceMuteArray(fields map[string]json.RawMessage, key string) ([]string, error) {
	raw, present := fields[key]
	if !present {
		return nil, apierr.New(400, "invalid_request")
	}
	values, err := stringArrayField(raw)
	if err != nil {
		return nil, err
	}
	return values, nil
}

func (s *Server) preferences(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		return apierr.New(404, "not_found")
	}
	grant, err := s.addressGrant(r)
	if err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
			return err
		}
		prefs, err := s.db.GetNotificationPreferences(r.Context(), grant.AuthSub)
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, preferencesResponse{Success: true, Preferences: prefs})
		return nil
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "direct", "group", "thread",
		"mutedDirect", "mutedGroup", "mutedThread"); err != nil {
		return err
	}
	direct, err := requiredBoolField(fields, "direct")
	if err != nil {
		return err
	}
	group, err := requiredBoolField(fields, "group")
	if err != nil {
		return err
	}
	thread, err := requiredBoolField(fields, "thread")
	if err != nil {
		return err
	}
	mutedDirect, err := parsePreferenceMuteArray(fields, "mutedDirect")
	if err != nil {
		return err
	}
	mutedGroup, err := parsePreferenceMuteArray(fields, "mutedGroup")
	if err != nil {
		return err
	}
	mutedThread, err := parsePreferenceMuteArray(fields, "mutedThread")
	if err != nil {
		return err
	}
	if err := s.acquire(r.Context(), "address", grant.Principal); err != nil {
		return err
	}
	stored, err := s.db.PutNotificationPreferences(r.Context(), grant.AuthSub, store.NotificationPreferences{
		Direct:      direct,
		Group:       group,
		Thread:      thread,
		MutedDirect: mutedDirect,
		MutedGroup:  mutedGroup,
		MutedThread: mutedThread,
	}, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, preferencesResponse{Success: true, Preferences: stored})
	return nil
}
