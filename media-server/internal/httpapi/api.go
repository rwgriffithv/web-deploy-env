package httpapi

import (
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/maintenance"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/poster"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/variants"
)

const maxPaginateOffset = 1<<53 - 1

func clamp(value, min, maxValue int) int {
	if value < min {
		return min
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

// intQuery mirrors the TypeScript helper: absent, non-numeric, NaN, and
// infinite values fall back; fractions floor; results are clamped.
func intQuery(raw string, fallback, min, maxValue int) int {
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return fallback
	}
	return clamp(int(math.Floor(parsed)), min, maxValue)
}

func toFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		parsed, err := strconv.ParseFloat(v, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func parseTTL(value any, fallback int) int {
	parsed, ok := toFloat(value)
	if !ok || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed <= 0 {
		return fallback
	}
	return clamp(int(math.Floor(parsed)), 60, 3600)
}

func asRecord(body any) map[string]any {
	if record, ok := body.(map[string]any); ok {
		return record
	}
	return map[string]any{}
}

func parseAllowedKinds(value string) []store.MediaKind {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	kinds := []store.MediaKind{}
	for _, entry := range strings.Split(value, ",") {
		kind := store.MediaKind(strings.TrimSpace(entry))
		if kind.Valid() {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) == 0 {
		return nil
	}
	return kinds
}

func parseSignFile(file any, cfg config.Config, kind store.MediaKind) (string, error) {
	value, ok := file.(string)
	if !ok {
		return "", apierr.New(400, "file_required")
	}
	if originalPattern.MatchString(value) {
		return value, nil
	}
	if value == poster.FileName {
		if kind != store.KindVideo {
			return "", apierr.New(400, "invalid_file")
		}
		return value, nil
	}
	match := variantPattern.FindStringSubmatch(value)
	if match == nil || !variants.ValidFormat(match[2]) || !hasVariant(cfg, match[1]) {
		return "", apierr.New(400, "invalid_file")
	}
	return value, nil
}

// uploadFilename decodes the UTF-8 filename from its base64url header form.
// HTTP header values are byte-oriented; base64url keeps names portable and
// avoids relying on proxy charset handling.
func uploadFilename(r *http.Request) (string, error) {
	encoded := r.Header.Get("X-Filename-B64")
	if encoded == "" {
		return "upload", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", apierr.New(400, "invalid_filename_encoding")
	}
	if len(raw) == 0 {
		return "upload", nil
	}
	return string(raw), nil
}

func (s *Server) uploadMedia(w http.ResponseWriter, r *http.Request) error {
	filename, err := uploadFilename(r)
	if err != nil {
		return err
	}
	visibility := store.VisibilityPublic
	if r.Header.Get("X-Visibility") == "private" {
		visibility = store.VisibilityPrivate
	}
	temp := s.storage.CreateTempPath(".upload")
	contentType := r.Header.Get("Content-Type")
	// Fastify's built-in parsers buffer JSON and text bodies under the 1 MiB
	// limit before the handler sees them; everything else streams raw.
	buffered := strings.HasPrefix(contentType, "application/json") || strings.HasPrefix(contentType, "text/plain")
	if buffered {
		read, err := io.Copy(io.Discard, io.LimitReader(r.Body, config.JSONBodyLimit+1))
		if err != nil {
			_ = s.storage.Remove(temp)
			return err
		}
		if read > config.JSONBodyLimit {
			_ = s.storage.Remove(temp)
			return apierr.New(413, "payload_too_large")
		}
		// Fastify's parser consumed the body; the handler still opens an
		// (empty) temp file to ingest.
		if err := os.WriteFile(temp, nil, 0o644); err != nil {
			return err
		}
	} else {
		limit := int64(s.settings.Get("max_upload_mb")) * 1024 * 1024
		file, err := os.Create(temp)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(file, io.LimitReader(r.Body, limit+1))
		closeErr := file.Close()
		if copyErr != nil {
			_ = s.storage.Remove(temp)
			return copyErr
		}
		if closeErr != nil {
			_ = s.storage.Remove(temp)
			return closeErr
		}
		if written > limit {
			_ = s.storage.Remove(temp)
			return apierr.New(413, "payload_too_large")
		}
	}
	media, err := s.ingest.Ingest(r.Context(), temp, ingest.Options{
		OriginalName: filename,
		Visibility:   visibility,
		AllowedKinds: parseAllowedKinds(r.Header.Get("X-Allowed-Kinds")),
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, media)
	return nil
}

func (s *Server) listMedia(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	limit := intQuery(query.Get("limit"), 50, 1, 200)
	offset := intQuery(query.Get("offset"), 0, 0, maxPaginateOffset)
	var kind store.MediaKind
	switch store.MediaKind(query.Get("kind")) {
	case store.KindImage, store.KindVideo, store.KindAudio, store.KindDocument:
		kind = store.MediaKind(query.Get("kind"))
	}
	var visibility store.Visibility
	switch store.Visibility(query.Get("visibility")) {
	case store.VisibilityPublic, store.VisibilityPrivate:
		visibility = store.Visibility(query.Get("visibility"))
	}
	items, err := s.db.ListMedia(store.ListOptions{Limit: limit, Offset: offset, Kind: kind, Visibility: visibility})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "limit": limit, "offset": offset})
	return nil
}

func (s *Server) mediaOr404(r *http.Request) (*store.MediaRow, error) {
	mediaID := r.PathValue("mediaId")
	if !storage.IsValidHash(mediaID) {
		return nil, apierr.New(404, "not_found")
	}
	media, err := s.db.GetMedia(mediaID)
	if err != nil {
		return nil, err
	}
	if media == nil {
		return nil, apierr.New(404, "not_found")
	}
	return media, nil
}

func (s *Server) referencedOr404(r *http.Request) (*store.MediaRow, error) {
	mediaID := r.PathValue("mediaId")
	if !storage.IsValidHash(mediaID) {
		return nil, apierr.New(404, "not_found")
	}
	media, err := s.db.GetReferencedMedia(mediaID)
	if err != nil {
		return nil, err
	}
	if media == nil {
		return nil, apierr.New(404, "not_found")
	}
	return media, nil
}

func (s *Server) getMedia(w http.ResponseWriter, r *http.Request) error {
	media, err := s.mediaOr404(r)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, media)
	return nil
}

func (s *Server) deleteMedia(w http.ResponseWriter, r *http.Request) error {
	media, err := s.mediaOr404(r)
	if err != nil {
		return err
	}
	// Normal replacement/deletion goes through references. This endpoint is
	// admin cleanup for an unreferenced asset (rejected upload, failed ref
	// write, abuse takedown). A referenced asset is never silently detached.
	unlock := s.locks.Lock(media.BlobID)
	result, err := s.db.DeleteUnreferencedAsset(r.Context(), media.ID)
	unlock()
	if err != nil {
		switch {
		case errors.Is(err, store.ErrAssetReferenced):
			return apierr.New(409, "asset_referenced")
		case errors.Is(err, store.ErrAssetNotFound):
			return apierr.New(404, "not_found")
		default:
			return err
		}
	}
	s.wakeDeletions()
	writeJSON(w, http.StatusOK, map[string]bool{"success": true, "purged": result.BlobPurged})
	return nil
}

func (s *Server) signMedia(w http.ResponseWriter, r *http.Request) error {
	media, err := s.referencedOr404(r)
	if err != nil {
		return err
	}
	if s.cfg.SigningSecret == "" {
		return apierr.New(503, "signing_secret_not_configured")
	}
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record := asRecord(body)
	file, err := parseSignFile(record["file"], s.cfg, media.Kind)
	if err != nil {
		return err
	}
	ttl := parseTTL(record["ttl"], s.settings.Get("private_url_ttl"))
	exp := time.Now().Unix() + int64(ttl)
	urlPath := "/media/private/" + media.ID + "/" + file
	sig := token.SignURLPath(s.cfg.SigningSecret, urlPath, exp)
	writeJSON(w, http.StatusOK, map[string]any{
		"url": urlPath + "?exp=" + strconv.FormatInt(exp, 10) + "&sig=" + sig,
		"exp": exp,
		"ttl": ttl,
	})
	return nil
}

func (s *Server) createUploadGrant(w http.ResponseWriter, r *http.Request) error {
	if s.cfg.SigningSecret == "" {
		return apierr.New(503, "signing_secret_not_configured")
	}
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	record := asRecord(body)
	maxAllowed := int64(s.settings.Get("max_upload_mb")) * 1024 * 1024
	maxBytes := maxAllowed
	if parsed, ok := toFloat(record["maxBytes"]); ok && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed != 0 {
		maxBytes = int64(clamp(int(parsed), 1, int(maxAllowed)))
	}
	ttl := parseTTL(record["ttl"], 900)
	value := token.CreateUploadGrant(s.cfg.SigningSecret, maxBytes, time.Duration(ttl)*time.Second, time.Now())
	writeJSON(w, http.StatusOK, map[string]any{
		"token":     value,
		"maxBytes":  maxBytes,
		"exp":       time.Now().Unix() + int64(ttl),
		"uploadUrl": "/media/uploads",
	})
	return nil
}

func (s *Server) getSettings(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":    s.settings.All(),
		"definitions": s.settings.Definitions(),
		"variants":    s.cfg.Variants,
	})
	return nil
}

func (s *Server) patchSettings(w http.ResponseWriter, r *http.Request) error {
	body, err := readJSON(w, r)
	if err != nil {
		return err
	}
	updated, err := s.settings.Update(asRecord(body))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": updated})
	return nil
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) error {
	usage, err := s.db.UsageBytes()
	if err != nil {
		return err
	}
	media, variantCount, err := s.db.CountMedia()
	if err != nil {
		return err
	}
	referenced, err := s.db.CountReferencedAssets(r.Context())
	if err != nil {
		return err
	}
	references, err := s.db.CountReferences(r.Context())
	if err != nil {
		return err
	}
	pending, err := s.db.CountFileDeletions(r.Context())
	if err != nil {
		return err
	}
	status := maintenance.Status{}
	if s.runner != nil {
		status = s.runner.Status()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"uptimeSeconds":        int(time.Since(s.started).Seconds() + 0.5),
		"counters":             s.counters.Snapshot(),
		"storage":              map[string]int64{"bytes": usage, "media": int64(referenced), "assets": int64(media), "variants": int64(variantCount)},
		"settings":             s.settings.All(),
		"maintenance":          status,
		"pendingFileDeletions": pending,
		"references":           references,
		"missingFiles":         status.MissingFiles,
	})
	return nil
}

func (s *Server) maintenanceGC(w http.ResponseWriter, r *http.Request) error {
	if s.runner == nil {
		return apierr.New(503, "maintenance_not_started")
	}
	result, err := s.runner.Run(r.Context())
	if err != nil {
		var apiErr *apierr.Error
		if errors.As(err, &apiErr) && apiErr.Status == 409 {
			return err
		}
		// Partial success: every task ran independently, so report both the
		// completed work and the joined errors.
		writeJSON(w, http.StatusOK, map[string]any{
			"result": result,
			"errors": []string{err.Error()},
		})
		return nil
	}
	writeJSON(w, http.StatusOK, result)
	return nil
}
