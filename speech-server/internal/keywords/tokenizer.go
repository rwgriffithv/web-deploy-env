package keywords

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"

	sentencepiece "github.com/tggo/goSentencePiece"
)

// Tokenizer converts text into the KWS model's token pieces. The interface
// isolates the SentencePiece dependency so it can be replaced without touching
// the profile model, compiler, or protocol.
type Tokenizer interface {
	Encode(text string) ([]string, error)
}

// SentencePieceTokenizer is the model-backed Tokenizer used in production. It
// wraps the pinned pure-Go SentencePiece implementation with the KWS model's
// bpe.model.
type SentencePieceTokenizer struct {
	tokenizer *sentencepiece.Tokenizer
}

// NewSentencePieceTokenizer loads the KWS model's bpe.model.
func NewSentencePieceTokenizer(modelPath string) (*SentencePieceTokenizer, error) {
	tokenizer, err := sentencepiece.NewTokenizer(modelPath)
	if err != nil {
		return nil, fmt.Errorf("load KWS tokenizer %q: %w", modelPath, err)
	}
	return &SentencePieceTokenizer{tokenizer: tokenizer}, nil
}

// Encode returns the token pieces for text.
func (t *SentencePieceTokenizer) Encode(text string) ([]string, error) {
	pieces, err := t.tokenizer.EncodeAsPieces(text)
	if err != nil {
		return nil, fmt.Errorf("tokenize keyword: %w", err)
	}
	return pieces, nil
}

// loadVocab reads a sherpa tokens.txt vocabulary. Each line is a piece and a
// numeric ID separated by whitespace; the piece may itself contain spaces.
func loadVocab(path string) (map[string]struct{}, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read KWS vocabulary %q: %w", path, err)
	}
	vocab := make(map[string]struct{})
	for number, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		separator := strings.LastIndexFunc(line, unicode.IsSpace)
		if separator <= 0 {
			return nil, fmt.Errorf("KWS vocabulary %q line %d: expected a piece and an id", path, number+1)
		}
		piece := line[:separator]
		if _, err := strconv.Atoi(strings.TrimSpace(line[separator+1:])); err != nil {
			return nil, fmt.Errorf("KWS vocabulary %q line %d: invalid id: %w", path, number+1, err)
		}
		if _, duplicate := vocab[piece]; duplicate {
			return nil, fmt.Errorf("KWS vocabulary %q line %d: duplicate piece %q", path, number+1, piece)
		}
		vocab[piece] = struct{}{}
	}
	if len(vocab) == 0 {
		return nil, fmt.Errorf("KWS vocabulary %q is empty", path)
	}
	return vocab, nil
}
