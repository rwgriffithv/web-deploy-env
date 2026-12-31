package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/protocol"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/testdb"
)

func newProfileService(t *testing.T) *profiles.Service {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{URL: testdb.DSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	service, err := profiles.New(db)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func putProfile(t *testing.T, service *profiles.Service, id string, enabled bool, phraseList ...string) {
	t.Helper()
	if len(phraseList) == 0 {
		phraseList = []string{"stop"}
	}
	if _, err := service.Put(context.Background(), id, profiles.Input{
		Label:   "Test",
		Enabled: &enabled,
		Phrases: phraseList,
	}); err != nil {
		t.Fatalf("put profile %q: %v", id, err)
	}
}

func claimedGrant(purpose, profile string) *authcap.StreamGrant {
	return &authcap.StreamGrant{Purpose: purpose, PhraseProfile: profile}
}

func TestResolveStreamProfiles(t *testing.T) {
	cases := []struct {
		name            string
		setup           func(*testing.T, *profiles.Service)
		grants          []*authcap.StreamGrant
		wantCode        protocol.ErrorCode
		wantPurpose     string
		wantFailureID   string
		wantInterruptID string
		wantPhrasesID   string
	}{
		{
			name: "valid distinct profiles",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "interrupt", true, "stop")
				putProfile(t, s, "commands", true, "next song")
			},
			grants: []*authcap.StreamGrant{
				claimedGrant(authcontract.PurposeInterrupt, "interrupt"),
				claimedGrant(authcontract.PurposePhrases, "commands"),
			},
			wantInterruptID: "interrupt",
			wantPhrasesID:   "commands",
		},
		{
			name: "interrupt profile disabled",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "interrupt", false, "stop")
				putProfile(t, s, "commands", true, "next song")
			},
			grants:        []*authcap.StreamGrant{claimedGrant(authcontract.PurposeInterrupt, "interrupt")},
			wantCode:      protocol.ErrorCodeProfileDisabled,
			wantPurpose:   authcontract.PurposeInterrupt,
			wantFailureID: "interrupt",
		},
		{
			name: "phrases profile disabled",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "commands", false, "next song")
				putProfile(t, s, "interrupt", true, "stop")
			},
			grants:        []*authcap.StreamGrant{claimedGrant(authcontract.PurposePhrases, "commands")},
			wantCode:      protocol.ErrorCodeProfileDisabled,
			wantPurpose:   authcontract.PurposePhrases,
			wantFailureID: "commands",
		},
		{
			name: "disabled wins over missing across grants",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "commands", false, "next song")
			},
			grants: []*authcap.StreamGrant{
				claimedGrant(authcontract.PurposeInterrupt, "missing"),
				claimedGrant(authcontract.PurposePhrases, "commands"),
			},
			wantCode:      protocol.ErrorCodeProfileDisabled,
			wantPurpose:   authcontract.PurposePhrases,
			wantFailureID: "commands",
		},
		{
			name: "missing interrupt with usable deployment",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "commands", true, "next song")
			},
			grants:        []*authcap.StreamGrant{claimedGrant(authcontract.PurposeInterrupt, "missing")},
			wantCode:      protocol.ErrorCodeUnknownPhraseProfile,
			wantPurpose:   authcontract.PurposeInterrupt,
			wantFailureID: "missing",
		},
		{
			name: "missing phrases with usable deployment",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "interrupt", true, "stop")
			},
			grants:        []*authcap.StreamGrant{claimedGrant(authcontract.PurposePhrases, "missing")},
			wantCode:      protocol.ErrorCodeUnknownPhraseProfile,
			wantPurpose:   authcontract.PurposePhrases,
			wantFailureID: "missing",
		},
		{
			name:          "missing with no profiles at all",
			setup:         func(*testing.T, *profiles.Service) {},
			grants:        []*authcap.StreamGrant{claimedGrant(authcontract.PurposeInterrupt, "missing")},
			wantCode:      protocol.ErrorCodeNoPhraseProfile,
			wantPurpose:   authcontract.PurposeInterrupt,
			wantFailureID: "missing",
		},
		{
			name: "only disabled profile with missing claim",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "off", false, "stop")
			},
			grants:        []*authcap.StreamGrant{claimedGrant(authcontract.PurposePhrases, "missing")},
			wantCode:      protocol.ErrorCodeNoPhraseProfile,
			wantPurpose:   authcontract.PurposePhrases,
			wantFailureID: "missing",
		},
		{
			name: "only disabled profile with its own claim is disabled",
			setup: func(t *testing.T, s *profiles.Service) {
				putProfile(t, s, "off", false, "stop")
			},
			grants:        []*authcap.StreamGrant{claimedGrant(authcontract.PurposePhrases, "off")},
			wantCode:      protocol.ErrorCodeProfileDisabled,
			wantPurpose:   authcontract.PurposePhrases,
			wantFailureID: "off",
		},
		{
			name:  "no phrase-bearing grants",
			setup: func(*testing.T, *profiles.Service) {},
			grants: []*authcap.StreamGrant{
				claimedGrant(authcontract.PurposeSTT, ""),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := newProfileService(t)
			tc.setup(t, service)
			server := &Server{profiles: service}
			interruptProfile, phrasesProfile, code, purpose, failureID := server.resolveStreamProfiles(tc.grants)
			if code != tc.wantCode || purpose != tc.wantPurpose || failureID != tc.wantFailureID {
				t.Fatalf("resolution = code=%q purpose=%q profile=%q, want code=%q purpose=%q profile=%q",
					code, purpose, failureID, tc.wantCode, tc.wantPurpose, tc.wantFailureID)
			}
			if code != "" {
				if interruptProfile != nil || phrasesProfile != nil {
					t.Fatalf("failed resolution returned snapshots: %+v %+v", interruptProfile, phrasesProfile)
				}
				return
			}
			if profileID(interruptProfile) != tc.wantInterruptID || profileID(phrasesProfile) != tc.wantPhrasesID {
				t.Fatalf("profiles = interrupt:%q phrases:%q, want %q/%q",
					profileID(interruptProfile), profileID(phrasesProfile), tc.wantInterruptID, tc.wantPhrasesID)
			}
		})
	}
}

func TestValidateStreamGrantsCapAndSet(t *testing.T) {
	base := func(purpose, jti string) *authcap.StreamGrant {
		return &authcap.StreamGrant{
			Purpose:   purpose,
			JTI:       jti,
			Subject:   "user:test",
			ClientID:  "client",
			SessionID: "session",
		}
	}
	three := []*authcap.StreamGrant{
		base(authcontract.PurposeSTT, "jti-stt"),
		base(authcontract.PurposeInterrupt, "jti-interrupt"),
		base(authcontract.PurposePhrases, "jti-phrases"),
	}
	if _, err := validateStreamGrants(three); err != nil {
		t.Fatalf("three distinct grants rejected: %v", err)
	}

	four := append(append([]*authcap.StreamGrant(nil), three...),
		base("speech_other", "jti-other"))
	duplicatePurpose := []*authcap.StreamGrant{
		base(authcontract.PurposeSTT, "jti-1"),
		base(authcontract.PurposeSTT, "jti-2"),
	}
	duplicateJTI := []*authcap.StreamGrant{
		base(authcontract.PurposeSTT, "jti-same"),
		base(authcontract.PurposePhrases, "jti-same"),
	}
	mismatch := []*authcap.StreamGrant{
		base(authcontract.PurposeSTT, "jti-1"),
		func() *authcap.StreamGrant {
			grant := base(authcontract.PurposePhrases, "jti-2")
			grant.SessionID = "other-session"
			return grant
		}(),
	}
	for name, grants := range map[string][]*authcap.StreamGrant{
		"four grants":       four,
		"duplicate purpose": duplicatePurpose,
		"duplicate jti":     duplicateJTI,
		"identity mismatch": mismatch,
		"empty":             nil,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := validateStreamGrants(grants)
			var apiErr *apiError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest ||
				apiErr.Code != "invalid_capability" {
				t.Fatalf("validateStreamGrants error = %v, want 400 invalid_capability", err)
			}
		})
	}
}

func TestStreamTokensCap(t *testing.T) {
	header := func(count int) string {
		value := "speech.v1"
		for i := 0; i < count; i++ {
			value += ", bearer.token" + string(rune('a'+i))
		}
		return value
	}
	request := func(count int) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/speech/recognition", nil)
		r.Header.Set("Sec-WebSocket-Protocol", header(count))
		return r
	}
	for _, count := range []int{1, 2, 3} {
		tokens, err := streamTokens(request(count))
		if err != nil || len(tokens) != count {
			t.Fatalf("streamTokens(%d) = %v, %v; want %d tokens", count, tokens, err, count)
		}
	}
	if _, err := streamTokens(request(4)); err == nil {
		t.Fatal("streamTokens accepted four bearers")
	}
}
