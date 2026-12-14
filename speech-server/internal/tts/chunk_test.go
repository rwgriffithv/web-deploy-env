package tts

import (
	"strings"
	"testing"
)

func TestSplitTextPacksSentences(t *testing.T) {
	got := SplitText("One. Two! Three?", 300)
	if len(got) != 1 || got[0] != "One. Two! Three?" {
		t.Fatalf("chunks = %#v", got)
	}
}

func TestSplitTextRespectsLimit(t *testing.T) {
	text := strings.Repeat("This is a sentence. ", 20)
	for _, max := range []int{10, 25, 40} {
		chunks := SplitText(text, max)
		if len(chunks) == 0 {
			t.Fatalf("max %d: no chunks", max)
		}
		for _, chunk := range chunks {
			if runes := len([]rune(chunk)); runes > max {
				t.Fatalf("max %d: chunk %q has %d runes", max, chunk, runes)
			}
		}
	}
}

func TestSplitTextSplitsLongSentenceAtWords(t *testing.T) {
	text := "one two three four five six seven eight nine ten"
	chunks := SplitText(text, 20)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %#v", chunks)
	}
	for _, chunk := range chunks {
		if len([]rune(chunk)) > 20 {
			t.Fatalf("chunk %q exceeds 20 runes", chunk)
		}
		if strings.Contains(chunk, "  ") {
			t.Fatalf("chunk %q has repeated spaces", chunk)
		}
	}
}

func TestSplitTextHardSplitsSingleWord(t *testing.T) {
	chunks := SplitText(strings.Repeat("a", 25), 10)
	if len(chunks) != 3 {
		t.Fatalf("chunks = %#v", chunks)
	}
	for _, chunk := range chunks {
		if len(chunk) > 10 {
			t.Fatalf("chunk %q exceeds 10 bytes", chunk)
		}
	}
}

func TestSplitTextEmpty(t *testing.T) {
	if got := SplitText("   ", 300); len(got) != 0 {
		t.Fatalf("chunks = %#v", got)
	}
}
