package authcontract

import (
	"testing"

	authkitcap "github.com/rwgriffithv/web-deploy-env/go-authkit/capability"
)

func TestPurposeExposure(t *testing.T) {
	phase1 := Phase1Contract()
	if err := phase1.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := len(phase1.Purposes); got != 2 {
		t.Fatalf("Phase 1 purposes = %d, want 2", got)
	}
	if phase1.Purposes[0].Name != PurposeSTT || phase1.Purposes[1].Name != PurposeInterrupt {
		t.Fatalf("Phase 1 purposes = %+v", phase1.Purposes)
	}
	for _, purpose := range phase1.Purposes {
		if purpose.Name == PurposeTTS {
			t.Fatal("Phase 1 must not expose speech_tts")
		}
	}

	release := ReleaseContract()
	if err := release.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := len(release.Purposes); got != 3 {
		t.Fatalf("release purposes = %d, want 3", got)
	}
	want := []string{PurposeSTT, PurposeInterrupt, PurposeTTS}
	for i, purpose := range release.Purposes {
		if purpose.Name != want[i] {
			t.Fatalf("release purpose %d = %q, want %q", i, purpose.Name, want[i])
		}
	}
	if release.Audience != Audience || release.Version != Version {
		t.Fatalf("release contract = %+v", release)
	}
}

func TestPurposeDefinitions(t *testing.T) {
	for _, name := range ReleasePurposes() {
		purpose, ok := Purpose(name)
		if !ok {
			t.Fatalf("purpose %q not found", name)
		}
		if purpose.Audience != Audience {
			t.Fatalf("%s audience = %q", name, purpose.Audience)
		}
		if purpose.DefaultTTLSeconds != 600 || purpose.MaxTTLSeconds != 3600 {
			t.Fatalf("%s TTL = %d/%d, want 600/3600", name, purpose.DefaultTTLSeconds, purpose.MaxTTLSeconds)
		}
		if purpose.Revocable || purpose.RequireIntrospection {
			t.Fatalf("%s revocable=%v introspection=%v", name, purpose.Revocable, purpose.RequireIntrospection)
		}
		if purpose.MaxMintsPerMinute != 120 {
			t.Fatalf("%s max mints = %d", name, purpose.MaxMintsPerMinute)
		}
	}
	if _, ok := Purpose("speech_unknown"); ok {
		t.Fatal("unknown purpose found")
	}
}

func TestPurposeClassification(t *testing.T) {
	if !IsStreamPurpose(PurposeSTT) || !IsStreamPurpose(PurposeInterrupt) || IsStreamPurpose(PurposeTTS) {
		t.Fatal("stream purpose classification is wrong")
	}
	if !IsSynthesisPurpose(PurposeTTS) || IsSynthesisPurpose(PurposeSTT) || IsSynthesisPurpose(PurposeInterrupt) {
		t.Fatal("synthesis purpose classification is wrong")
	}
}

func TestClaimSchemas(t *testing.T) {
	cases := []struct {
		purpose string
		valid   map[string]any
		invalid []map[string]any
	}{
		{
			purpose: PurposeSTT,
			valid:   map[string]any{"max_session_seconds": float64(600)},
			invalid: []map[string]any{
				{},
				{"max_session_seconds": float64(59)},
				{"max_session_seconds": float64(3601)},
				{"max_session_seconds": float64(600.5)},
				{"max_session_seconds": "600"},
				{"max_session_seconds": float64(600), "extra": true},
			},
		},
		{
			purpose: PurposeInterrupt,
			valid:   map[string]any{"phrase_profile": "interrupt", "max_session_seconds": float64(600)},
			invalid: []map[string]any{
				{"max_session_seconds": float64(600)},
				{"phrase_profile": "interrupt"},
				{"phrase_profile": "Interrupt", "max_session_seconds": float64(600)},
				{"phrase_profile": "1bad", "max_session_seconds": float64(600)},
				{"phrase_profile": "a", "max_session_seconds": float64(59)},
			},
		},
		{
			purpose: PurposeTTS,
			valid:   map[string]any{"max_chars": float64(1000), "max_requests": float64(100)},
			invalid: []map[string]any{
				{"max_chars": float64(1000)},
				{"max_requests": float64(100)},
				{"max_chars": float64(0), "max_requests": float64(100)},
				{"max_chars": float64(4001), "max_requests": float64(100)},
				{"max_chars": float64(1000), "max_requests": float64(1001)},
				{"max_chars": float64(10.5), "max_requests": float64(100)},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.purpose, func(t *testing.T) {
			purpose, ok := Purpose(tc.purpose)
			if !ok {
				t.Fatalf("purpose %q not found", tc.purpose)
			}
			schema, err := authkitcap.ParseSchema(string(purpose.ClaimSchema))
			if err != nil {
				t.Fatal(err)
			}
			if err := authkitcap.ValidateClaims(schema, tc.valid); err != nil {
				t.Fatalf("valid claims rejected: %v", err)
			}
			for _, claims := range tc.invalid {
				if err := authkitcap.ValidateClaims(schema, claims); err == nil {
					t.Fatalf("claims %v accepted", claims)
				}
			}
		})
	}
}
