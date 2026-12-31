// Package authcap is speech's capability verifier wrapper. It delegates the
// shared verification pipeline to services/go-authkit/verifier and retains only speech's
// purpose allowlists, grant extraction, and error envelopes. It never signs
// tokens and never stores private keys.
package authcap

import (
	"context"
	"errors"
	"net/http"
	"time"

	authkitcontract "github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
	authkitverifier "github.com/rwgriffithv/web-deploy-env/services/go-authkit/verifier"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
)

var (
	// ErrRequired means the request carried no capability.
	ErrRequired = errors.New("capability required")
	// ErrInvalid covers every malformed, expired, or otherwise rejected token.
	ErrInvalid = errors.New("invalid capability")
	// ErrUnavailable means auth could not be reached and no usable cache
	// exists.
	ErrUnavailable = errors.New("auth unavailable")
)

// Options configures the verifier. Config.Load validates URL syntax; New
// delegates required-value, contract, schema, skew, and identity validation to
// the shared verifier. Contract and Audience are explicit so the accepted
// purposes and audience match this process's exposed deployment contract.
type Options struct {
	Contract       authkitcontract.Contract
	AuthServiceURL string
	JWKSURL        string
	Audience       string
	ClockSkew      time.Duration
	HTTPClient     *http.Client
	Now            func() time.Time
}

// Verifier verifies capability JWTs for the speech service.
type Verifier struct {
	verifier *authkitverifier.Verifier
}

// New builds a verifier. It performs no network I/O; issuer discovery and key
// loading happen lazily on the first capability request.
func New(options Options) (*Verifier, error) {
	inner, err := authkitverifier.New(authkitverifier.Options{
		Contract:       options.Contract,
		Audience:       options.Audience,
		AuthServiceURL: options.AuthServiceURL,
		JWKSURL:        options.JWKSURL,
		ClockSkew:      options.ClockSkew,
		HTTPClient:     options.HTTPClient,
		Now:            options.Now,
	})
	if err != nil {
		return nil, err
	}
	return &Verifier{verifier: inner}, nil
}

func mapVerifyError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, authkitverifier.ErrUnavailable) {
		return ErrUnavailable
	}
	return ErrInvalid
}

// StreamGrant is a verified recognition capability (speech_stt,
// speech_interrupt, or speech_phrases).
type StreamGrant struct {
	Purpose           string
	MaxSessionSeconds int
	PhraseProfile     string
	JTI               string
	Subject           string
	ClientID          string
	SessionID         string
	IssuedAt          int64
	ExpiresAt         int64
}

// SessionMinted reports whether the grant came from a signed-in session. Auth
// mints session capabilities with a non-empty sid and a user: subject; service
// capabilities have an empty sid and a client: subject.
func (g *StreamGrant) SessionMinted() bool { return g.SessionID != "" }

// SynthesisGrant is a verified speech_tts capability.
type SynthesisGrant struct {
	MaxChars    int
	MaxRequests int
	JTI         string
	Subject     string
	ClientID    string
	SessionID   string
	IssuedAt    int64
	ExpiresAt   int64
}

// SessionMinted reports whether the grant came from a signed-in session.
func (g *SynthesisGrant) SessionMinted() bool { return g.SessionID != "" }

// VerifyStream verifies a recognition capability against the configured
// contract and speech's stream purpose allowlist.
func (v *Verifier) VerifyStream(ctx context.Context, token string) (*StreamGrant, error) {
	claims, err := v.verifier.Verify(ctx, token,
		authcontract.PurposeSTT,
		authcontract.PurposeInterrupt,
		authcontract.PurposePhrases,
	)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	if claims == nil || !authcontract.IsStreamPurpose(claims.Purpose) {
		return nil, ErrInvalid
	}
	return streamGrant(claims, claims.Purpose)
}

// VerifySynthesis verifies a speech_tts capability against the configured
// contract.
func (v *Verifier) VerifySynthesis(ctx context.Context, token string) (*SynthesisGrant, error) {
	claims, err := v.verifier.Verify(ctx, token, authcontract.PurposeTTS)
	if err != nil {
		return nil, mapVerifyError(err)
	}
	if claims == nil || claims.Purpose != authcontract.PurposeTTS {
		return nil, ErrInvalid
	}
	return synthesisGrant(claims)
}

func intClaim(claims map[string]any, name string) (int, bool) {
	number, ok := claims[name].(float64)
	if !ok || number < 0 || number > float64(1<<31-1) {
		return 0, false
	}
	return int(number), true
}

func streamGrant(claims *authkitjwt.Claims, purpose string) (*StreamGrant, error) {
	maxSession, ok := intClaim(claims.Claims, "max_session_seconds")
	if !ok {
		return nil, ErrInvalid
	}
	grant := &StreamGrant{
		Purpose:           purpose,
		MaxSessionSeconds: maxSession,
		JTI:               claims.JTI,
		Subject:           claims.Subject,
		ClientID:          claims.ClientID,
		SessionID:         claims.SessionID,
		IssuedAt:          claims.IssuedAt,
		ExpiresAt:         claims.ExpiresAt,
	}
	if purpose == authcontract.PurposeInterrupt || purpose == authcontract.PurposePhrases {
		profile, ok := claims.Claims["phrase_profile"].(string)
		if !ok || profile == "" {
			return nil, ErrInvalid
		}
		grant.PhraseProfile = profile
	}
	return grant, nil
}

func synthesisGrant(claims *authkitjwt.Claims) (*SynthesisGrant, error) {
	maxChars, ok := intClaim(claims.Claims, "max_chars")
	if !ok {
		return nil, ErrInvalid
	}
	maxRequests, ok := intClaim(claims.Claims, "max_requests")
	if !ok {
		return nil, ErrInvalid
	}
	return &SynthesisGrant{
		MaxChars:    maxChars,
		MaxRequests: maxRequests,
		JTI:         claims.JTI,
		Subject:     claims.Subject,
		ClientID:    claims.ClientID,
		SessionID:   claims.SessionID,
		IssuedAt:    claims.IssuedAt,
		ExpiresAt:   claims.ExpiresAt,
	}, nil
}
