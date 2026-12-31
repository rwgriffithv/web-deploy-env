package tts

import "strings"

// SplitText splits text into sentence-sized chunks of at most max characters.
// It prefers sentence boundaries, then word boundaries, and only hard-splits a
// single word longer than max. Empty chunks are never returned.
func SplitText(text string, max int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if max < 1 {
		max = 1
	}
	sentences := splitSentences(text)
	chunks := make([]string, 0, len(sentences))
	var current strings.Builder
	flush := func() {
		if current.Len() > 0 {
			chunks = append(chunks, strings.TrimSpace(current.String()))
			current.Reset()
		}
	}
	for _, sentence := range sentences {
		sentence = strings.TrimSpace(sentence)
		if sentence == "" {
			continue
		}
		if len([]rune(sentence)) > max {
			flush()
			chunks = append(chunks, splitLong(sentence, max)...)
			continue
		}
		if current.Len() > 0 && len([]rune(current.String()))+1+len([]rune(sentence)) > max {
			flush()
		}
		if current.Len() > 0 {
			current.WriteByte(' ')
		}
		current.WriteString(sentence)
	}
	flush()
	return chunks
}

// splitSentences cuts after . ! ? when followed by whitespace or the end. It
// deliberately keeps the punctuation with the sentence.
func splitSentences(text string) []string {
	runes := []rune(text)
	var out []string
	start := 0
	for i, r := range runes {
		if r != '.' && r != '!' && r != '?' {
			continue
		}
		if i+1 < len(runes) && runes[i+1] != ' ' && runes[i+1] != '\t' &&
			runes[i+1] != '\n' && runes[i+1] != '\r' {
			continue
		}
		out = append(out, string(runes[start:i+1]))
		start = i + 1
	}
	if start < len(runes) {
		out = append(out, string(runes[start:]))
	}
	return out
}

// splitLong breaks one oversized sentence at word boundaries, falling back to
// hard rune splits only when a single token exceeds max.
func splitLong(text string, max int) []string {
	words := strings.Fields(text)
	var out []string
	var current strings.Builder
	flush := func() {
		if current.Len() > 0 {
			out = append(out, strings.TrimSpace(current.String()))
			current.Reset()
		}
	}
	for _, word := range words {
		runes := []rune(word)
		if len(runes) > max {
			flush()
			for len(runes) > max {
				out = append(out, string(runes[:max]))
				runes = runes[max:]
			}
			if len(runes) > 0 {
				current.WriteString(string(runes))
			}
			continue
		}
		if current.Len() > 0 && len([]rune(current.String()))+1+len(runes) > max {
			flush()
		}
		if current.Len() > 0 {
			current.WriteByte(' ')
		}
		current.WriteString(word)
	}
	flush()
	return out
}
