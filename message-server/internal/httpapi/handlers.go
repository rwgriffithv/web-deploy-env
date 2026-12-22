package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/store"
)

func (s *Server) health(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if !s.db.Ping(r.Context()) {
		s.writeJSON(w, http.StatusServiceUnavailable, healthResponse{Status: "unavailable"})
		return nil
	}
	s.writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
	return nil
}

func (s *Server) contract(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, authcontract.Contract())
	return nil
}

func (s *Server) readGrant(r *http.Request) (*authcap.ReadGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header.Get("Authorization"))
	if err != nil {
		return nil, err
	}
	return s.verifier.VerifyRead(r.Context(), tokenValue)
}

func (s *Server) addressGrant(r *http.Request) (*authcap.AddressGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header.Get("Authorization"))
	if err != nil {
		return nil, err
	}
	grant, err := s.verifier.VerifyAddress(r.Context(), tokenValue)
	if err != nil {
		return nil, err
	}
	if grant.Action != "manage" {
		return nil, authcap.ErrScope
	}
	return grant, nil
}

type listQuery struct {
	limit int
	state string
}

func parseListQuery(r *http.Request, withState bool) (listQuery, error) {
	query := listQuery{limit: 50}
	values := r.URL.Query()
	if raw := values.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 50 {
			return query, apierr.New(400, "invalid_request")
		}
		query.limit = parsed
	}
	if withState {
		state := values.Get("state")
		if state == "" {
			state = "active"
		}
		switch state {
		case "active", "archived", "all":
			query.state = state
		default:
			return query, apierr.New(400, "invalid_request")
		}
	}
	return query, nil
}

func (s *Server) inboxList(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if !grant.AllowsInbox() {
		return authcap.ErrScope
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	query, err := parseListQuery(r, true)
	if err != nil {
		return err
	}
	var cursor *store.SeqCursor
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		cursor, err = s.decodeInboxCursor(raw)
		if err != nil {
			return err
		}
	}
	rows, next, err := s.db.ListInbox(r.Context(), grant.AuthSub, query.state, query.limit, cursor)
	if err != nil {
		return err
	}
	items := make([]inboxItemResponse, 0, len(rows))
	for _, row := range rows {
		items = append(items, inboxItemResponse{Delivery: row.Delivery, Message: row.Message})
	}
	var nextCursor *string
	if next != nil {
		encoded, err := s.encodeInboxCursor(next.Seq)
		if err != nil {
			return err
		}
		nextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, inboxListResponse{
		Items:      items,
		NextCursor: nextCursor,
	})
	return nil
}

func (s *Server) inboxItem(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		return apierr.New(404, "not_found")
	}
	grant, err := s.readGrant(r)
	if err != nil {
		return err
	}
	if !grant.AllowsInbox() {
		return authcap.ErrScope
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	switch r.Method {
	case http.MethodGet:
		row, err := s.db.GetInboxDelivery(r.Context(), grant.AuthSub, id)
		if err != nil {
			return err
		}
		if row == nil {
			return apierr.New(404, "not_found")
		}
		s.writeJSON(w, http.StatusOK, inboxDetailResponse{
			Delivery: row.Delivery,
			Message:  row.Message,
		})
		return nil
	case http.MethodPatch:
		var request struct {
			State *string `json:"state"`
		}
		if err := decodeStrict(w, r, &request); err != nil {
			return err
		}
		if request.State == nil {
			return apierr.New(400, "invalid_request")
		}
		target := *request.State
		if target != store.DeliveryStateRead && target != store.DeliveryStateUnread &&
			target != store.DeliveryStateArchived {
			return apierr.New(400, "invalid_request")
		}
		delivery, err := s.db.UpdateInboxState(r.Context(), grant.AuthSub, id, target, s.nowUnix())
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, deliveryResponse{Delivery: *delivery})
		return nil
	default:
		if err := s.db.SoftDeleteDelivery(r.Context(), grant.AuthSub, id, s.nowUnix()); err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, successResponse{Success: true})
		return nil
	}
}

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
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	query, err := parseListQuery(r, false)
	if err != nil {
		return err
	}
	var cursor *store.Cursor
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		cursor, err = s.decodeCreatedCursor("outbox", raw)
		if err != nil {
			return err
		}
	}
	messages, next, err := s.db.ListOutbox(r.Context(), grant.Principal, query.limit, cursor)
	if err != nil {
		return err
	}
	if messages == nil {
		messages = []store.Message{}
	}
	var nextCursor *string
	if next != nil {
		encoded, err := s.encodeCreatedCursor("outbox", *next)
		if err != nil {
			return err
		}
		nextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, outboxListResponse{
		Items:      messages,
		NextCursor: nextCursor,
	})
	return nil
}

func parseOutboxLimit(values url.Values, name string) (int, error) {
	raw := values.Get(name)
	if raw == "" {
		return 100, nil
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 1 || parsed > 100 {
		return 0, apierr.New(400, "invalid_request")
	}
	return parsed, nil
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
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	id := r.PathValue("id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	values := r.URL.Query()
	deliveriesLimit, err := parseOutboxLimit(values, "deliveriesLimit")
	if err != nil {
		return err
	}
	emailJobsLimit, err := parseOutboxLimit(values, "emailJobsLimit")
	if err != nil {
		return err
	}
	deliveriesCursor, err := s.decodeOutboxCursor("outbox_deliveries", id, values.Get("deliveriesCursor"))
	if err != nil {
		return err
	}
	emailJobsCursor, err := s.decodeOutboxCursor("outbox_email_jobs", id, values.Get("emailJobsCursor"))
	if err != nil {
		return err
	}
	detail, err := s.db.GetOutboxDetail(r.Context(), grant.Principal, store.OutboxDetailQuery{
		MessageID:        id,
		DeliveriesLimit:  deliveriesLimit,
		DeliveriesCursor: deliveriesCursor,
		EmailJobsLimit:   emailJobsLimit,
		EmailJobsCursor:  emailJobsCursor,
	})
	if err != nil {
		return err
	}
	response := outboxDetailResponse{
		Message:           *detail.Message,
		Deliveries:        detail.Deliveries,
		EmailJobs:         detail.EmailJobs,
		Group:             detail.Group,
		Thread:            detail.Thread,
		Fanout:            detail.Fanout,
		RecipientLimit:    detail.Message.RecipientLimit,
		DeliverySummary:   detail.DeliverySummary,
		EmailJobSummary:   detail.EmailJobSummary,
		DeliveriesHasMore: detail.DeliveriesHasMore,
		EmailJobsHasMore:  detail.EmailJobsHasMore,
	}
	if detail.Deliveries == nil {
		response.Deliveries = []store.Delivery{}
	}
	if detail.EmailJobs == nil {
		response.EmailJobs = []store.EmailJob{}
	}
	if detail.NextDeliveriesCursor != nil {
		encoded, err := s.encodeOutboxCursor("outbox_deliveries", id, *detail.NextDeliveriesCursor)
		if err != nil {
			return err
		}
		response.NextDeliveriesCursor = &encoded
	}
	if detail.NextEmailJobsCursor != nil {
		encoded, err := s.encodeOutboxCursor("outbox_email_jobs", id, *detail.NextEmailJobsCursor)
		if err != nil {
			return err
		}
		response.NextEmailJobsCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}

func (s *Server) adminFanoutList(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	values := r.URL.Query()
	limit := 50
	if raw := values.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			return apierr.New(400, "invalid_request")
		}
		limit = parsed
	}
	state := values.Get("state")
	if state != "" && state != store.FanoutStatePending && state != store.FanoutStateSending &&
		state != store.FanoutStateComplete && state != store.FanoutStateFailed {
		return apierr.New(400, "invalid_request")
	}
	var cursor *store.FanoutJobCursor
	if raw := values.Get("cursor"); raw != "" {
		decoded, err := s.decodeFanoutCursor(raw)
		if err != nil {
			return err
		}
		cursor = decoded
	}
	jobs, next, err := s.db.ListFanoutJobs(r.Context(), state, limit, cursor)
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

func (s *Server) adminRetryFanout(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	id := r.PathValue("message_id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	job, err := s.db.RetryFailedFanoutJob(r.Context(), id,
		s.settings.Get("fanout_failed_retention_days"), s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, fanoutRetryResponse{
		Success: true,
		Job:     fanoutAdminJobFromStore(*job),
	})
	return nil
}

func validEmailAddress(raw string) bool {
	if len(raw) < 3 || len(raw) > 254 || strings.ContainsAny(raw, "\r\n") {
		return false
	}
	parsed, err := mail.ParseAddress(raw)
	return err == nil && parsed.Name == "" && parsed.Address == raw
}

func (s *Server) addresses(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		return apierr.New(404, "not_found")
	}
	grant, err := s.addressGrant(r)
	if err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		address, err := s.db.GetAddress(r.Context(), grant.AuthSub)
		if err != nil {
			return err
		}
		forward, err := s.db.GetPreference(r.Context(), grant.AuthSub)
		if err != nil {
			return err
		}
		response := addressResponse{ForwardToEmail: forward}
		if address != nil {
			value := address.Address
			response.Address = &value
			response.Verified = address.VerifiedAt != nil
		}
		s.writeJSON(w, http.StatusOK, response)
		return nil
	}
	if err := s.acquire(w, "address", grant.Principal); err != nil {
		return err
	}
	if r.Method == http.MethodDelete {
		if _, err := s.db.RemoveAddress(r.Context(), grant.AuthSub); err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, successResponse{Success: true})
		return nil
	}

	var request struct {
		Address         *string `json:"address"`
		VerificationURL *string `json:"verificationUrl"`
	}
	if err := decodeStrict(w, r, &request); err != nil {
		return err
	}
	if request.Address == nil || request.VerificationURL == nil {
		return apierr.New(400, "invalid_request")
	}
	if !validEmailAddress(*request.Address) {
		return apierr.New(400, "invalid_request")
	}
	if !validHTTPURL(*request.VerificationURL, 2048) {
		return apierr.New(400, "invalid_request")
	}
	parsedBase, _ := url.Parse(*request.VerificationURL)
	if !s.cfg.SMTP.Enabled() {
		return apierr.New(409, "email_disabled")
	}
	if config.URLOrigin(parsedBase) != s.cfg.PublicOrigin {
		return apierr.New(400, "invalid_request")
	}

	rawToken := make([]byte, 32)
	if _, err := rand.Read(rawToken); err != nil {
		return err
	}
	tokenValue := base64.RawURLEncoding.EncodeToString(rawToken)
	hash := sha256.Sum256([]byte(tokenValue))
	tokenHash := hex.EncodeToString(hash[:])
	query := parsedBase.Query()
	query.Set("token", tokenValue)
	parsedBase.RawQuery = query.Encode()
	verificationURL := parsedBase.String()

	now := s.nowUnix()
	if _, _, err := s.db.UpsertAddressAndEnqueueVerification(r.Context(), store.AddressUpsertInput{
		AuthSub:          grant.AuthSub,
		Address:          *request.Address,
		VerificationHash: tokenHash,
		VerificationURL:  verificationURL,
		Now:              now,
		ExpiresAt:        now + 3600,
		CooldownSeconds:  s.settings.Get("verification_resend_cooldown_seconds"),
	}); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}

func (s *Server) confirmAddress(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	grant, err := s.addressGrant(r)
	if err != nil {
		return err
	}
	if err := s.acquire(w, "address", grant.Principal); err != nil {
		return err
	}
	var request struct {
		Token *string `json:"token"`
	}
	if err := decodeStrict(w, r, &request); err != nil {
		return err
	}
	if request.Token == nil || *request.Token == "" || len(*request.Token) > 1024 {
		return apierr.New(400, "invalid_request")
	}
	sum := sha256.Sum256([]byte(*request.Token))
	if ok, err := s.db.ConfirmAddress(r.Context(), grant.AuthSub, hex.EncodeToString(sum[:]), s.nowUnix()); err != nil {
		return err
	} else if !ok {
		return store.ErrInvalidVerification
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}

func (s *Server) preferences(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPatch {
		return apierr.New(404, "not_found")
	}
	grant, err := s.addressGrant(r)
	if err != nil {
		return err
	}
	if err := s.acquire(w, "address", grant.Principal); err != nil {
		return err
	}
	var request struct {
		ForwardToEmail *bool `json:"forwardToEmail"`
	}
	if err := decodeStrict(w, r, &request); err != nil {
		return err
	}
	if request.ForwardToEmail == nil {
		return apierr.New(400, "invalid_request")
	}
	if err := s.db.SetPreference(r.Context(), grant.AuthSub, *request.ForwardToEmail, s.nowUnix()); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, preferencesResponse{
		Success:        true,
		ForwardToEmail: *request.ForwardToEmail,
	})
	return nil
}

func (s *Server) adminStats(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	snapshot, err := s.db.Stats(r.Context())
	if err != nil {
		return err
	}
	uptime := int64(s.nowTime().Sub(s.started).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	s.writeJSON(w, http.StatusOK, statsResponse{
		UptimeSeconds: uptime,
		Counters:      s.counters.Snapshot(),
		Storage: messageStorageStats{
			Messages:    snapshot.Messages,
			Deliveries:  snapshot.Deliveries,
			Unread:      snapshot.Unread,
			Read:        snapshot.Read,
			Archived:    snapshot.Archived,
			SoftDeleted: snapshot.SoftDeleted,
			Addresses:   snapshot.Addresses,
			Tombstones:  snapshot.Tombstones,
			Preferences: snapshot.Preferences,
		},
		EmailJobs: snapshot.EmailJobs,
	})
	return nil
}

func (s *Server) adminSettings(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPatch {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		s.writeJSON(w, http.StatusOK, settingsListResponse{
			Settings:    s.settings.All(),
			Definitions: s.settings.Definitions(),
		})
		return nil
	}
	if err := s.acquire(w, "settings_write", servicePrincipal); err != nil {
		return err
	}
	patch, err := decodeObjectMap(w, r)
	if err != nil {
		return err
	}
	updated, err := s.settings.Update(r.Context(), settings.Patch(patch))
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, settingsUpdateResponse{Settings: updated})
	return nil
}

func (s *Server) adminRetryEmail(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	id := r.PathValue("job_id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	job, err := s.db.RetryFailedEmailJob(r.Context(), id, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, retryEmailResponse{Success: true, EmailJob: *job})
	return nil
}

func (s *Server) adminGC(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if err := s.acquire(w, "gc", servicePrincipal); err != nil {
		return err
	}
	result, err := s.RunGC(r.Context())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, gcResponse{Result: result})
	return nil
}
