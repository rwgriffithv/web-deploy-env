// Package textnorm owns the media service's Unicode normalization, case
// folding, and whitespace handling for tag names, tag search, and persisted
// filename search keys. It is pure and shared by store and HTTP handlers.
package textnorm

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	MaxTagNameRunes = 64
	MaxQueryRunes   = 128
)

var (
	ErrDisallowedRune = errors.New("disallowed control or line separator rune")
	ErrTagNameEmpty   = errors.New("tag name is empty")
	ErrTagNameTooLong = errors.New("tag name is too long")
	ErrQueryTooLong   = errors.New("search query is too long")

	fold  = cases.Fold()
	line  = unicode.Categories["Zl"]
	para  = unicode.Categories["Zp"]
	space = unicode.IsSpace
)

func rejected(r rune) bool {
	return unicode.Is(unicode.Cc, r) || unicode.Is(line, r) || unicode.Is(para, r)
}

// reservedTagNameRune reports runes reserved as separators in tag-entry UIs.
// It is tag-name-only; queries and filename search keys keep ordinary
// punctuation.
func reservedTagNameRune(r rune) bool {
	return r == ',' || r == ';'
}

func collapseWhitespace(value string) string {
	var builder strings.Builder
	started := false
	pendingSpace := false
	for _, r := range value {
		if space(r) {
			if started {
				pendingSpace = true
			}
			continue
		}
		if pendingSpace {
			builder.WriteByte(' ')
			pendingSpace = false
		}
		builder.WriteRune(r)
		started = true
	}
	return builder.String()
}

// NormalizeTagName validates and normalizes a tag name. It returns the display
// text (case preserved) and the full Unicode case-folded uniqueness key.
func NormalizeTagName(raw string) (display, key string, err error) {
	for _, r := range raw {
		if rejected(r) || reservedTagNameRune(r) {
			return "", "", ErrDisallowedRune
		}
	}
	display = collapseWhitespace(norm.NFC.String(raw))
	count := utf8.RuneCountInString(display)
	if count == 0 {
		return "", "", ErrTagNameEmpty
	}
	if count > MaxTagNameRunes {
		return "", "", ErrTagNameTooLong
	}
	return display, fold.String(display), nil
}

// NormalizeQuery validates and normalizes a search query. The boolean is false
// when the query is absent/empty/whitespace-only and therefore means no filter.
func NormalizeQuery(raw string) (string, bool, error) {
	if utf8.RuneCountInString(raw) > MaxQueryRunes {
		return "", false, ErrQueryTooLong
	}
	for _, r := range raw {
		if rejected(r) {
			return "", false, ErrDisallowedRune
		}
	}
	normalized := collapseWhitespace(norm.NFC.String(raw))
	if normalized == "" {
		return "", false, nil
	}
	folded := fold.String(normalized)
	// Full case folding can expand a rune into multiple runes.
	if utf8.RuneCountInString(folded) > MaxQueryRunes {
		return "", false, ErrQueryTooLong
	}
	return folded, true, nil
}

// FilenameSearchKey derives the stored search key from a displayed filename.
// Unlike tag/query validation, Cc/Zl/Zp runes in filenames are mapped to spaces
// so stored display names remain searchable by their visible text.
func FilenameSearchKey(name string) string {
	mapped := strings.Map(func(r rune) rune {
		if rejected(r) {
			return ' '
		}
		return r
	}, name)
	return fold.String(collapseWhitespace(norm.NFC.String(mapped)))
}
