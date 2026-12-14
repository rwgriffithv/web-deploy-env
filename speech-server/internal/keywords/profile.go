// Package keywords owns keyword-profile validation, plain-phrase
// normalization, compilation against the pinned KWS model, and the matching
// rules used by confirmation. It hardcodes no command vocabulary: profiles are
// configuration, and a keyword is detection-only.
package keywords

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// MatchMode selects how an ASR confirmation transcript must contain the
// configured phrase.
type MatchMode string

const (
	// MatchStandalone requires the transcript to be exactly the phrase.
	MatchStandalone MatchMode = "standalone"
	// MatchContains requires the phrase as a whole-word sequence.
	MatchContains MatchMode = "contains"
)

// ConfirmMode selects whether a KWS hit needs ASR confirmation.
type ConfirmMode string

const (
	// ConfirmASR runs the bounded confirmation decode and match check.
	ConfirmASR ConfirmMode = "asr"
	// ConfirmNone emits on the KWS hit and skips the match check.
	ConfirmNone ConfirmMode = "none"
)

// Profile and phrase limits. The character limit exists for KWS tokenization;
// it does not constrain STT text or app formatting.
const (
	MaxKeywords       = 32
	MaxKeywordChars   = 64
	MaxLabelChars     = 64
	MaxPhraseDuration = 10 * time.Second
	// PhraseCharsPerSecond is the conservative speaking-rate estimate used to
	// size confirmation buffers.
	PhraseCharsPerSecond = 15
)

var (
	// ErrInvalidProfile marks every profile or phrase grammar violation.
	ErrInvalidProfile = errors.New("invalid keyword profile")
	// ErrProfileDisabled marks a profile that exists but cannot be used for a
	// new session. Disabled profiles stay storable for re-enable and audit.
	ErrProfileDisabled = errors.New("keyword profile disabled")
)

var profileIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func validPurpose(purpose string) bool {
	switch purpose {
	case "interrupt", "command", "wake":
		return true
	}
	return false
}

// Profile is the keyword-profile model. Purpose is client metadata: the server
// stores and returns it but never routes actions with it. Match and Confirm
// apply to the whole profile.
type Profile struct {
	ID       string
	Label    string
	Purpose  string
	Match    MatchMode
	Confirm  ConfirmMode
	Enabled  bool
	Keywords []string
}

// NormalizePhrase trims a phrase and collapses internal whitespace runs to one
// ASCII space. Case is preserved; identity comparisons fold case separately.
func NormalizePhrase(phrase string) string {
	return strings.Join(strings.Fields(phrase), " ")
}

// KeywordID returns the token-safe keyword identifier: the lowercased
// normalized phrase with every run of non-alphanumeric characters replaced by
// one underscore. It never contains a space or a sherpa keyword separator.
func KeywordID(phrase string) string {
	var id strings.Builder
	separator := true // trims leading underscores
	for _, r := range strings.ToLower(NormalizePhrase(phrase)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			id.WriteRune(r)
			separator = false
			continue
		}
		if !separator {
			id.WriteByte('_')
			separator = true
		}
	}
	return strings.TrimSuffix(id.String(), "_")
}

// EstimatePhraseDuration estimates how long a phrase takes to say at
// PhraseCharsPerSecond. It is deliberately conservative: a longer estimate
// keeps more pre-hit audio.
func EstimatePhraseDuration(phrase string) time.Duration {
	chars := utf8.RuneCountInString(NormalizePhrase(phrase))
	return time.Duration(chars) * time.Second / PhraseCharsPerSecond
}

// LongestPhraseDuration returns the longest phrase estimate, capped at
// MaxPhraseDuration for ring-buffer sizing.
func (p Profile) LongestPhraseDuration() time.Duration {
	longest := time.Duration(0)
	for _, phrase := range p.Keywords {
		if estimate := EstimatePhraseDuration(phrase); estimate > longest {
			longest = estimate
		}
	}
	if longest > MaxPhraseDuration {
		return MaxPhraseDuration
	}
	return longest
}

// RequiresConfirmation reports whether a KWS hit must pass the ASR match check.
func (p Profile) RequiresConfirmation() bool { return p.Confirm == ConfirmASR }

// Validate checks the profile grammar: ID, label, purpose, match/confirm
// metadata, and 1..MaxKeywords plain phrases with unique normalized phrases and
// unique keyword IDs.
func (p Profile) Validate() error {
	if !profileIDPattern.MatchString(p.ID) {
		return invalid("id %q must match %s", p.ID, profileIDPattern)
	}
	if label := strings.TrimSpace(p.Label); label == "" || utf8.RuneCountInString(label) > MaxLabelChars {
		return invalid("label must be 1-%d characters", MaxLabelChars)
	}
	if !validPurpose(p.Purpose) {
		return invalid("purpose %q must be interrupt, command, or wake", p.Purpose)
	}
	switch p.Match {
	case MatchStandalone, MatchContains:
	default:
		return invalid("match %q must be standalone or contains", p.Match)
	}
	switch p.Confirm {
	case ConfirmASR, ConfirmNone:
	default:
		return invalid("confirm %q must be asr or none", p.Confirm)
	}
	if len(p.Keywords) == 0 || len(p.Keywords) > MaxKeywords {
		return invalid("keywords must contain 1-%d phrases", MaxKeywords)
	}
	phrases := make(map[string]struct{}, len(p.Keywords))
	ids := make(map[string]struct{}, len(p.Keywords))
	for _, raw := range p.Keywords {
		phrase := NormalizePhrase(raw)
		if phrase == "" {
			return invalid("keyword must not be empty")
		}
		if utf8.RuneCountInString(phrase) > MaxKeywordChars {
			return invalid("keyword %q exceeds %d characters", phrase, MaxKeywordChars)
		}
		for _, r := range phrase {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
				r == ' ', r == '\'', r == '-':
			default:
				return invalid("keyword %q may contain only letters, digits, spaces, apostrophes, and hyphens", phrase)
			}
		}
		key := strings.ToLower(phrase)
		if _, duplicate := phrases[key]; duplicate {
			return invalid("duplicate keyword %q", phrase)
		}
		phrases[key] = struct{}{}
		id := KeywordID(phrase)
		if id == "" {
			return invalid("keyword %q has no token-safe id", phrase)
		}
		if _, duplicate := ids[id]; duplicate {
			return invalid("keyword %q duplicates keyword id %q", phrase, id)
		}
		ids[id] = struct{}{}
		if EstimatePhraseDuration(phrase) > MaxPhraseDuration {
			return invalid("keyword %q exceeds the %s KWS duration cap", phrase, MaxPhraseDuration)
		}
	}
	return nil
}

// ValidateForSession rejects a disabled or invalid profile for a new KWS
// session.
func (p Profile) ValidateForSession() error {
	if !p.Enabled {
		return fmt.Errorf("%w: %s", ErrProfileDisabled, p.ID)
	}
	return p.Validate()
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidProfile, fmt.Sprintf(format, args...))
}
