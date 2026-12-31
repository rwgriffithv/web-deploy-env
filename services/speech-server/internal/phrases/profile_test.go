package phrases_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
)

func validProfile() phrases.Profile {
	return phrases.Profile{
		ID:      "interrupt",
		Label:   "Interrupt",
		Enabled: true,
		Phrases: []string{"stop", "cancel"},
	}
}

func TestProfileValidateAcceptsGrammar(t *testing.T) {
	profile := validProfile()
	profile.Phrases = []string{"stop", "don't", "next-song", "3 2 1"}
	if err := profile.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := profile.ValidateForSession(); err != nil {
		t.Fatal(err)
	}
}

func TestProfileValidateRejectsBadFields(t *testing.T) {
	cases := map[string]func(*phrases.Profile){
		"bad id":       func(p *phrases.Profile) { p.ID = "Interrupt" },
		"empty label":  func(p *phrases.Profile) { p.Label = "  " },
		"long label":   func(p *phrases.Profile) { p.Label = strings.Repeat("a", phrases.MaxLabelChars+1) },
		"no phrases":   func(p *phrases.Profile) { p.Phrases = nil },
		"too many":     func(p *phrases.Profile) { p.Phrases = manyPhrases(phrases.MaxPhrases + 1) },
		"long phrase":  func(p *phrases.Profile) { p.Phrases = []string{strings.Repeat("a", phrases.MaxPhraseChars+1)} },
		"duplicate":    func(p *phrases.Profile) { p.Phrases = []string{"Stop", "stop"} },
		"duplicate id": func(p *phrases.Profile) { p.Phrases = []string{"stop watch", "stop-watch"} },
		"empty phrase": func(p *phrases.Profile) { p.Phrases = []string{"   "} },
		"underscore":   func(p *phrases.Profile) { p.Phrases = []string{"stop_now"} },
		"comma":        func(p *phrases.Profile) { p.Phrases = []string{"stop,cancel"} },
		"slash":        func(p *phrases.Profile) { p.Phrases = []string{"stop/cancel"} },
		"colon":        func(p *phrases.Profile) { p.Phrases = []string{"stop:cancel"} },
		"hash":         func(p *phrases.Profile) { p.Phrases = []string{"stop#cancel"} },
		"at":           func(p *phrases.Profile) { p.Phrases = []string{"stop@cancel"} },
		"non-ascii":    func(p *phrases.Profile) { p.Phrases = []string{"stop…"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			profile := validProfile()
			mutate(&profile)
			if err := profile.Validate(); !errors.Is(err, phrases.ErrInvalidProfile) {
				t.Fatalf("err = %v, want ErrInvalidProfile", err)
			}
		})
	}
}

func TestProfileAcceptsCanonicalizedApostrophes(t *testing.T) {
	profile := validProfile()
	profile.Phrases = []string{"don’t", "stop-watch"}
	if err := profile.Validate(); err != nil {
		t.Fatal(err)
	}
	if profile.Phrases[0] != "don’t" {
		t.Fatal("validation must not mutate configured text")
	}
	if got := phrases.NormalizePhrase(profile.Phrases[0]); got != "don't" {
		t.Fatalf("normalized apostrophe = %q, want don't", got)
	}
	if got := phrases.NormalizePhrase(profile.Phrases[1]); got != "stop watch" {
		t.Fatalf("normalized hyphen = %q, want stop watch", got)
	}
}

func TestProfileDisabledRejectedForSession(t *testing.T) {
	profile := validProfile()
	profile.Enabled = false
	if err := profile.Validate(); err != nil {
		t.Fatalf("a disabled profile must stay valid for storage: %v", err)
	}
	if err := profile.ValidateForSession(); !errors.Is(err, phrases.ErrProfileDisabled) {
		t.Fatalf("err = %v, want ErrProfileDisabled", err)
	}
}

func TestValidationReasonIsStable(t *testing.T) {
	profile := validProfile()
	profile.Phrases = []string{"stop", "stop"}
	err := profile.Validate()
	if got := phrases.ValidationReason(err); got != "duplicate_phrase" {
		t.Fatalf("reason = %q, want duplicate_phrase", got)
	}
	if strings.Contains(err.Error(), "stop") {
		t.Fatalf("validation detail contains phrase text: %v", err)
	}
}

func TestPhraseID(t *testing.T) {
	cases := map[string]string{
		"stop":          "stop",
		"next song":     "next_song",
		"  Next   Song": "next_song",
		"don't":         "don_t",
		"stop-watch":    "stop_watch",
		"3 2 1":         "3_2_1",
		"---":           "",
	}
	for phrase, want := range cases {
		if got := phrases.PhraseID(phrase); got != want {
			t.Errorf("PhraseID(%q) = %q, want %q", phrase, got, want)
		}
	}
}

func TestNormalizePhrase(t *testing.T) {
	cases := map[string]string{
		"  Stop \t the   Music ": "Stop the Music",
		"don’t":                  "don't",
		"don‘t":                  "don't",
		"stop-watch":             "stop watch",
		"stop - watch":           "stop watch",
	}
	for input, want := range cases {
		if got := phrases.NormalizePhrase(input); got != want {
			t.Errorf("NormalizePhrase(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPhraseDurations(t *testing.T) {
	// 15 characters per second.
	if got := phrases.EstimatePhraseDuration("123456789012345"); got != time.Second {
		t.Fatalf("15 chars = %s, want 1s", got)
	}
	profile := phrases.Profile{Phrases: []string{"stop", strings.Repeat("a", 60)}}
	if got := profile.LongestPhraseDuration(); got != 4*time.Second {
		t.Fatalf("longest = %s, want 4s", got)
	}
	capped := phrases.Profile{Phrases: []string{strings.Repeat("a", 200)}}
	if got := capped.LongestPhraseDuration(); got != phrases.MaxPhraseDuration {
		t.Fatalf("longest = %s, want the %s cap", got, phrases.MaxPhraseDuration)
	}
}

func manyPhrases(n int) []string {
	phrases := make([]string, n)
	for i := range phrases {
		phrases[i] = "phrase" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return phrases
}
