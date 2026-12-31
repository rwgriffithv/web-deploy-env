package phrases

import (
	"slices"
	"strings"
	"unicode"
)

// ContainsPhrase reports whether the transcript contains the configured phrase
// as a consecutive whole-word sequence. Both sides are case-folded; typographic
// apostrophes are canonicalized and hyphens are word separators, so
// "stop-watch" matches "stop watch" and "stop" never matches "stopwatch".
func ContainsPhrase(phrase, transcript string) bool {
	phraseWords := matchWords(phrase)
	transcriptWords := matchWords(transcript)
	if len(phraseWords) == 0 || len(transcriptWords) == 0 {
		return false
	}
	for start := 0; start+len(phraseWords) <= len(transcriptWords); start++ {
		if slices.Equal(phraseWords, transcriptWords[start:start+len(phraseWords)]) {
			return true
		}
	}
	return false
}

// matchWords case-folds text, canonicalizes typographic apostrophes, treats
// hyphens as separators, and keeps ASCII apostrophes inside words. Surrounding
// apostrophes are trimmed so quoted text compares as the word itself.
func matchWords(text string) []string {
	text = strings.NewReplacer(
		"’", "'",
		"‘", "'",
		"-", " ",
	).Replace(text)
	text = strings.ToLower(text)
	raw := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
	words := make([]string, 0, len(raw))
	for _, word := range raw {
		if word = strings.Trim(word, "'"); word != "" {
			words = append(words, word)
		}
	}
	return words
}
