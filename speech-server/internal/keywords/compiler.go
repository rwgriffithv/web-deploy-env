package keywords

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// ErrUnknownToken reports a phrase that the KWS model tokenizes to <unk> or to
// a piece absent from tokens.txt.
var ErrUnknownToken = errors.New("keyword contains an unknown KWS token")

// Compiler compiles plain phrases into sherpa keyword lines against one loaded
// tokenizer and vocabulary. It is safe for concurrent use after NewCompiler.
type Compiler struct {
	tokenizer Tokenizer
	vocab     map[string]struct{}
}

// NewCompiler loads the pinned KWS bpe.model and tokens.txt.
func NewCompiler(modelPath, tokensPath string) (*Compiler, error) {
	tokenizer, err := NewSentencePieceTokenizer(modelPath)
	if err != nil {
		return nil, err
	}
	vocab, err := loadVocab(tokensPath)
	if err != nil {
		return nil, err
	}
	return &Compiler{tokenizer: tokenizer, vocab: vocab}, nil
}

type compiledKeyword struct {
	id     string
	tokens []string
}

// line renders one sherpa keyword line:
// "<tokens> @<keyword id> :<score> #<threshold>".
func (k compiledKeyword) line(score, threshold float64) string {
	return strings.Join(k.tokens, " ") + " @" + k.id +
		" :" + formatNumber(score) + " #" + formatNumber(threshold)
}

func formatNumber(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// Compile validates the profile, uppercases and tokenizes every phrase, and
// returns a buffer of sherpa keyword lines. A phrase that produces <unk> or a
// token absent from tokens.txt is rejected. The profile's Enabled flag does not
// participate: disabled profiles are still compiled on write so a bad one is
// caught before it is enabled.
func (c *Compiler) Compile(profile Profile, score, threshold float64) (*CompileBuffer, error) {
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	compiled := make([]compiledKeyword, 0, len(profile.Keywords))
	for _, raw := range profile.Keywords {
		phrase := NormalizePhrase(raw)
		tokens, err := c.tokenizer.Encode(strings.ToUpper(phrase))
		if err != nil {
			return nil, fmt.Errorf("keyword %q: %w", phrase, err)
		}
		if len(tokens) == 0 {
			return nil, fmt.Errorf("%w: keyword %q is empty", ErrUnknownToken, phrase)
		}
		for _, token := range tokens {
			if token == "<unk>" {
				return nil, fmt.Errorf("%w: keyword %q contains <unk>", ErrUnknownToken, phrase)
			}
			if _, known := c.vocab[token]; !known {
				return nil, fmt.Errorf("%w: keyword %q token %q", ErrUnknownToken, phrase, token)
			}
		}
		compiled = append(compiled, compiledKeyword{id: KeywordID(phrase), tokens: tokens})
	}
	buffer := &CompileBuffer{keywords: compiled}
	buffer.Rebuild(score, threshold)
	return buffer, nil
}

// CompileBuffer is a concurrency-safe compiled profile snapshot. Keyword lines
// are joined with "/" for NewKeywordStreamWithKeywords. Revision is the
// internal compile counter: a rebuild with new score/threshold settings
// increments it so new sessions can pin the newest revision.
type CompileBuffer struct {
	mu       sync.RWMutex
	keywords []compiledKeyword // immutable after Compile
	joined   string
	revision int64
}

// Rebuild re-renders every keyword line with new score and threshold settings
// and increments the revision. Existing sessions keep the buffer they pinned;
// readers see either the old or the new complete string, never a mix.
func (b *CompileBuffer) Rebuild(score, threshold float64) {
	lines := make([]string, len(b.keywords))
	for i, keyword := range b.keywords {
		lines[i] = keyword.line(score, threshold)
	}
	joined := strings.Join(lines, "/")
	b.mu.Lock()
	b.joined = joined
	b.revision++
	b.mu.Unlock()
}

// String returns the compiled keyword lines joined with "/".
func (b *CompileBuffer) String() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.joined
}

// Revision returns the current compile revision. It starts at 1 and increments
// on every Rebuild.
func (b *CompileBuffer) Revision() int64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.revision
}
