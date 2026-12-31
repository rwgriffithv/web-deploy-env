package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/cursor"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func (s *Server) outboxList(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if !grant.AllowsOutbox() {
		return authcap.ErrScope
	}
	values, err := queryValues(r, "limit", "cursor", "includeContent")
	if err != nil {
		return err
	}
	limit, err := parsePositiveLimit(values.Get("limit"), 50, 50)
	if err != nil {
		return err
	}
	includeContent, err := parseIncludeContent(values)
	if err != nil {
		return err
	}
	var createdCursor *store.Cursor
	if raw := values.Get("cursor"); raw != "" {
		createdCursor, err = s.decodeCreatedCursor(cursor.RouteOutbox, raw)
		if err != nil {
			return err
		}
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
	}
	messages, next, err := s.db.ListOutbox(r.Context(), grant.SourceApp, grant.Principal, limit, createdCursor)
	if err != nil {
		return err
	}
	items := make([]store.Message, 0, len(messages))
	for _, message := range messages {
		if !includeContent {
			message.ContentEnvelope = ""
		}
		items = append(items, message)
	}
	var nextCursor *string
	if next != nil {
		encoded, err := s.encodeCreatedCursor(cursor.RouteOutbox, *next)
		if err != nil {
			return err
		}
		nextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, outboxListResponse{
		Items:      items,
		NextCursor: nextCursor,
	})
	return nil
}

func (s *Server) outboxItem(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if !grant.AllowsOutbox() {
		return authcap.ErrScope
	}
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	values, err := queryValues(r, "deliveriesLimit", "deliveriesCursor")
	if err != nil {
		return err
	}
	deliveriesLimit, err := parsePositiveLimit(values.Get("deliveriesLimit"), 100, 100)
	if err != nil {
		return err
	}
	var deliveriesCursor *store.OutboxCursorPosition
	if raw := values.Get("deliveriesCursor"); raw != "" {
		deliveriesCursor, err = s.decodeOutboxCursor(cursor.RouteOutboxDeliveries, id, raw)
		if err != nil {
			return err
		}
	}
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
		return err
	}
	detail, err := s.db.GetOutboxDetail(r.Context(), grant.SourceApp, grant.Principal, store.OutboxDetailQuery{
		MessageID:        id,
		DeliveriesLimit:  deliveriesLimit,
		DeliveriesCursor: deliveriesCursor,
	})
	if err != nil {
		return err
	}
	response := outboxDetailResponse{
		Message:           *detail.Message,
		Deliveries:        detail.Deliveries,
		Group:             detail.Group,
		Thread:            detail.Thread,
		RecipientLimit:    detail.Message.RecipientLimit,
		DeliverySummary:   detail.DeliverySummary,
		DeliveriesHasMore: detail.DeliveriesHasMore,
	}
	if detail.Deliveries == nil {
		response.Deliveries = []store.Delivery{}
	}
	if detail.Fanout != nil {
		view := outboxFanoutResponse{
			State:             detail.Fanout.State,
			AudienceKind:      detail.Fanout.AudienceKind,
			GroupID:           detail.Fanout.GroupID,
			MembershipVersion: detail.Fanout.MembershipVersion,
			RecipientLimit:    detail.Fanout.RecipientLimit,
			TargetCount:       detail.Fanout.TargetCount,
			DeliveredCount:    detail.Fanout.DeliveredCount,
			Attempts:          detail.Fanout.Attempts,
			LastError:         detail.Fanout.LastError,
			FailedAt:          detail.Fanout.FailedAt,
		}
		response.Fanout = &view
	}
	if detail.NextDeliveriesCursor != nil {
		encoded, err := s.encodeOutboxCursor(cursor.RouteOutboxDeliveries, id, *detail.NextDeliveriesCursor)
		if err != nil {
			return err
		}
		response.NextDeliveriesCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}

// senderRetryFanout is the sender-only failed fanout retry. Service-token
// requests return 404 rather than exposing an admin mutation route.
func (s *Server) senderRetryFanout(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if authcap.HasBearerAuthorization(r.Header) {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if !grant.AllowsOutbox() {
		return authcap.ErrScope
	}
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if err := requireEmptyBody(w, r); err != nil {
		return err
	}
	if err := s.acquireSend(r.Context(), grant.Principal); err != nil {
		return err
	}
	job, err := s.db.RetrySenderFailedFanout(r.Context(), grant.SourceApp, grant.Principal,
		grant.AuthSub, id, s.settings.Get("fanout_failed_retention_days"), s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, fanoutRetryResponse{
		Success: true,
		Job:     fanoutAdminJobFromStore(*job),
	})
	return nil
}

func (s *Server) adminFanoutList(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	values, err := queryValues(r, "limit", "state", "cursor")
	if err != nil {
		return err
	}
	limit, err := parsePositiveLimit(values.Get("limit"), 50, 100)
	if err != nil {
		return err
	}
	state := values.Get("state")
	if state != "" && state != store.FanoutStatePending && state != store.FanoutStateSending &&
		state != store.FanoutStateComplete && state != store.FanoutStateFailed {
		return apierr.New(400, "invalid_request")
	}
	var cursorPosition *store.FanoutJobCursor
	if raw := values.Get("cursor"); raw != "" {
		decoded, err := s.decodeFanoutCursor(raw)
		if err != nil {
			return err
		}
		cursorPosition = decoded
	}
	jobs, next, err := s.db.ListFanoutJobs(r.Context(), state, limit, cursorPosition)
	if err != nil {
		return err
	}
	items := make([]fanoutAdminJob, 0, len(jobs))
	for _, job := range jobs {
		items = append(items, fanoutAdminJobFromStore(job))
	}
	response := fanoutListResponse{Jobs: items}
	if next != nil {
		encoded, err := s.encodeFanoutCursor(*next)
		if err != nil {
			return err
		}
		response.NextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}

func fanoutAdminJobFromStore(job store.FanoutJob) fanoutAdminJob {
	item := fanoutAdminJob{
		MessageID:      job.MessageID,
		AudienceKind:   job.AudienceKind,
		State:          job.State,
		TargetCount:    job.TargetCount,
		DeliveredCount: job.DeliveredCount,
		Attempts:       job.Attempts,
		LastError:      job.LastError,
		FailedAt:       job.FailedAt,
		CreatedAt:      job.CreatedAt,
		UpdatedAt:      job.UpdatedAt,
	}
	if job.AudienceKind == store.AudienceKindGroup {
		groupID := job.GroupID
		version := job.MembershipVersion
		item.GroupID = &groupID
		item.MembershipVersion = &version
	}
	return item
}
