package httpapi

import (
	"encoding/base64"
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
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/singleflight"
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

func parseSignFile(file any, cfg config.Config) (string, error) {
	value, ok := file.(string)
	if !ok {
		return "", apierr.New(400, "file_required")
	}
	if originalPattern.MatchString(value) {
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

func (s *Server) activeOr404(r *http.Request) (*store.MediaRow, error) {
	mediaID := r.PathValue("mediaId")
	if !storage.IsValidHash(mediaID) {
		return nil, apierr.New(404, "not_found")
	}
	media, err := s.db.GetActiveMedia(mediaID)
	if err != nil {
		return nil, err
	}
	if media == nil {
		return nil, apierr.New(404, "not_found")
	}
	return media, nil
}

func (s *Server) getMedia(w http.ResponseWriter, r *http.Request) error {
	media, err := s.activeOr404(r)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, media)
	return nil
}

func (s *Server) purgeBlobIfOrphaned(blobID, ext string) (bool, error) {
	variants, err := s.db.ListVariants(blobID)
	if err != nil {
		return false, err
	}
	removed, err := s.db.DeleteBlobIfOrphaned(blobID)
	if err != nil || !removed {
		return false, err
	}
	for _, variant := range variants {
		if path, err := s.storage.VariantPath(blobID, variant.Variant, variant.Format); err == nil {
			if err := s.storage.Remove(path); err != nil {
				s.logger.Warn("remove purged variant file", "path", path, "err", err)
			}
		}
	}
	if path, err := s.storage.OriginalPath(blobID, ext); err == nil {
		if err := s.storage.Remove(path); err != nil {
			s.logger.Warn("remove purged original file", "path", path, "err", err)
		}
	}
	return true, nil
}

func (s *Server) deleteMedia(w http.ResponseWriter, r *http.Request) error {
	media, err := s.activeOr404(r)
	if err != nil {
		return err
	}
	if r.URL.Query().Get("purge") != "true" {
		if _, err := s.db.SoftDelete(media.ID); err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]bool{"success": true, "purged": false})
		return nil
	}
	// Purge means "remove this reference". The blob and its bytes are removed
	// only when no other asset still references them.
	if _, err := s.db.DeleteAsset(media.ID); err != nil {
		return err
	}
	purged, err := s.purgeBlobIfOrphaned(media.BlobID, media.Ext)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true, "purged": purged})
	return nil
}

func (s *Server) signMedia(w http.ResponseWriter, r *http.Request) error {
	media, err := s.activeOr404(r)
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
	file, err := parseSignFile(record["file"], s.cfg)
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

func (s *Server) stats(w http.ResponseWriter, _ *http.Request) error {
	usage, err := s.db.UsageBytes()
	if err != nil {
		return err
	}
	media, variantCount, err := s.db.CountMedia()
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"uptimeSeconds": int(time.Since(s.started).Seconds() + 0.5),
		"counters":      s.counters.Snapshot(),
		"storage":       map[string]int64{"bytes": usage, "media": int64(media), "variants": int64(variantCount)},
		"settings":      s.settings.All(),
	})
	return nil
}

func (s *Server) maintenanceGC(w http.ResponseWriter, _ *http.Request) error {
	result, err := singleflight.Run(s.flight, func() (maintenance.GcResult, error) {
		return maintenance.RunGC(maintenance.Deps{
			DB:                    s.db,
			Storage:               s.storage,
			Settings:              s.settings,
			Flight:                s.flight,
			CleanUpExpiredUploads: s.tus.CleanUpExpiredUploads,
		})
	})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, result)
	return nil
}
