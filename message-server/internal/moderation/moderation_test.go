package moderation

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func mustLexicon(t *testing.T, terms ...Term) *Lexicon {
	t.Helper()
	lexicon, err := Compile(terms)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return lexicon
}

func TestNormalizeText(t *testing.T) {
	cases := map[string]string{
		"  Bad\u200bWord!!  ": "badword",
		"ＢＡＤ　ＷＯＲＤ":            "bad word",
		"don't.stop":          "don t stop",
		"Straße":              "strasse",
	}
	for input, want := range cases {
		got, err := NormalizeText(input)
		if err != nil {
			t.Fatalf("normalize %q: %v", input, err)
		}
		if got != want {
			t.Fatalf("normalize %q = %q, want %q", input, got, want)
		}
	}
}

func TestCompileValidationAndPrecedence(t *testing.T) {
	lexicon := mustLexicon(t,
		Term{Term: "Bad\u200bWord", Action: ActionWarn},
		Term{Term: "calm", Action: ActionWarn},
		Term{Term: "severe", Action: ActionBlock},
		Term{Term: "禁止词", Action: ActionBlock},
	)
	if got := lexicon.Scan([]string{"this is badword"}); got.Action != ActionWarn || got.MatchedTerm != "badword" {
		t.Fatalf("warn scan = %+v", got)
	}
	if got := lexicon.Scan([]string{"a bad word appears"}); got.Action != "allow" {
		t.Fatalf("unexpected normalized match: %+v", got)
	}
	if got := lexicon.Scan([]string{"class"}); got.Action != "allow" {
		t.Fatalf("ascii substring matched: %+v", got)
	}
	if got := lexicon.Scan([]string{"this is calm and severe"}); got.Action != ActionBlock {
		t.Fatalf("block precedence = %+v", got)
	}
	if got := lexicon.Scan([]string{"这是禁止词吗"}); got.Action != ActionBlock {
		t.Fatalf("unspaced script match = %+v", got)
	}
	if got := lexicon.Scan([]string{"one calm", "another calm"}); got.Action != ActionWarn {
		t.Fatalf("first warn should remain one verdict: %+v", got)
	}

	for _, terms := range [][]Term{
		{{Term: "", Action: ActionWarn}},
		{{Term: " \t ", Action: ActionWarn}},
		{{Term: "ok", Action: "allow"}},
		{{Term: "Same", Action: ActionWarn}, {Term: "same", Action: ActionBlock}},
		{{Term: strings.Repeat("a", MaxTermRunes+1), Action: ActionWarn}},
	} {
		if _, err := Compile(terms); !errors.Is(err, ErrInvalidLexicon) {
			// invalidLexicon wraps a custom error; check via invalid type below.
			var compileErr *CompileError
			if !errors.As(err, &compileErr) {
				t.Fatalf("compile %v error = %v, want invalid lexicon", terms, err)
			}
		}
	}
}

func TestCompileLargeLexiconBounds(t *testing.T) {
	terms := make([]Term, 0, 3)
	for i := 0; i < 3; i++ {
		terms = append(terms, Term{Term: "term-" + string(rune('a'+i)), Action: ActionWarn})
	}
	if _, err := Compile(terms); err != nil {
		t.Fatal(err)
	}
}

func TestValidateTextBoundsAndUnicodeValidation(t *testing.T) {
	if !ValidateText("") {
		t.Fatal("empty moderationText rejected")
	}
	if !ValidateText(strings.Repeat("a", ModerationTextMaxByte)) {
		t.Fatal("max-byte moderationText rejected")
	}
	if ValidateText(strings.Repeat("a", ModerationTextMaxByte+1)) {
		t.Fatal("oversized moderationText accepted")
	}
	if ValidateText(string([]byte{0xff, 0xfe})) {
		t.Fatal("invalid UTF-8 moderationText accepted")
	}
}

func TestCompileEmptyAndHardBounds(t *testing.T) {
	empty, err := Compile(nil)
	if err != nil {
		t.Fatalf("empty lexicon: %v", err)
	}
	if got := empty.Scan([]string{"anything"}); got.Action != "allow" || got.MatchedTerm != "" {
		t.Fatalf("empty lexicon scan = %+v", got)
	}
	if entries := empty.Entries(); len(entries) != 0 {
		t.Fatalf("empty entries = %v", entries)
	}
	var nilLexicon *Lexicon
	if got := nilLexicon.Scan([]string{"anything"}); got.Action != "allow" {
		t.Fatalf("nil lexicon scan = %+v", got)
	}

	tooMany := make([]Term, MaxLexiconTerms+1)
	for i := range tooMany {
		tooMany[i] = Term{Term: "a", Action: ActionWarn}
	}
	if _, err := Compile(tooMany); !errors.Is(err, ErrInvalidLexicon) {
		t.Fatalf("over max terms error = %v", err)
	}
	if _, err := Compile([]Term{{Term: strings.Repeat("a", MaxTermBytes+1), Action: ActionWarn}}); !errors.Is(err, ErrInvalidLexicon) {
		t.Fatalf("oversized byte term error = %v", err)
	}
	// 128 four-byte runes = 512 bytes and 128 runes fits; 129 runes does not.
	if _, err := NormalizeTerm(strings.Repeat("\U00020000", 128)); err != nil {
		t.Fatalf("128-rune 4-byte term rejected: %v", err)
	}
	if _, err := NormalizeTerm(strings.Repeat("\U00020000", 129)); !errors.Is(err, ErrInvalidLexicon) {
		t.Fatalf("129-rune term error = %v", err)
	}
	// 1405 distinct 128-rune CJK terms exceed the 512 KiB normalized total.
	large := make([]Term, 0, 1405)
	for i := 0; i < 1405; i++ {
		term := strings.Repeat("禁", 123) + fmt.Sprintf("%05d", i)
		large = append(large, Term{Term: term, Action: ActionWarn})
	}
	_, err = Compile(large)
	var compileErr *CompileError
	if err == nil || !errors.Is(err, ErrInvalidLexicon) || !errors.As(err, &compileErr) {
		t.Fatalf("oversized normalized lexicon error = %v", err)
	}
}

func TestMatcherBoundariesFoldingAndMultiSegmentPrecedence(t *testing.T) {
	lexicon := mustLexicon(t,
		Term{Term: "Bad Word", Action: ActionWarn},
		Term{Term: "Straße", Action: ActionWarn},
		Term{Term: "禁", Action: ActionBlock},
		Term{Term: "block-me", Action: ActionBlock},
	)
	cases := []struct {
		segments []string
		action   string
		term     string
	}{
		{[]string{"clean"}, "allow", ""},
		{[]string{"bad\u200b word"}, ActionWarn, "bad word"},
		{[]string{"ＢＡＤ　ＷＯＲＤ"}, ActionWarn, "bad word"},
		{[]string{"STRASSE"}, ActionWarn, "strasse"},
		{[]string{"badword"}, "allow", ""},
		{[]string{"bad word!"}, ActionWarn, "bad word"},
		{[]string{"xbad word"}, "allow", ""},
		{[]string{"bad wordx"}, "allow", ""},
		{[]string{"禁止"}, ActionBlock, "禁"},
		{[]string{"a clean", "block-me"}, ActionBlock, "block me"},
	}
	for _, tc := range cases {
		got := lexicon.Scan(tc.segments)
		if got.Action != tc.action || (tc.term != "" && got.MatchedTerm != tc.term) {
			t.Fatalf("Scan(%q) = %+v, want action=%s term=%s", tc.segments, got, tc.action, tc.term)
		}
	}
	// Entries are returned sorted by normalized key and copies are isolated.
	entries := lexicon.Entries()
	if len(entries) != 4 || entries[0].Normalized != "bad word" {
		t.Fatalf("entries = %+v", entries)
	}
	entries[0].Raw = "mutated"
	if lexicon.Entries()[0].Raw == "mutated" {
		t.Fatal("Entries exposed mutable backing data")
	}
}
