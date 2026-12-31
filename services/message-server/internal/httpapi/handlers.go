package httpapi

import (
	"net/http"
	"net/url"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func (s *Server) health(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if !s.db.HealthPing(r.Context()) {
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
	tokenValue, err := authcap.CapabilityFromHeader(r.Header)
	if err != nil {
		return nil, err
	}
	return s.verifier.VerifyRead(r.Context(), tokenValue)
}

func (s *Server) addressGrant(r *http.Request) (*authcap.AddressGrant, error) {
	tokenValue, err := authcap.CapabilityFromHeader(r.Header)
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
	if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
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
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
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
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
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
		if err := requireEmptyBody(w, r); err != nil {
			return err
		}
		if err := s.acquire(r.Context(), "read", grant.Principal); err != nil {
			return err
		}
		if err := s.db.SoftDeleteDelivery(r.Context(), grant.AuthSub, id, s.nowUnix()); err != nil {
			return err
		}
		s.writeJSON(w, http.StatusOK, successResponse{Success: true})
		return nil
	}
}
