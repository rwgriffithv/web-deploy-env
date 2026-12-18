package httpapi

import (
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

// The types in this file are the message service's HTTP response contract.
// Handlers pass them to writeJSON instead of map literals, so the wire shape
// is documented and compiler-checked.

type errorResponse struct {
	Error string `json:"error"`
}

type healthResponse struct {
	Status string `json:"status"`
}

type successResponse struct {
	Success bool `json:"success"`
}

type sendResponse struct {
	Message          store.Message    `json:"message"`
	Deliveries       []store.Delivery `json:"deliveries"`
	IdempotentReplay bool             `json:"idempotentReplay"`
}

type inboxItemResponse struct {
	Delivery store.Delivery `json:"delivery"`
	Message  store.Message  `json:"message"`
}

type inboxListResponse struct {
	Items      []inboxItemResponse `json:"items"`
	NextCursor *string             `json:"nextCursor,omitempty"`
}

type inboxDetailResponse struct {
	Delivery store.Delivery `json:"delivery"`
	Message  store.Message  `json:"message"`
}

type deliveryResponse struct {
	Delivery store.Delivery `json:"delivery"`
}

type outboxListResponse struct {
	Items      []store.Message `json:"items"`
	NextCursor *string         `json:"nextCursor,omitempty"`
}

type outboxDetailResponse struct {
	Message    store.Message    `json:"message"`
	Deliveries []store.Delivery `json:"deliveries"`
	EmailJobs  []store.EmailJob `json:"emailJobs"`
}

type addressResponse struct {
	Address        *string `json:"address"`
	Verified       bool    `json:"verified"`
	ForwardToEmail bool    `json:"forwardToEmail"`
}

type preferencesResponse struct {
	Success        bool `json:"success"`
	ForwardToEmail bool `json:"forwardToEmail"`
}

type settingsListResponse struct {
	Settings    map[string]int        `json:"settings"`
	Definitions []settings.Definition `json:"definitions"`
}

type settingsUpdateResponse struct {
	Settings map[string]int `json:"settings"`
}

type messageStorageStats struct {
	Messages    int64 `json:"messages"`
	Deliveries  int64 `json:"deliveries"`
	Unread      int64 `json:"unread"`
	Read        int64 `json:"read"`
	Archived    int64 `json:"archived"`
	SoftDeleted int64 `json:"softDeleted"`
	Addresses   int64 `json:"addresses"`
	Tombstones  int64 `json:"tombstones"`
	Preferences int64 `json:"preferences"`
}

type statsResponse struct {
	UptimeSeconds int64                   `json:"uptimeSeconds"`
	Counters      metrics.CounterSnapshot `json:"counters"`
	Storage       messageStorageStats     `json:"storage"`
	EmailJobs     store.EmailJobStats     `json:"emailJobs"`
}

type retryEmailResponse struct {
	Success  bool           `json:"success"`
	EmailJob store.EmailJob `json:"emailJob"`
}

type gcResponse struct {
	Result store.GcResult `json:"result"`
}
