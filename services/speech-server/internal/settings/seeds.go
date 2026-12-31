package settings

import (
	"fmt"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/store"
)

// ProfileFromSeed validates the first-boot phrase-profile seed. It returns nil
// when the seed has no phrases, which is how a deployment ships no profile.
// The profile grammar, limits, and duplicate rules are owned by
// phrases.Profile.Validate.
func ProfileFromSeed(seed config.ProfileSeed) (*store.PhraseProfile, error) {
	list := splitPhrases(seed.Phrases)
	if len(list) == 0 {
		return nil, nil
	}
	profile := phrases.Profile{
		ID:      seed.ID,
		Label:   strings.TrimSpace(seed.Label),
		Enabled: true,
		Phrases: list,
	}
	if err := profile.Validate(); err != nil {
		return nil, fmt.Errorf("phrase profile seed %q: %w", seed.ID, err)
	}
	return &store.PhraseProfile{
		ID:      profile.ID,
		Label:   profile.Label,
		Enabled: true,
		Phrases: profile.Phrases,
	}, nil
}

// splitPhrases parses the comma-separated seed, trims every entry, and
// normalizes whitespace, apostrophes, and hyphens. Empty entries are ignored so
// a trailing comma is harmless. A comma is always the list separator, so no
// seeded phrase can contain one; every other grammar rule is
// phrases.Profile.Validate's job.
func splitPhrases(raw string) []string {
	list := make([]string, 0, phrases.MaxPhrases)
	for _, entry := range strings.Split(raw, ",") {
		if phrase := phrases.NormalizePhrase(entry); phrase != "" {
			list = append(list, phrase)
		}
	}
	return list
}
