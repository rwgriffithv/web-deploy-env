package httpapi

import (
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/profiles"
	"github.com/rwgriffithv/web-deploy-env/services/speech-server/internal/settings"
)

// errorResponse is the stable error body: a snake_case code and no request
// content.
type errorResponse struct {
	Error string `json:"error"`
}

// settingsResponse is the effective settings plus their code-defined shape.
type settingsResponse struct {
	Settings    map[string]any        `json:"settings"`
	Definitions []settings.Definition `json:"definitions"`
}

// settingsUpdateResponse is returned by PATCH.
type settingsUpdateResponse struct {
	Settings map[string]any `json:"settings"`
}

// profilesResponse is the profile list envelope.
type profilesResponse struct {
	Profiles []profiles.Profile `json:"profiles"`
}

// deleteProfileResponse reports a successful delete.
type deleteProfileResponse struct {
	Deleted bool `json:"deleted"`
}

// healthResponse is readiness. Reason and Profile appear only when degraded.
type healthResponse struct {
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Profile string `json:"profile,omitempty"`
}
