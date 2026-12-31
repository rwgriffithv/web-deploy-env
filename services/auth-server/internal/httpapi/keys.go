package httpapi

import (
	"net/http"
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
