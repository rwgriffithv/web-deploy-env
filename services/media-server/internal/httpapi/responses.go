package httpapi

import (
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/maintenance"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

// The types in this file are the media service's HTTP response contract.
// Handlers pass them to writeJSON instead of map literals, so the wire shape
// is documented and compiler-checked. Optional branches use pointers with
// omitempty; always-emitted booleans and counts never use omitempty.

type healthResponse struct {
	Status string `json:"status"`
}

type errorResponse struct {
	Error string `json:"error"`
}

type notFoundResponse struct {
	Message    string `json:"message"`
	Error      string `json:"error"`
	StatusCode int    `json:"statusCode"`
}

type successResponse struct {
	Success bool `json:"success"`
}

type mediaListResponse struct {
	Items  []store.MediaRow `json:"items"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

type deleteMediaResponse struct {
	Success bool `json:"success"`
	Purged  bool `json:"purged"`
}

type mediaSettingsResponse struct {
	Settings    map[string]int         `json:"settings"`
	Definitions []settings.Definition  `json:"definitions"`
	Variants    []config.VariantConfig `json:"variants"`
}

type settingsUpdateResponse struct {
	Settings map[string]int `json:"settings"`
}

type manifestBatchResponse struct {
	Items []derivatives.Manifest `json:"items"`
}

// storageStats exposes Media (referenced assets) and Assets (total asset rows)
// counts plus derivative status counts and ready derivative storage bytes.
type derivativeStorageStats struct {
	Pending int   `json:"pending"`
	Running int   `json:"running"`
	Ready   int   `json:"ready"`
	Failed  int   `json:"failed"`
	Bytes   int64 `json:"bytes"`
}

type storageStats struct {
	Bytes       int64                  `json:"bytes"`
	Media       int64                  `json:"media"`
	Assets      int64                  `json:"assets"`
	Derivatives derivativeStorageStats `json:"derivatives"`
}

type mediaStatsResponse struct {
	UptimeSeconds        int                     `json:"uptimeSeconds"`
	Counters             metrics.CounterSnapshot `json:"counters"`
	Storage              storageStats            `json:"storage"`
	Settings             map[string]int          `json:"settings"`
	Maintenance          maintenance.Status      `json:"maintenance"`
	PendingFileDeletions int                     `json:"pendingFileDeletions"`
	References           int                     `json:"references"`
	MissingFiles         int                     `json:"missingFiles"`
}

type gcPartialResponse struct {
	Result maintenance.GcResult `json:"result"`
	Errors []string             `json:"errors"`
}

type referenceResponse struct {
	Ref   *store.Reference `json:"ref"`
	Asset *store.MediaRow  `json:"asset"`
}

type referenceListResponse struct {
	Items  []store.ReferenceAsset `json:"items"`
	Total  int                    `json:"total"`
	Limit  int                    `json:"limit"`
	Offset int                    `json:"offset"`
}

type tagListResponse struct {
	Items  []store.Tag `json:"items"`
	Total  int         `json:"total"`
	Limit  int         `json:"limit"`
	Offset int         `json:"offset"`
}
