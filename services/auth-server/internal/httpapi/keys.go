package httpapi

import (
	"net/http"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/access"
	"github.com/rwgriffithv/web-deploy-env/services/auth-server/internal/settings"
)

func (s *Server) listKeys(w http.ResponseWriter, _ *http.Request) error {
	entries := s.keys.Keys()
	items := make([]keyResponse, 0, len(entries))
	for _, entry := range entries {
		items = append(items, keyWire(entry))
	}
	s.writeJSON(w, 200, keyListResponse{Keys: items})
	return nil
}

func (s *Server) rotateKey(w http.ResponseWriter, r *http.Request) error {
	if _, err := decodeObject[rotateKeyRequest](w, r, nil); err != nil {
		return err
	}
	now := time.Now()
	// Use the maximum permitted settings, not the current values: lowering a
	// TTL must never retire a key while tokens issued under the older value
	// are still valid.
	retireAfter := int64(settings.Maximum("access_ttl_seconds"))
	if capabilityTTL := int64(settings.Maximum("capability_max_ttl_seconds")); capabilityTTL > retireAfter {
		retireAfter = capabilityTTL
	}
	retireAfter += int64(settings.Maximum("clock_skew_seconds")) + 300
	entry, err := s.keys.Rotate(now.Unix(), now.Unix()+retireAfter)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "key.rotated", map[string]any{
		"kid": entry.KID, "retireAfterSeconds": retireAfter,
	}, nil)
	s.writeJSON(w, 200, keyRotateResponse{Key: keyWire(entry)})
	return nil
}

func (s *Server) emergencyRotateKey(w http.ResponseWriter, r *http.Request) error {
	if _, err := decodeObject[rotateKeyRequest](w, r, nil); err != nil {
		return err
	}
	now := time.Now().Unix()
	entry, retired, err := s.keys.EmergencyRotate(now)
	if err != nil {
		return err
	}
	revoked, err := s.db.RevokeAllSessionsGlobal(r.Context(), "emergency_rotation", now)
	if err != nil {
		return err
	}
	access.Audit(r.Context(), s.db, nil, "key.emergency_rotated", map[string]any{
		"kid": entry.KID, "retiredKeys": retired, "sessionsRevoked": revoked,
	}, nil)
	if err := s.keys.CleanupRetiredKeyFiles(); err != nil {
		s.logger.Warn("emergency key file cleanup failed", "err", err)
	}
	s.writeJSON(w, 200, keyRotateResponse{
		Key: keyWire(entry), RetiredKeys: retired, SessionsRevoked: revoked,
	})
	return nil
}
