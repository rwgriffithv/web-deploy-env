package phrases_test

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
)

func TestContainsPhrase(t *testing.T) {
	cases := []struct {
		phrase     string
		transcript string
		want       bool
	}{
		{"next", "play next song", true},
		{"next song", "play the next song now", true},
		{"next", "nextdoor", false},
		{"stop", "stop the music", true},
		{"stop", "stopwatch", false},
		{"next song", "next song", true},
		{"next song", "song next", false},
		{"", "anything", false},
		{"stop", "please Stop!", true},
		{"stop", `"stop",`, true},
		{"stop", "stop's", false},
		{"don't", "don't", true},
		{"don’t", "don't", true},
		{"don't", "dont", false},
		{"stop-watch", "stop watch", true},
		{"stop watch", "stop-watch", true},
		{"stop", "stop-watch", true},
	}
	for _, tc := range cases {
		if got := phrases.ContainsPhrase(tc.phrase, tc.transcript); got != tc.want {
			t.Errorf("ContainsPhrase(%q, %q) = %v, want %v", tc.phrase, tc.transcript, got, tc.want)
		}
	}
}

func TestContainsPhraseWholeWordsAndOrder(t *testing.T) {
	if phrases.ContainsPhrase("stop the music", "stop the music please") != true {
		t.Fatal("consecutive phrase should match")
	}
	if phrases.ContainsPhrase("stop the music", "stop music the") != false {
		t.Fatal("out-of-order words must not match")
	}
	if phrases.ContainsPhrase("stop the music", "stop the loud music") != false {
		t.Fatal("non-adjacent words must not match")
	}
}
