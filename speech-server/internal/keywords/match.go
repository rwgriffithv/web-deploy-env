package keywords

import (
	"slices"
	"strings"
	"unicode"
)

// MatchTranscript applies the profile match rule to a confirmation transcript.
// The transcript is normalized as the confirmation step defines: lowercased,
// trimmed, whitespace-collapsed, and stripped of surrounding punctuation.
// Standalone requires the whole transcript to equal the phrase; contains
// requires the phrase as a consecutive whole-word sequence. Both compare words,
// so "stop" never matches "stopwatch".
func MatchTranscript(mode MatchMode, phrase, transcript string) bool {
	phraseWords := matchWords(phrase)
	transcriptWords := matchWords(transcript)
	if len(phraseWords) == 0 || len(transcriptWords) == 0 {
		return false
	}
	switch mode {
	case MatchStandalone:
		return slices.Equal(phraseWords, transcriptWords)
	case MatchContains:
		for start := 0; start+len(phraseWords) <= len(transcriptWords); start++ {
			if slices.Equal(phraseWords, transcriptWords[start:start+len(phraseWords)]) {
				return true
			}
		}
	}
	return false
}

// matchWords lowercases text, strips surrounding punctuation, and splits on
// anything that is not a letter, digit, apostrophe, or hyphen. Apostrophes and
// hyphens stay inside a word so "don't" and "stop-watch" remain one word.
func matchWords(text string) []string {
	text = strings.ToLower(strings.Join(strings.Fields(text), " "))
	text = strings.TrimFunc(text, func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r)
	})
	return strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\'' && r != '-'
	})
}
