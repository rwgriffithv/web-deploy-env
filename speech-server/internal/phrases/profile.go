// Package phrases owns phrase-profile validation, normalization, and the
// whole-word matching used by the finalized-text phrases detector and the ASR
// interrupt detector and confirmation. It hardcodes no command vocabulary:
// profiles are configuration, and a phrase is detection-only.
package phrases

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Profile and phrase limits. The character limit bounds one configured phrase;
// it does not constrain STT text or app formatting.
const (
	MaxPhrases           = 32
	MaxPhraseChars       = 64
	MaxLabelChars        = 64
	MaxPhraseDuration    = 10 * time.Second
	PhraseCharsPerSecond = 15
)

var (
	// ErrInvalidProfile marks every profile or phrase grammar violation.
	ErrInvalidProfile = errors.New("invalid phrase profile")
	// ErrProfileDisabled marks a profile that exists but cannot be used for a
	// new session. Disabled profiles stay storable for re-enable and audit.
	ErrProfileDisabled = errors.New("phrase profile disabled")
)

var profileIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// Profile is the phrase-profile model. Detection is always OR over the ordered
// Phrases list; confirmation is always whole-word contains.
type Profile struct {
	ID      string
	Label   string
	Enabled bool
	Phrases []string
}

// ValidationError is a grammar failure with a stable, non-sensitive reason.
// Detail may include a phrase index but never the phrase text; startup logs use
// Reason so a corrupt profile is reported without logging configuration text.
type ValidationError struct {
	Reason string
	Detail string
}

// Error implements error.
func (e *ValidationError) Error() string {
	if e.Detail == "" {
		return e.Reason
	}
	return e.Reason + ": " + e.Detail
}

// Unwrap makes every validation error match ErrInvalidProfile.
func (e *ValidationError) Unwrap() error { return ErrInvalidProfile }

// ValidationReason returns the stable reason for a validation error.
func ValidationReason(err error) string {
	var validation *ValidationError
	if errors.As(err, &validation) && validation.Reason != "" {
		return validation.Reason
	}
	return "invalid_profile"
}

// NormalizePhrase trims a phrase, canonicalizes typographic apostrophes to
// ASCII, treats hyphens as word separators, and collapses whitespace runs to
// one ASCII space. Case is preserved; identity comparisons fold case
// separately.
func NormalizePhrase(phrase string) string {
	phrase = strings.NewReplacer(
		"’", "'",
		"‘", "'",
		"-", " ",
	).Replace(phrase)
	return strings.Join(strings.Fields(phrase), " ")
}

// PhraseID returns the token-safe phrase identifier: the lowercased normalized
// phrase with every run of non-alphanumeric characters replaced by one
// underscore. It never contains a space or a punctuation character.
func PhraseID(phrase string) string {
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
	for _, phrase := range p.Phrases {
		if estimate := EstimatePhraseDuration(phrase); estimate > longest {
			longest = estimate
		}
	}
	if longest > MaxPhraseDuration {
		return MaxPhraseDuration
	}
	return longest
}

// Validate checks the profile grammar: ID, label, and 1..MaxPhrases normalized
// phrases with unique normalized phrases and unique phrase IDs.
func (p Profile) Validate() error {
	if !profileIDPattern.MatchString(p.ID) {
		return invalid("invalid_id", "id must match %s", profileIDPattern)
	}
	if label := strings.TrimSpace(p.Label); label == "" || utf8.RuneCountInString(label) > MaxLabelChars {
		return invalid("invalid_label", "label must be 1-%d characters", MaxLabelChars)
	}
	if len(p.Phrases) == 0 || len(p.Phrases) > MaxPhrases {
		return invalid("invalid_phrase_count", "phrases must contain 1-%d entries", MaxPhrases)
	}
	phrases := make(map[string]struct{}, len(p.Phrases))
	ids := make(map[string]struct{}, len(p.Phrases))
	for index, raw := range p.Phrases {
		phrase := NormalizePhrase(raw)
		if phrase == "" {
			return invalid("empty_phrase", "phrase %d must not be empty", index+1)
		}
		if utf8.RuneCountInString(phrase) > MaxPhraseChars {
			return invalid("phrase_too_long", "phrase %d exceeds %d characters", index+1, MaxPhraseChars)
		}
		for _, r := range phrase {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
				r == ' ', r == '\'':
			default:
				return invalid("invalid_phrase_character",
					"phrase %d may contain only letters, digits, spaces, and apostrophes", index+1)
			}
		}
		key := strings.ToLower(phrase)
		if _, duplicate := phrases[key]; duplicate {
			return invalid("duplicate_phrase", "phrase %d duplicates an earlier phrase", index+1)
		}
		phrases[key] = struct{}{}
		id := PhraseID(phrase)
		if id == "" {
			return invalid("empty_phrase_id", "phrase %d has no token-safe id", index+1)
		}
		if _, duplicate := ids[id]; duplicate {
			return invalid("duplicate_phrase_id", "phrase %d duplicates an earlier phrase id", index+1)
		}
		ids[id] = struct{}{}
		if EstimatePhraseDuration(phrase) > MaxPhraseDuration {
			return invalid("phrase_duration", "phrase %d exceeds the %s duration cap", index+1, MaxPhraseDuration)
		}
	}
	return nil
}

// ValidateForSession rejects a disabled or invalid profile for a new
// phrase-bearing session.
func (p Profile) ValidateForSession() error {
	if !p.Enabled {
		return fmt.Errorf("%w: %s", ErrProfileDisabled, p.ID)
	}
	return p.Validate()
}

func invalid(reason, format string, args ...any) error {
	return &ValidationError{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}
