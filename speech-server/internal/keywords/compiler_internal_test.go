package keywords

import (
	"errors"
	"testing"
)

type stubTokenizer struct {
	tokens []string
	err    error
}

func (s stubTokenizer) Encode(string) ([]string, error) { return s.tokens, s.err }

func stubProfile() Profile {
	return Profile{
		ID:       "interrupt",
		Label:    "Interrupt",
		Purpose:  "interrupt",
		Match:    MatchStandalone,
		Confirm:  ConfirmASR,
		Enabled:  true,
		Keywords: []string{"stop"},
	}
}

func TestCompileRejectsUnknownTokens(t *testing.T) {
	cases := map[string]stubTokenizer{
		"unk":    {tokens: []string{"▁ST", "<unk>"}},
		"absent": {tokens: []string{"▁ST", "NOT-IN-VOCAB"}},
		"empty":  {tokens: nil},
		"error":  {err: errors.New("tokenizer failed")},
	}
	for name, tokenizer := range cases {
		t.Run(name, func(t *testing.T) {
			compiler := &Compiler{tokenizer: tokenizer, vocab: map[string]struct{}{"▁ST": {}}}
			if _, err := compiler.Compile(stubProfile(), 3.0, 0.1); err == nil {
				t.Fatal("compile succeeded")
			}
		})
	}
}

func TestCompileAcceptsKnownTokens(t *testing.T) {
	compiler := &Compiler{
		tokenizer: stubTokenizer{tokens: []string{"▁ST", "O", "P"}},
		vocab:     map[string]struct{}{"▁ST": {}, "O": {}, "P": {}},
	}
	buffer, err := compiler.Compile(stubProfile(), 3.0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	if got := buffer.String(); got != "▁ST O P @stop :3 #0.1" {
		t.Fatalf("buffer = %q", got)
	}
}
