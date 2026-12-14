package protocol

import (
	"strings"
	"unicode"
)

// SanitizeText applies the speech.v1 STT text contract's transport hygiene
// only:
//
//   - invalid UTF-8 bytes are dropped;
//   - Unicode whitespace runs become one ASCII space;
//   - outer whitespace is trimmed;
//   - control characters are removed.
//
// It preserves letters, digits, punctuation, apostrophes, hyphens, and casing
// exactly as the engine produced them. It never inserts punctuation, changes
// case, normalizes numbers, removes fillers, or interprets spoken commands.
func SanitizeText(text string) string {
	if text == "" {
		return ""
	}
	text = strings.ToValidUTF8(text, "")
	var out strings.Builder
	out.Grow(len(text))
	pendingSpace := false
	for _, r := range text {
		switch {
		case unicode.IsSpace(r):
			pendingSpace = true
		case unicode.IsControl(r):
			// Drop control characters. A control rune that is also
			// whitespace (for example U+0085) was handled above.
		default:
			if pendingSpace && out.Len() > 0 {
				out.WriteByte(' ')
			}
			pendingSpace = false
			out.WriteRune(r)
		}
	}
	return out.String()
}
