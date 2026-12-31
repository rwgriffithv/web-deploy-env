// Package authcontract owns the speech service's capability contract. The
// deployment seed copies the exposed purposes into auth; speech never reads the
// auth purpose registry at runtime. The contract is code, so changing it is a
// deploy rather than a runtime setting.
package authcontract

import (
	"encoding/json"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
)

const (
	// Version is the wire version of the speech capability contract.
	Version = 1
	// Audience is the JWT audience for every speech capability.
	Audience = "speech"

	PurposeSTT       = "speech_stt"
	PurposeInterrupt = "speech_interrupt"
	PurposePhrases   = "speech_phrases"
	PurposeTTS       = "speech_tts"

	// DefaultTTLSeconds and MaxTTLSeconds bound every speech capability.
	DefaultTTLSeconds = 600
	MaxTTLSeconds     = 3600
	// MaxMintsPerMinute bounds minting of each purpose.
	MaxMintsPerMinute = 120
)

const (
	sttSchema = `{
		"required": ["max_session_seconds"],
		"properties": {
			"max_session_seconds": {"type": "integer", "minimum": 60, "maximum": 3600}
		}
	}`

	phraseProfileSchema = `{
		"required": ["phrase_profile", "max_session_seconds"],
		"properties": {
			"phrase_profile": {"type": "string", "pattern": "^[a-z][a-z0-9_-]{0,31}$"},
			"max_session_seconds": {"type": "integer", "minimum": 60, "maximum": 3600}
		}
	}`

	ttsSchema = `{
		"required": ["max_chars", "max_requests"],
		"properties": {
			"max_chars": {"type": "integer", "minimum": 1, "maximum": 4000},
			"max_requests": {"type": "integer", "minimum": 1, "maximum": 1000}
		}
	}`
)

var purposes = map[string]contract.Purpose{
	PurposeSTT: {
		Name:                 PurposeSTT,
		Description:          "Stream one recognition session for STT.",
		Audience:             Audience,
		DefaultTTLSeconds:    DefaultTTLSeconds,
		MaxTTLSeconds:        MaxTTLSeconds,
		ClaimSchema:          json.RawMessage(sttSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    MaxMintsPerMinute,
	},
	PurposeInterrupt: {
		Name:                 PurposeInterrupt,
		Description:          "Stream one ASR interrupt session with one phrase profile.",
		Audience:             Audience,
		DefaultTTLSeconds:    DefaultTTLSeconds,
		MaxTTLSeconds:        MaxTTLSeconds,
		ClaimSchema:          json.RawMessage(phraseProfileSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    MaxMintsPerMinute,
	},
	PurposePhrases: {
		Name:                 PurposePhrases,
		Description:          "Stream one recognition session with phrase matches on finalized text.",
		Audience:             Audience,
		DefaultTTLSeconds:    DefaultTTLSeconds,
		MaxTTLSeconds:        MaxTTLSeconds,
		ClaimSchema:          json.RawMessage(phraseProfileSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    MaxMintsPerMinute,
	},
	PurposeTTS: {
		Name:                 PurposeTTS,
		Description:          "Synthesize bounded text to streaming audio.",
		Audience:             Audience,
		DefaultTTLSeconds:    DefaultTTLSeconds,
		MaxTTLSeconds:        MaxTTLSeconds,
		ClaimSchema:          json.RawMessage(ttsSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    MaxMintsPerMinute,
	},
}

// ReleasePurposes returns the four release purposes in contract order.
func ReleasePurposes() []string {
	return []string{PurposeSTT, PurposeInterrupt, PurposePhrases, PurposeTTS}
}

// RecognitionPurposes returns the purposes exposed by recognition-only
// deployments: speech_stt, speech_interrupt, and speech_phrases. TTS is added
// only when the release image has the synthesis engine.
func RecognitionPurposes() []string {
	return []string{PurposeSTT, PurposeInterrupt, PurposePhrases}
}

func build(names []string) contract.Contract {
	exposed := make([]contract.Purpose, 0, len(names))
	for _, name := range names {
		exposed = append(exposed, purposes[name])
	}
	return contract.Contract{Version: Version, Audience: Audience, Purposes: exposed}
}

// ReleaseContract is the full four-purpose contract implemented by the
// release image.
func ReleaseContract() contract.Contract {
	return build(ReleasePurposes())
}

// RecognitionContract is the recognition-only contract: speech_stt,
// speech_interrupt, and speech_phrases.
func RecognitionContract() contract.Contract {
	return build(RecognitionPurposes())
}

// ExposedContract selects the one contract a process exposes from its loaded
// capabilities: the release contract when the TTS engine is available and the
// recognition-only contract otherwise. Startup computes it once and passes the
// same value to the verifier and HTTP server.
func ExposedContract(ttsAvailable bool) contract.Contract {
	if ttsAvailable {
		return ReleaseContract()
	}
	return RecognitionContract()
}

// Purpose returns one purpose definition by name.
func Purpose(name string) (contract.Purpose, bool) {
	purpose, ok := purposes[name]
	return purpose, ok
}

// IsStreamPurpose reports whether name may be presented on the recognition
// endpoint.
func IsStreamPurpose(name string) bool {
	return name == PurposeSTT || name == PurposeInterrupt || name == PurposePhrases
}

// IsSynthesisPurpose reports whether name may be presented on the synthesis
// endpoint.
func IsSynthesisPurpose(name string) bool {
	return name == PurposeTTS
}
