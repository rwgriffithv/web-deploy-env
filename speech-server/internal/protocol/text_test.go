package protocol

import "testing"

func TestSanitizeText(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"trim and collapse", "  LIST   FILES  ", "LIST FILES"},
		{"tabs and newlines", "A\tB\nC\r\nD", "A B C D"},
		{"unicode whitespace", "A\u00a0\u2003B\u3000C", "A B C"},
		{"control characters", "A\x00B\x07C\x1fD", "ABCD"},
		{"next line is whitespace", "\u0085A", "A"},
		{"empty", "", ""},
		{"whitespace only", " \t\n\u00a0 ", ""},
		{"invalid utf8 dropped", string([]byte{'A', 0xFF, 'B'}), "AB"},
		{"punctuation preserved", "PERIOD, COMMA; QUESTION MARK?", "PERIOD, COMMA; QUESTION MARK?"},
		{"spoken words preserved", "ENTER NEW LINE PERIOD", "ENTER NEW LINE PERIOD"},
		{"casing preserved", "LIST FILES", "LIST FILES"},
		{"apostrophes and hyphens", "DON'T STOP-WATCH", "DON'T STOP-WATCH"},
		{"design change skill", "DESIGN CHANGE SKILL", "DESIGN CHANGE SKILL"},
		{"no html escaping", "A < B & C > D", "A < B & C > D"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := SanitizeText(test.input); got != test.want {
				t.Fatalf("SanitizeText(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}
