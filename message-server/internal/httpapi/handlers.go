package httpapi

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/message-server/internal/cursor"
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

func parseInboxQuery(values url.Values) (state string, limit int, includeContent bool, err error) {
	state = values.Get("state")
	if state == "" {
		state = "active"
	}
	switch state {
	case "active", "archived", "all":
	default:
		return "", 0, false, apierr.New(400, "invalid_request")
	}
	limit, err = parsePositiveLimit(values.Get("limit"), 50, 50)
	if err != nil {
		return "", 0, false, err
	}
	includeContent, err = parseIncludeContent(values)
	if err != nil {
		return "", 0, false, err
	}
	return state, limit, includeContent, nil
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
	values, err := queryValues(r, "state", "limit", "cursor", "includeContent")
	if err != nil {
		return err
	}
	state, limit, includeContent, err := parseInboxQuery(values)
	if err != nil {
		return err
	}
	var seqCursor *store.SeqCursor
	if raw := values.Get("cursor"); raw != "" {
		seqCursor, err = s.decodeInboxCursor(raw)
		if err != nil {
			return err
		}
	}
	if err := s.acquire(w, "read", grant.Principal); err != nil {
		return err
	}
	rows, next, err := s.db.ListInbox(r.Context(), grant.AuthSub, state, limit, seqCursor)
	if err != nil {
		return err
	}
	items := make([]inboxItemResponse, 0, len(rows))
	for _, row := range rows {
		if !includeContent {
			row.Message.ContentEnvelope = ""
		}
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
	id := r.PathValue("id")
	if id == "" || !visibleString(id, 128) {
		return apierr.New(404, "not_found")
	}
	switch r.Method {
	case http.MethodGet:
		if _, err := queryValues(r); err != nil {
			return err
		}
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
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
		if _, err := queryValues(r); err != nil {
			return err
		}
		fields, err := readFields(w, r)
		if err != nil {
			return err
		}
		if err := rejectUnknownFields(fields, "state"); err != nil {
			return err
		}
		target, err := requiredStringField(fields, "state")
		if err != nil {
			return err
		}
		if target != store.DeliveryStateRead && target != store.DeliveryStateUnread &&
			target != store.DeliveryStateArchived {
			return apierr.New(400, "invalid_request")
		}
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
		delivery, err := s.db.UpdateInboxState(r.Context(), grant.AuthSub, id, target, s.nowUnix())
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, deliveryResponse{Delivery: *delivery})
		return nil
	default:
		if _, err := queryValues(r); err != nil {
			return err
		}
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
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
	if err := s.acquire(w, "read", grant.Principal); err != nil {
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
	if err := s.acquire(w, "read", grant.Principal); err != nil {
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
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authorization) >= 6 && strings.EqualFold(authorization[:6], "bearer") &&
		(len(authorization) == 6 || authorization[6] == ' ') {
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
	if r.ContentLength != 0 {
		body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
		if readErr != nil || len(body) != 0 {
			return apierr.New(400, "invalid_request")
		}
	}
	if err := s.acquireSend(w, grant.Principal); err != nil {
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
	if _, err := queryValues(r); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
		address, err := s.db.GetAddress(r.Context(), grant.AuthSub)
		if err != nil {
			return err
		}
		response := addressResponse{}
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
		if r.ContentLength != 0 {
			body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1))
			if readErr != nil || len(body) != 0 {
				return apierr.New(400, "invalid_request")
			}
		}
		if _, err := s.db.RemoveAddress(r.Context(), grant.AuthSub); err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, successResponse{Success: true})
		return nil
	}

	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "address", "verificationUrl"); err != nil {
		return err
	}
	address, err := requiredStringField(fields, "address")
	if err != nil {
		return err
	}
	verificationURL, err := requiredStringField(fields, "verificationUrl")
	if err != nil {
		return err
	}
	if !validEmailAddress(address) || !validHTTPURL(verificationURL, 2048) {
		return apierr.New(400, "invalid_request")
	}
	parsedBase, _ := url.Parse(verificationURL)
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
	verification := parsedBase.String()

	now := s.nowUnix()
	if _, _, err := s.db.UpsertAddressAndEnqueueVerification(r.Context(), store.AddressUpsertInput{
		AuthSub:          grant.AuthSub,
		Address:          address,
		VerificationHash: tokenHash,
		VerificationURL:  verification,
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
	if _, err := queryValues(r); err != nil {
		return err
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "token"); err != nil {
		return err
	}
	tokenValue, err := requiredStringField(fields, "token")
	if err != nil || tokenValue == "" || len(tokenValue) > 1024 {
		return apierr.New(400, "invalid_request")
	}
	if err := s.acquire(w, "address", grant.Principal); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(tokenValue))
	if ok, err := s.db.ConfirmAddress(r.Context(), grant.AuthSub, hex.EncodeToString(sum[:]), s.nowUnix()); err != nil {
		return err
	} else if !ok {
		return store.ErrInvalidVerification
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}

func parsePreferenceMuteArray(fields map[string]json.RawMessage, key string) ([]string, error) {
	raw, present := fields[key]
	if !present {
		return nil, apierr.New(400, "invalid_request")
	}
	values, err := stringArrayField(raw)
	if err != nil {
		return nil, err
	}
	return values, nil
}

func (s *Server) preferences(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		return apierr.New(404, "not_found")
	}
	grant, err := s.addressGrant(r)
	if err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		if err := s.acquire(w, "read", grant.Principal); err != nil {
			return err
		}
		prefs, err := s.db.GetNotificationPreferences(r.Context(), grant.AuthSub)
		if err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, preferencesResponse{Success: true, Preferences: prefs})
		return nil
	}
	fields, err := readFields(w, r)
	if err != nil {
		return err
	}
	if err := rejectUnknownFields(fields, "direct", "group", "thread",
		"mutedDirect", "mutedGroup", "mutedThread"); err != nil {
		return err
	}
	direct, err := requiredBoolField(fields, "direct")
	if err != nil {
		return err
	}
	group, err := requiredBoolField(fields, "group")
	if err != nil {
		return err
	}
	thread, err := requiredBoolField(fields, "thread")
	if err != nil {
		return err
	}
	mutedDirect, err := parsePreferenceMuteArray(fields, "mutedDirect")
	if err != nil {
		return err
	}
	mutedGroup, err := parsePreferenceMuteArray(fields, "mutedGroup")
	if err != nil {
		return err
	}
	mutedThread, err := parsePreferenceMuteArray(fields, "mutedThread")
	if err != nil {
		return err
	}
	if err := s.acquire(w, "address", grant.Principal); err != nil {
		return err
	}
	stored, err := s.db.PutNotificationPreferences(r.Context(), grant.AuthSub, store.NotificationPreferences{
		Direct:      direct,
		Group:       group,
		Thread:      thread,
		MutedDirect: mutedDirect,
		MutedGroup:  mutedGroup,
		MutedThread: mutedThread,
	}, s.nowUnix())
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, preferencesResponse{Success: true, Preferences: stored})
	return nil
}

func (s *Server) adminStats(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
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
		if _, err := queryValues(r); err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, settingsListResponse{
			Settings:    s.settings.All(),
			Definitions: s.settings.Definitions(),
		})
		return nil
	}
	if _, err := queryValues(r); err != nil {
		return err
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
	if _, err := queryValues(r); err != nil {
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
	if _, err := queryValues(r); err != nil {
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

var _ = strconv.Itoa
