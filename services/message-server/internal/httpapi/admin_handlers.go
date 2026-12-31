package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/settings"
)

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
	if err := s.acquire(r.Context(), "settings_write", servicePrincipal); err != nil {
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
