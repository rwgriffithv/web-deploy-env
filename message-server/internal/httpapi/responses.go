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
	Message              store.Message          `json:"message"`
	Deliveries           []store.Delivery       `json:"deliveries"`
	EmailJobs            []store.EmailJob       `json:"emailJobs"`
	Group                *store.GroupRef        `json:"group,omitempty"`
	Thread               *store.ThreadRef       `json:"thread,omitempty"`
	Fanout               *store.FanoutSummary   `json:"fanout,omitempty"`
	RecipientLimit       int                    `json:"recipientLimit"`
	DeliverySummary      *store.DeliverySummary `json:"deliverySummary,omitempty"`
	EmailJobSummary      *store.EmailJobSummary `json:"emailJobSummary,omitempty"`
	NextDeliveriesCursor *string                `json:"nextDeliveriesCursor,omitempty"`
	NextEmailJobsCursor  *string                `json:"nextEmailJobsCursor,omitempty"`
	DeliveriesHasMore    bool                   `json:"deliveriesHasMore"`
	EmailJobsHasMore     bool                   `json:"emailJobsHasMore"`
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

type groupResponse struct {
	Group store.Group `json:"group"`
}

type createGroupResponse struct {
	Group   store.Group `json:"group"`
	Created bool        `json:"created"`
}

type groupListResponse struct {
	Groups     []store.Group `json:"groups"`
	NextCursor *string       `json:"nextCursor,omitempty"`
}

type groupMembersResponse struct {
	Members    []store.GroupMember `json:"members"`
	NextCursor *string             `json:"nextCursor,omitempty"`
}

type groupMemberResponse struct {
	Member store.GroupMember `json:"member"`
}

type membershipBatchResponse struct {
	Added             int `json:"added"`
	Removed           int `json:"removed"`
	Unchanged         int `json:"unchanged"`
	MemberCount       int `json:"memberCount"`
	MembershipVersion int `json:"membershipVersion"`
}

type messageItemResponse struct {
	Message  store.Message             `json:"message"`
	Delivery *store.DeliveryProjection `json:"delivery,omitempty"`
	Thread   *store.ThreadSummary      `json:"thread,omitempty"`
}

type groupMessagesResponse struct {
	Messages   []messageItemResponse `json:"messages"`
	NextCursor *string               `json:"nextCursor,omitempty"`
}

type threadResponse struct {
	Thread store.Thread `json:"thread"`
	// CallerIsParticipant is present only for standalone threads and reports
	// whether the caller is in the participant set, so clients never have to
	// scan the participant directory to decide reply eligibility.
	CallerIsParticipant *bool `json:"callerIsParticipant,omitempty"`
}

type threadMessagesResponse struct {
	Messages   []messageItemResponse `json:"messages"`
	NextCursor *string               `json:"nextCursor,omitempty"`
}

type threadParticipantsResponse struct {
	Participants []store.ThreadParticipant `json:"participants"`
	NextCursor   *string                   `json:"nextCursor,omitempty"`
}

type fanoutView struct {
	State             string  `json:"state"`
	AudienceKind      string  `json:"audienceKind"`
	GroupID           *string `json:"groupId,omitempty"`
	MembershipVersion *int    `json:"membershipVersion,omitempty"`
	RecipientLimit    int     `json:"recipientLimit"`
	TargetCount       int     `json:"targetCount"`
	DeliveredCount    int     `json:"deliveredCount"`
	Attempts          int     `json:"attempts"`
}

type conversationResponse struct {
	Message          store.Message `json:"message"`
	Thread           *store.Thread `json:"thread,omitempty"`
	Fanout           *fanoutView   `json:"fanout,omitempty"`
	IdempotentReplay bool          `json:"idempotentReplay"`
}

type fanoutAdminJob struct {
	MessageID         string  `json:"messageId"`
	AudienceKind      string  `json:"audienceKind"`
	GroupID           *string `json:"groupId,omitempty"`
	State             string  `json:"state"`
	MembershipVersion *int    `json:"membershipVersion,omitempty"`
	TargetCount       int     `json:"targetCount"`
	DeliveredCount    int     `json:"deliveredCount"`
	Attempts          int     `json:"attempts"`
	LastError         *string `json:"lastError,omitempty"`
	FailedAt          *int64  `json:"failedAt,omitempty"`
	CreatedAt         int64   `json:"createdAt"`
	UpdatedAt         int64   `json:"updatedAt"`
}

type fanoutListResponse struct {
	Jobs       []fanoutAdminJob `json:"jobs"`
	NextCursor *string          `json:"nextCursor,omitempty"`
}

type fanoutRetryResponse struct {
	Success bool           `json:"success"`
	Job     fanoutAdminJob `json:"job"`
}
