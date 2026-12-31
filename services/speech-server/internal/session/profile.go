package session

import (
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/phrases"
)

// ProfileSnapshot is the pinned phrase profile for one session purpose. A
// profile update applies only to new sessions; the session copies the phrase
// slice so later mutation of the store's slice cannot change an active session.
type ProfileSnapshot struct {
	Profile phrases.Profile
}

// pinProfile copies the caller's snapshot so later mutation of the store's
// slice cannot change the session's pinned profile.
func pinProfile(snapshot *ProfileSnapshot) *ProfileSnapshot {
	if snapshot == nil {
		return nil
	}
	profile := snapshot.Profile
	profile.Phrases = append([]string(nil), profile.Phrases...)
	return &ProfileSnapshot{Profile: profile}
}

// phraseHit is one detected phrase resolved against the pinned profile.
type phraseHit struct {
	id     string
	phrase string
}
