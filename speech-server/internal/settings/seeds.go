package settings

import (
	"fmt"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/store"
)

// ProfileFromSeed validates the first-boot keyword-profile seed. It returns nil
// when the seed has no keywords, which is how a deployment ships no profile.
// The profile grammar, limits, and duplicate rules are owned by
// keywords.Profile.Validate.
func ProfileFromSeed(seed config.ProfileSeed) (*store.KeywordProfile, error) {
	phrases := splitKeywords(seed.Keywords)
	if len(phrases) == 0 {
		return nil, nil
	}
	profile := keywords.Profile{
		ID:       seed.ID,
		Label:    strings.TrimSpace(seed.Label),
		Purpose:  seed.Purpose,
		Match:    keywords.MatchMode(seed.Match),
		Confirm:  keywords.ConfirmMode(seed.Confirm),
		Enabled:  true,
		Keywords: phrases,
	}
	if err := profile.Validate(); err != nil {
		return nil, fmt.Errorf("keyword profile seed %q: %w", seed.ID, err)
	}
	return &store.KeywordProfile{
		ID:       profile.ID,
		Label:    profile.Label,
		Purpose:  profile.Purpose,
		Match:    string(profile.Match),
		Confirm:  string(profile.Confirm),
		Enabled:  true,
		Keywords: profile.Keywords,
		Revision: 1,
	}, nil
}

// splitKeywords parses the comma-separated seed, trims every entry, and
// collapses whitespace runs. Empty entries are ignored so a trailing comma is
// harmless. A comma is always the list separator, so no seeded phrase can
// contain one; every other grammar rule is keywords.Profile.Validate's job.
func splitKeywords(raw string) []string {
	phrases := make([]string, 0, keywords.MaxKeywords)
	for _, entry := range strings.Split(raw, ",") {
		if phrase := keywords.NormalizePhrase(entry); phrase != "" {
			phrases = append(phrases, phrase)
		}
	}
	return phrases
}
