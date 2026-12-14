package keywords_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
)

func validProfile() keywords.Profile {
	return keywords.Profile{
		ID:       "interrupt",
		Label:    "Interrupt",
		Purpose:  "interrupt",
		Match:    keywords.MatchStandalone,
		Confirm:  keywords.ConfirmASR,
		Enabled:  true,
		Keywords: []string{"stop", "cancel"},
	}
}

func TestProfileValidateAcceptsGrammar(t *testing.T) {
	profile := validProfile()
	profile.Keywords = []string{"stop", "don't", "next-song", "3 2 1"}
	if err := profile.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := profile.ValidateForSession(); err != nil {
		t.Fatal(err)
	}
}

func TestProfileValidateRejectsBadFields(t *testing.T) {
	cases := map[string]func(*keywords.Profile){
		"bad id":       func(p *keywords.Profile) { p.ID = "Interrupt" },
		"empty label":  func(p *keywords.Profile) { p.Label = "  " },
		"long label":   func(p *keywords.Profile) { p.Label = strings.Repeat("a", keywords.MaxLabelChars+1) },
		"bad purpose":  func(p *keywords.Profile) { p.Purpose = "media" },
		"bad match":    func(p *keywords.Profile) { p.Match = "fuzzy" },
		"bad confirm":  func(p *keywords.Profile) { p.Confirm = "always" },
		"no keywords":  func(p *keywords.Profile) { p.Keywords = nil },
		"too many":     func(p *keywords.Profile) { p.Keywords = manyPhrases(keywords.MaxKeywords + 1) },
		"long phrase":  func(p *keywords.Profile) { p.Keywords = []string{strings.Repeat("a", keywords.MaxKeywordChars+1)} },
		"duplicate":    func(p *keywords.Profile) { p.Keywords = []string{"Stop", "stop"} },
		"duplicate id": func(p *keywords.Profile) { p.Keywords = []string{"stop watch", "stop-watch"} },
		"empty phrase": func(p *keywords.Profile) { p.Keywords = []string{"   "} },
		"underscore":   func(p *keywords.Profile) { p.Keywords = []string{"stop_now"} },
		"comma":        func(p *keywords.Profile) { p.Keywords = []string{"stop,cancel"} },
		"slash":        func(p *keywords.Profile) { p.Keywords = []string{"stop/cancel"} },
		"colon":        func(p *keywords.Profile) { p.Keywords = []string{"stop:cancel"} },
		"hash":         func(p *keywords.Profile) { p.Keywords = []string{"stop#cancel"} },
		"at":           func(p *keywords.Profile) { p.Keywords = []string{"stop@cancel"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			profile := validProfile()
			mutate(&profile)
			if err := profile.Validate(); !errors.Is(err, keywords.ErrInvalidProfile) {
				t.Fatalf("err = %v, want ErrInvalidProfile", err)
			}
		})
	}
}

func TestProfileDisabledRejectedForSession(t *testing.T) {
	profile := validProfile()
	profile.Enabled = false
	if err := profile.Validate(); err != nil {
		t.Fatalf("a disabled profile must stay valid for storage: %v", err)
	}
	if err := profile.ValidateForSession(); !errors.Is(err, keywords.ErrProfileDisabled) {
		t.Fatalf("err = %v, want ErrProfileDisabled", err)
	}
}

func TestKeywordID(t *testing.T) {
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
		if got := keywords.KeywordID(phrase); got != want {
			t.Errorf("KeywordID(%q) = %q, want %q", phrase, got, want)
		}
	}
}

func TestNormalizePhrase(t *testing.T) {
	if got := keywords.NormalizePhrase("  Stop \t the   Music "); got != "Stop the Music" {
		t.Fatalf("NormalizePhrase = %q", got)
	}
}

func TestPhraseDurations(t *testing.T) {
	// 15 characters per second.
	if got := keywords.EstimatePhraseDuration("123456789012345"); got != time.Second {
		t.Fatalf("15 chars = %s, want 1s", got)
	}
	profile := keywords.Profile{Keywords: []string{"stop", strings.Repeat("a", 60)}}
	if got := profile.LongestPhraseDuration(); got != 4*time.Second {
		t.Fatalf("longest = %s, want 4s", got)
	}
	capped := keywords.Profile{Keywords: []string{strings.Repeat("a", 200)}}
	if got := capped.LongestPhraseDuration(); got != keywords.MaxPhraseDuration {
		t.Fatalf("longest = %s, want the %s cap", got, keywords.MaxPhraseDuration)
	}
}

func manyPhrases(n int) []string {
	phrases := make([]string, n)
	for i := range phrases {
		phrases[i] = "phrase" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return phrases
}
