// Package moderation owns deterministic text normalization, lexicon
// validation, and bounded literal matching for the message service.
package moderation

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	ActionWarn  = "warn"
	ActionBlock = "block"

	MaxLexiconTerms       = 5000
	MaxTermRunes          = 128
	MaxTermBytes          = 512
	MaxLexiconNormBytes   = 512 * 1024
	ModerationTextMaxByte = 65536
)

// Term is one raw lexicon rule supplied by an administrator.
type Term struct {
	Term   string `json:"term"`
	Action string `json:"action"`
}

// Entry is one validated lexicon rule with its normalized match key.
type Entry struct {
	Normalized string
	Raw        string
	Action     string
}

var ErrInvalidLexicon = errors.New("invalid lexicon")

func fold(value string) string {
	// NFKC first folds compatibility forms, case folding expands special
	// mappings, then NFKC again normalizes any folded expansion.
	value = norm.NFKC.String(value)
	value = cases.Fold().String(value)
	return norm.NFKC.String(value)
}

func ignorable(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) ||
		unicode.Is(unicode.Variation_Selector, r)
}

func separator(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
}

// NormalizeText applies the documented deterministic normalization:
// NFKC + Unicode full case folding, strip format/control/default-ignorable
// characters, and collapse separator runs to single ASCII spaces.
func NormalizeText(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidLexicon
	}
	folded := fold(raw)
	var b strings.Builder
	spacePending := false
	wrote := false
	for _, r := range folded {
		if ignorable(r) {
			continue
		}
		if separator(r) {
			if wrote {
				spacePending = true
			}
			continue
		}
		if spacePending {
			b.WriteByte(' ')
			spacePending = false
		}
		b.WriteRune(r)
		wrote = true
	}
	return b.String(), nil
}

func validRawTerm(raw string) bool {
	if raw == "" || !utf8.ValidString(raw) {
		return false
	}
	if len(raw) > MaxTermBytes || utf8.RuneCountInString(raw) > MaxTermRunes {
		return false
	}
	return true
}

// NormalizeTerm validates and normalizes one raw lexicon term.
func NormalizeTerm(raw string) (string, error) {
	if !validRawTerm(raw) {
		return "", ErrInvalidLexicon
	}
	normalized, err := NormalizeText(raw)
	if err != nil || normalized == "" {
		return "", ErrInvalidLexicon
	}
	if len(normalized) > MaxTermBytes || utf8.RuneCountInString(normalized) > MaxTermRunes {
		return "", ErrInvalidLexicon
	}
	return normalized, nil
}

func asciiWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}
