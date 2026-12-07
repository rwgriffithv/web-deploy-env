// Package token mints and verifies the media service's credentials: upload
// grants, signed private-read URLs, and the shared service token.
package token

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
)

// UploadGrant authorizes one tus upload; the jti is claimed once in SQLite.
type UploadGrant struct {
	Purpose  string `json:"purpose"`
	Jti      string `json:"jti"`
	Exp      int64  `json:"exp"`
	MaxBytes int64  `json:"maxBytes"`
}

func encode(value []byte) string {
	return base64.RawURLEncoding.EncodeToString(value)
}

func hmacSum(secret, value string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func SafeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return hmac.Equal([]byte(a), []byte(b))
}

var bearerPattern = regexp.MustCompile(`^Bearer\s+(.+)$`)

func BearerToken(header string) string {
	match := bearerPattern.FindStringSubmatch(header)
	if match == nil {
		return ""
	}
	return match[1]
}

// RequireAPIToken authenticates the shared service token for the management API.
func RequireAPIToken(r *http.Request, configured string) error {
	if configured == "" {
		return ErrAPITokenNotConfigured
	}
	if !SafeEqual(BearerToken(r.Header.Get("Authorization")), configured) {
		return ErrUnauthorized
	}
	return nil
}

var (
	ErrAPITokenNotConfigured = apierr.New(503, "api_token_not_configured")
	ErrUnauthorized          = apierr.New(401, "unauthorized")
	ErrInvalidGrant          = apierr.New(401, "invalid_upload_grant")
	ErrGrantRequired         = apierr.New(401, "upload_grant_required")
)

func SignURLPath(secret, urlPath string, exp int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(urlPath + "\n" + strconv.FormatInt(exp, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

func VerifySignedURL(secret, urlPath string, exp int64, signature string, now time.Time) bool {
	if exp <= now.Unix() {
		return false
	}
	return SafeEqual(SignURLPath(secret, urlPath, exp), signature)
}

func CreateUploadGrant(secret string, maxBytes int64, ttl time.Duration, now time.Time) string {
	grant := UploadGrant{
		Purpose:  "upload",
		Jti:      randomHex(16),
		Exp:      now.Add(ttl).Unix(),
		MaxBytes: maxBytes,
	}
	payload, err := json.Marshal(grant)
	if err != nil {
		panic(err)
	}
	encoded := encode(payload)
	return encoded + "." + hmacSum(secret, encoded)
}

func VerifyUploadGrant(secret, raw string, now time.Time) (UploadGrant, error) {
	var grant UploadGrant
	parts := strings.Split(raw, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return grant, ErrInvalidGrant
	}
	if !SafeEqual(hmacSum(secret, parts[0]), parts[1]) {
		return grant, ErrInvalidGrant
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return grant, ErrInvalidGrant
	}
	if err := json.Unmarshal(payload, &grant); err != nil {
		return grant, ErrInvalidGrant
	}
	if grant.Purpose != "upload" || grant.Jti == "" || grant.Exp <= now.Unix() {
		return grant, ErrInvalidGrant
	}
	return grant, nil
}

var uploadPattern = regexp.MustCompile(`^Upload\s+(.+)$`)

func UploadGrantFromHeader(header, secret string) (UploadGrant, error) {
	match := uploadPattern.FindStringSubmatch(header)
	if match == nil {
		return UploadGrant{}, ErrGrantRequired
	}
	return VerifyUploadGrant(secret, match[1], time.Now())
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}
