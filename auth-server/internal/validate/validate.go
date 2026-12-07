// Package validate parses request bodies with the same rules and error
// codes as the TypeScript service.
package validate

import (
	"regexp"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/auth-server/internal/apierr"
)

var (
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9._@+-]{3,254}$`)
	purposePattern  = regexp.MustCompile(`^[a-z][a-z0-9_]{2,63}$`)
)

// BodyRecord requires a JSON object body.
func BodyRecord(body any) (map[string]any, error) {
	record, ok := body.(map[string]any)
	if !ok || record == nil {
		return nil, apierr.New(400, "body_required")
	}
	return record, nil
}

func RequireString(body map[string]any, field string, maxLength int) (string, error) {
	value, ok := body[field].(string)
	if !ok || strings.TrimSpace(value) == "" {
		return "", apierr.Required(field)
	}
	if len(value) > maxLength {
		return "", apierr.TooLong(field)
	}
	return value, nil
}

// RequireUsername accepts email-shaped values: username is the only login
// identifier.
func RequireUsername(body map[string]any) (string, error) {
	raw, err := RequireString(body, "username", 254)
	if err != nil {
		return "", err
	}
	username := strings.TrimSpace(raw)
	if !usernamePattern.MatchString(username) {
		return "", apierr.New(400, "invalid_username")
	}
	return username, nil
}

func RequirePassword(body map[string]any, field string, minLength int) (string, error) {
	value, ok := body[field].(string)
	if !ok || value == "" {
		return "", apierr.Required(field)
	}
	if len(value) > 1024 {
		return "", apierr.TooLong(field)
	}
	if len(value) < minLength {
		return "", apierr.New(400, "password_too_short")
	}
	return value, nil
}

// RequirePurpose accepts app-defined labels and enforces only their format;
// the meaning is the app's.
func RequirePurpose(body map[string]any) (string, error) {
	raw, err := RequireString(body, "purpose", 64)
	if err != nil {
		return "", err
	}
	purpose := strings.TrimSpace(raw)
	if !purposePattern.MatchString(purpose) {
		return "", apierr.New(400, "invalid_purpose")
	}
	return purpose, nil
}
