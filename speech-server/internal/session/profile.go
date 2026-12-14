package session

import (
	"strings"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
)

// ProfileSnapshot is the pinned keyword profile for one session: the full
// profile (keywords, match, confirm, enabled) plus the compiled keyword buffer.
// A profile update applies only to new sessions; the session also pins the
// buffer's rendered string at creation so a rebuild cannot change an active
// session's keywords.
type ProfileSnapshot struct {
	Profile keywords.Profile
	Buffer  *keywords.CompileBuffer
}

// pinProfile copies the caller's snapshot so later mutation of the store's
// slice cannot change the session's pinned profile.
func pinProfile(snapshot *ProfileSnapshot) *ProfileSnapshot {
	if snapshot == nil {
		return nil
	}
	profile := snapshot.Profile
	profile.Keywords = append([]string(nil), profile.Keywords...)
	return &ProfileSnapshot{Profile: profile, Buffer: snapshot.Buffer}
}

// kwsHit is one keyword detection resolved against the pinned profile.
type kwsHit struct {
	id     string
	phrase string
}

// lookup resolves a sherpa keyword result to a configured keyword. The result
// normally carries the compiled "@id" suffix; plain ids and phrases are also
// accepted. An unrecognized result fails closed: it is never emitted as a
// keyword event.
func (p *ProfileSnapshot) lookup(raw string) (kwsHit, bool) {
	if p == nil {
		return kwsHit{}, false
	}
	candidates := make([]string, 0, 3)
	if id, ok := keywordIDFromResult(raw); ok {
		candidates = append(candidates, id)
	}
	candidates = append(candidates, raw, normalizeKeywordResult(raw))
	for _, candidate := range candidates {
		candidate = strings.ToLower(strings.TrimSpace(candidate))
		if candidate == "" {
			continue
		}
		for _, phrase := range p.Profile.Keywords {
			if candidate == strings.ToLower(phrase) || candidate == keywords.KeywordID(phrase) {
				return kwsHit{id: keywords.KeywordID(phrase), phrase: phrase}, true
			}
		}
	}
	return kwsHit{}, false
}

// keywordIDFromResult extracts the token-safe id the compiler wrote after
// "@" in a sherpa keyword line.
func keywordIDFromResult(raw string) (string, bool) {
	index := strings.LastIndex(raw, "@")
	if index < 0 {
		return "", false
	}
	id := raw[index+1:]
	if end := strings.IndexAny(id, " :#"); end >= 0 {
		id = id[:end]
	}
	id = strings.TrimSpace(id)
	return id, id != ""
}

// normalizeKeywordResult turns the leftover sherpa token rendering into a
// comparable phrase: word markers become spaces and the score/threshold suffix
// is dropped.
func normalizeKeywordResult(raw string) string {
	if index := strings.IndexAny(raw, "@:#"); index >= 0 {
		raw = raw[:index]
	}
	raw = strings.ReplaceAll(raw, "▁", " ")
	return strings.Join(strings.Fields(raw), " ")
}
