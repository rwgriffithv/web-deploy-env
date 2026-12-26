package moderation

import (
	"sort"
	"unicode/utf8"
)

// Verdict is the result of scanning one or more user-authored segments.
type Verdict struct {
	Action      string
	MatchedTerm string
}

type pattern struct {
	term   string
	runes  []rune
	action string
}

type node struct {
	next    map[rune]int
	fail    int
	outputs []int
}

// Lexicon is an immutable compiled matcher plus canonical entries.
type Lexicon struct {
	entries  []Entry
	patterns []pattern
	nodes    []node
}

type CompileError struct {
	Message string
}

func (e *CompileError) Error() string { return e.Message }

func (e *CompileError) Unwrap() error { return ErrInvalidLexicon }

func invalidLexicon(message string) error {
	return &CompileError{Message: message}
}

// Compile validates a lexicon and builds the immutable matcher. Empty input is
// valid and produces a matcher that always allows.
func Compile(terms []Term) (*Lexicon, error) {
	if len(terms) > MaxLexiconTerms {
		return nil, invalidLexicon("too many terms")
	}
	entries := make([]Entry, 0, len(terms))
	seen := make(map[string]bool, len(terms))
	totalNormBytes := 0
	for _, raw := range terms {
		switch raw.Action {
		case ActionWarn, ActionBlock:
		default:
			return nil, invalidLexicon("invalid action")
		}
		normalized, err := NormalizeTerm(raw.Term)
		if err != nil {
			return nil, invalidLexicon("invalid term")
		}
		if seen[normalized] {
			return nil, invalidLexicon("duplicate normalized term")
		}
		seen[normalized] = true
		totalNormBytes += len(normalized)
		if totalNormBytes > MaxLexiconNormBytes {
			return nil, invalidLexicon("lexicon too large")
		}
		entries = append(entries, Entry{Normalized: normalized, Raw: raw.Term, Action: raw.Action})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Normalized < entries[j].Normalized
	})
	lexicon := &Lexicon{entries: entries}
	if len(entries) == 0 {
		return lexicon, nil
	}
	patterns := make([]pattern, 0, len(entries))
	for _, entry := range entries {
		patterns = append(patterns, pattern{
			term:   entry.Normalized,
			runes:  []rune(entry.Normalized),
			action: entry.Action,
		})
	}
	lexicon.patterns = patterns
	lexicon.buildAutomaton()
	return lexicon, nil
}

func (l *Lexicon) buildAutomaton() {
	l.nodes = []node{{}}
	for index, item := range l.patterns {
		state := 0
		for _, r := range item.runes {
			if l.nodes[state].next == nil {
				l.nodes[state].next = map[rune]int{}
			}
			next, ok := l.nodes[state].next[r]
			if !ok {
				next = len(l.nodes)
				l.nodes = append(l.nodes, node{})
				l.nodes[state].next[r] = next
			}
			state = next
		}
		l.nodes[state].outputs = append(l.nodes[state].outputs, index)
	}
	queue := make([]int, 0, len(l.nodes))
	for _, next := range l.nodes[0].next {
		l.nodes[next].fail = 0
		queue = append(queue, next)
	}
	for len(queue) > 0 {
		state := queue[0]
		queue = queue[1:]
		for r, next := range l.nodes[state].next {
			failure := l.nodes[state].fail
			for failure != 0 {
				if _, ok := l.nodes[failure].next[r]; ok {
					break
				}
				failure = l.nodes[failure].fail
			}
			if target, ok := l.nodes[failure].next[r]; ok && target != next {
				failure = target
			}
			l.nodes[next].fail = failure
			l.nodes[next].outputs = append(l.nodes[next].outputs, l.nodes[failure].outputs...)
			queue = append(queue, next)
		}
	}
	// Keep output ordering deterministic (normalized lexicon order).
	for i := range l.nodes {
		if len(l.nodes[i].outputs) > 1 {
			sort.Ints(l.nodes[i].outputs)
		}
	}
}

// Entries returns a copy of the canonical lexicon entries.
func (l *Lexicon) Entries() []Entry {
	if l == nil {
		return []Entry{}
	}
	out := make([]Entry, len(l.entries))
	copy(out, l.entries)
	return out
}

func boundaryOK(runes []rune, start, end int, first, last rune) bool {
	if start > 0 && asciiWordRune(first) && asciiWordRune(runes[start-1]) {
		return false
	}
	if end+1 < len(runes) && asciiWordRune(last) && asciiWordRune(runes[end+1]) {
		return false
	}
	return true
}

// Scan evaluates segments in order. Any block match wins; otherwise the first
// warn match is returned. No regex engine is used.
func (l *Lexicon) Scan(segments []string) Verdict {
	if l == nil || len(l.patterns) == 0 {
		return Verdict{Action: "allow"}
	}
	firstWarn := ""
	for _, segment := range segments {
		if segment == "" {
			continue
		}
		normalized, err := NormalizeText(segment)
		if err != nil || normalized == "" {
			continue
		}
		runes := []rune(normalized)
		state := 0
		for index, r := range runes {
			for state != 0 {
				if _, ok := l.nodes[state].next[r]; ok {
					break
				}
				state = l.nodes[state].fail
			}
			if next, ok := l.nodes[state].next[r]; ok {
				state = next
			} else {
				state = 0
			}
			for _, patternIndex := range l.nodes[state].outputs {
				item := l.patterns[patternIndex]
				start := index - len(item.runes) + 1
				if start < 0 || !boundaryOK(runes, start, index, item.runes[0], item.runes[len(item.runes)-1]) {
					continue
				}
				if item.action == ActionBlock {
					return Verdict{Action: ActionBlock, MatchedTerm: item.term}
				}
				if firstWarn == "" {
					firstWarn = item.term
				}
			}
		}
	}
	if firstWarn != "" {
		return Verdict{Action: ActionWarn, MatchedTerm: firstWarn}
	}
	return Verdict{Action: "allow"}
}

// ValidateText verifies a moderationText field without persisting it.
func ValidateText(raw string) bool {
	return utf8.ValidString(raw) && len(raw) <= ModerationTextMaxByte
}
