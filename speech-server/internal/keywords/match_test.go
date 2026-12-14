package keywords_test

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
)

func TestMatchStandalone(t *testing.T) {
	cases := []struct {
		phrase     string
		transcript string
		want       bool
	}{
		{"stop", "stop", true},
		{"stop", "  Stop.  ", true},
		{"stop", "stopwatch", false},
		{"stop", "stop the music", false},
		{"stop", "please stop", false},
		{"next song", "next song", true},
		{"next song", "play next song", false},
		{"don't", "don't", true},
		{"don't", "dont", false},
	}
	for _, tc := range cases {
		if got := keywords.MatchTranscript(keywords.MatchStandalone, tc.phrase, tc.transcript); got != tc.want {
			t.Errorf("standalone %q in %q = %v, want %v", tc.phrase, tc.transcript, got, tc.want)
		}
	}
}

func TestMatchContains(t *testing.T) {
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
	}
	for _, tc := range cases {
		if got := keywords.MatchTranscript(keywords.MatchContains, tc.phrase, tc.transcript); got != tc.want {
			t.Errorf("contains %q in %q = %v, want %v", tc.phrase, tc.transcript, got, tc.want)
		}
	}
}

func TestMatchIgnoresSurroundingPunctuation(t *testing.T) {
	if !keywords.MatchTranscript(keywords.MatchStandalone, "stop", `"stop",`) {
		t.Fatal(`"stop", should match standalone stop`)
	}
	if !keywords.MatchTranscript(keywords.MatchContains, "cancel", "please cancel!") {
		t.Fatal("cancel should match inside please cancel!")
	}
}
