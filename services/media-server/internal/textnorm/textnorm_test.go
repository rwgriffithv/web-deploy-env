package textnorm

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeTagName(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		display string
		key     string
		wantErr error
	}{
		{name: "trims and collapses spaces and nbsp", raw: "  alpha \u00a0 beta  ",
			display: "alpha beta", key: "alpha beta"},
		{name: "collapses nbsp", raw: "alpha\u00a0\u00a0beta",
			display: "alpha beta", key: "alpha beta"},
		{name: "nfcs decomposed", raw: "Cafe\u0301",
			display: "Caf\u00e9", key: "caf\u00e9"},
		{name: "full folding eszett", raw: "Stra\u00dfe",
			display: "Stra\u00dfe", key: "strasse"},
		{name: "full folding uppercase eszett", raw: "STRASSE",
			display: "STRASSE", key: "strasse"},
		{name: "full folding ligature", raw: "\ufb00\u00df",
			display: "\ufb00\u00df", key: "ffss"},
		{name: "full folding final sigma", raw: "\u03a3\u03af\u03c3\u03c5\u03c6\u03bf\u03c2",
			display: "\u03a3\u03af\u03c3\u03c5\u03c6\u03bf\u03c2", key: "\u03c3\u03af\u03c3\u03c5\u03c6\u03bf\u03c3"},
		{name: "dotted capital I", raw: "\u0130",
			display: "\u0130", key: "i\u0307"},
		{name: "astral rune counts once", raw: "  \U0001F600  ",
			display: "\U0001F600", key: "\U0001F600"},
		{name: "64 runes allowed", raw: strings.Repeat("a", 64),
			display: strings.Repeat("a", 64), key: strings.Repeat("a", 64)},
		{name: "65 runes rejected", raw: strings.Repeat("a", 65),
			wantErr: ErrTagNameTooLong},
		{name: "empty rejected", raw: " \u00a0 ", wantErr: ErrTagNameEmpty},
		{name: "tab rejected", raw: "a\tb", wantErr: ErrDisallowedRune},
		{name: "newline rejected", raw: "a\nb", wantErr: ErrDisallowedRune},
		{name: "nel rejected", raw: "a\u0085b", wantErr: ErrDisallowedRune},
		{name: "line separator rejected", raw: "a\u2028b", wantErr: ErrDisallowedRune},
		{name: "paragraph separator rejected", raw: "a\u2029b", wantErr: ErrDisallowedRune},
		{name: "nul rejected", raw: "a\x00b", wantErr: ErrDisallowedRune},
		{name: "comma and semicolon allowed", raw: " Smith, John; Team ",
			display: "Smith, John; Team", key: "smith, john; team"},
		{name: "comma allowed at 64 runes", raw: strings.Repeat("a", 63) + ",",
			display: strings.Repeat("a", 63) + ",", key: strings.Repeat("a", 63) + ","},
		{name: "colon allowed", raw: "Topic: Media", display: "Topic: Media", key: "topic: media"},
		{name: "fullwidth punctuation allowed", raw: "a\uff0cb\uff1bc", display: "a\uff0cb\uff1bc", key: "a\uff0cb\uff1bc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			display, key, err := NormalizeTagName(tc.raw)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if display != tc.display || key != tc.key {
				t.Fatalf("display=%q key=%q, want %q %q", display, key, tc.display, tc.key)
			}
		})
	}
}

func TestNormalizeQuery(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		normalized string
		active     bool
		wantErr    error
	}{
		{name: "empty is no filter", raw: "", active: false},
		{name: "spaces are no filter", raw: " \u00a0 ", active: false},
		{name: "normalizes and folds", raw: "  Cafe\u0301  STRASSE ",
			normalized: "caf\u00e9 strasse", active: true},
		{name: "literal wildcard characters kept", raw: "%_\\.*",
			normalized: "%_\\.*", active: true},
		{name: "comma and semicolon kept in query", raw: "a,b;c",
			normalized: "a,b;c", active: true},
		{name: "128 runes allowed", raw: strings.Repeat("a", 128),
			normalized: strings.Repeat("a", 128), active: true},
		{name: "129 raw runes rejected", raw: strings.Repeat("a", 129),
			wantErr: ErrQueryTooLong},
		{name: "fold expansion over limit rejected", raw: strings.Repeat("\u00df", 128),
			wantErr: ErrQueryTooLong},
		{name: "tab rejected", raw: "a\tb", wantErr: ErrDisallowedRune},
		{name: "line separator rejected", raw: "a\u2028b", wantErr: ErrDisallowedRune},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, active, err := NormalizeQuery(tc.raw)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if active != tc.active || got != tc.normalized {
				t.Fatalf("got=%q active=%v, want %q %v", got, active, tc.normalized, tc.active)
			}
		})
	}
}

func TestFilenameSearchKey(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "controls mapped to spaces", raw: "a\tb\nc\u2028d.pdf", want: "a b c d.pdf"},
		{name: "nfd and fold", raw: "  Cafe\u0301   STRASSE.pdf ",
			want: "caf\u00e9 strasse.pdf"},
		{name: "nbsp collapsed", raw: "a\u00a0b", want: "a b"},
		{name: "wildcards preserved", raw: "100%_a\\b", want: "100%_a\\b"},
		{name: "comma and semicolon preserved", raw: "a,b;c.pdf", want: "a,b;c.pdf"},
		{name: "astral kept", raw: "img \U0001F600.png", want: "img \U0001F600.png"},
		{name: "empty", raw: " \t\n ", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FilenameSearchKey(tc.raw); got != tc.want {
				t.Fatalf("FilenameSearchKey(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
