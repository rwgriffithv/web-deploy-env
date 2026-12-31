package httpapi

import (
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/metrics"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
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

// sendResponse is the service-token sync plaintext result shape only.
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

type outboxFanoutResponse struct {
	State             string  `json:"state"`
	AudienceKind      string  `json:"audienceKind"`
	GroupID           *string `json:"groupId,omitempty"`
	MembershipVersion *int    `json:"membershipVersion,omitempty"`
	RecipientLimit    int     `json:"recipientLimit"`
	TargetCount       int     `json:"targetCount"`
	DeliveredCount    int     `json:"deliveredCount"`
	Attempts          int     `json:"attempts"`
	LastError         *string `json:"lastError,omitempty"`
	FailedAt          *int64  `json:"failedAt,omitempty"`
}

// outboxDetailResponse intentionally omits notification email jobs, skip
// reasons, preference outcomes, and all email-job pagination fields.
type outboxDetailResponse struct {
	Message              store.Message          `json:"message"`
	Deliveries           []store.Delivery       `json:"deliveries"`
	Group                *store.GroupRef        `json:"group,omitempty"`
	Thread               *store.ThreadSummary   `json:"thread,omitempty"`
	Fanout               *outboxFanoutResponse  `json:"fanout,omitempty"`
	RecipientLimit       int                    `json:"recipientLimit"`
	DeliverySummary      *store.DeliverySummary `json:"deliverySummary,omitempty"`
	NextDeliveriesCursor *string                `json:"nextDeliveriesCursor,omitempty"`
	DeliveriesHasMore    bool                   `json:"deliveriesHasMore"`
}

type addressResponse struct {
	Address  *string `json:"address"`
	Verified bool    `json:"verified"`
}

type preferencesResponse struct {
	Success     bool                          `json:"success"`
	Preferences store.NotificationPreferences `json:"preferences"`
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

type adminEmailJob struct {
	ID            string  `json:"id"`
	Purpose       string  `json:"purpose"`
	State         string  `json:"state"`
	Attempts      int     `json:"attempts"`
	NextAttemptAt *int64  `json:"nextAttemptAt"`
	CreatedAt     int64   `json:"createdAt"`
	UpdatedAt     int64   `json:"updatedAt"`
	SkipReason    *string `json:"skipReason"`
	LastError     *string `json:"lastError"`
	SentAt        *int64  `json:"sentAt"`
}

type adminEmailJobsResponse struct {
	Jobs       []adminEmailJob `json:"jobs"`
	NextCursor *string         `json:"nextCursor"`
}

type gcRunResponse struct {
	RunID      string         `json:"runId"`
	Trigger    string         `json:"trigger"`
	State      string         `json:"state"`
	StartedAt  int64          `json:"startedAt"`
	UpdatedAt  int64          `json:"updatedAt"`
	FinishedAt *int64         `json:"finishedAt"`
	ErrorCode  *string        `json:"errorCode"`
	Result     store.GcResult `json:"result"`
}

type gcStatusResponse struct {
	Run *gcRunResponse `json:"run"`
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
	Thread              store.Thread `json:"thread"`
	CallerIsParticipant *bool        `json:"callerIsParticipant,omitempty"`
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

type moderationActiveBanResponse struct {
	BannedUntil int64   `json:"bannedUntil"`
	Reason      *string `json:"reason,omitempty"`
}

type moderationUserWarningResponse struct {
	ID        string `json:"id"`
	Reason    string `json:"reason"`
	CreatedAt int64  `json:"createdAt"`
}

type moderationStatusResponse struct {
	ActiveBan *moderationActiveBanResponse    `json:"activeBan"`
	Warnings  []moderationUserWarningResponse `json:"warnings"`
}

type lexiconResponse struct {
	Revision  int      `json:"revision"`
	UpdatedAt int64    `json:"updatedAt"`
	Terms     []string `json:"terms"`
}

type moderationAdminBanResponse struct {
	BannedUntil int64   `json:"bannedUntil"`
	Reason      *string `json:"reason,omitempty"`
	IssuedBy    string  `json:"issuedBy"`
	IssuedAt    int64   `json:"issuedAt"`
	UpdatedAt   int64   `json:"updatedAt"`
}

type moderationAdminWarningResponse struct {
	ID             string  `json:"id"`
	Reason         string  `json:"reason"`
	IssuedBy       string  `json:"issuedBy"`
	CreatedAt      int64   `json:"createdAt"`
	AcknowledgedAt *int64  `json:"acknowledgedAt,omitempty"`
	RevokedAt      *int64  `json:"revokedAt,omitempty"`
	RevokedBy      *string `json:"revokedBy,omitempty"`
}

type moderationWarningSummaryResponse struct {
	Active       int `json:"active"`
	Acknowledged int `json:"acknowledged"`
	Revoked      int `json:"revoked"`
	Total        int `json:"total"`
}

type moderationUserDetailResponse struct {
	AuthSub        string                           `json:"authSub"`
	ActiveBan      *moderationAdminBanResponse      `json:"activeBan"`
	WarningSummary moderationWarningSummaryResponse `json:"warningSummary"`
	Warnings       []moderationAdminWarningResponse `json:"warnings"`
}

type moderationUserSummaryResponse struct {
	AuthSub                string                      `json:"authSub"`
	ActiveBan              *moderationAdminBanResponse `json:"activeBan"`
	UnacknowledgedWarnings int                         `json:"unacknowledgedWarnings"`
	TotalWarnings          int                         `json:"totalWarnings"`
}

type moderationSummariesResponse struct {
	Users []moderationUserSummaryResponse `json:"users"`
}

type moderationDirectoryUserResponse struct {
	AuthSub                string                      `json:"authSub"`
	ActiveBan              *moderationAdminBanResponse `json:"activeBan"`
	UnacknowledgedWarnings int                         `json:"unacknowledgedWarnings"`
	TotalWarnings          int                         `json:"totalWarnings"`
	LastWarningAt          *int64                      `json:"lastWarningAt"`
	LastBannedAt           *int64                      `json:"lastBannedAt"`
}

type moderationDirectoryResponse struct {
	Users  []moderationDirectoryUserResponse `json:"users"`
	Total  int                               `json:"total"`
	Limit  int                               `json:"limit"`
	Offset int                               `json:"offset"`
}

type moderationWarningEnvelope struct {
	Warning moderationAdminWarningResponse `json:"warning"`
}

type moderationBanEnvelope struct {
	Ban moderationAdminBanResponse `json:"ban"`
}

type moderationEventResponse struct {
	Seq       int64   `json:"seq"`
	Kind      string  `json:"kind"`
	AuthSub   *string `json:"authSub,omitempty"`
	Actor     string  `json:"actor"`
	Detail    *string `json:"detail,omitempty"`
	CreatedAt int64   `json:"createdAt"`
}

type moderationEventsResponse struct {
	Events     []moderationEventResponse `json:"events"`
	NextCursor *string                   `json:"nextCursor,omitempty"`
}
