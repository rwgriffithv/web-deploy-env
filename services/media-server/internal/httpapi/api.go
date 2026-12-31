package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/ingest"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/maintenance"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/uploadguard"
)

// maxPaginateOffset matches the TS helper's 2^53 bound in spirit but stays
// portable: on a 32-bit build an untyped 1<<53 converted to int would not
// compile. A 2^31-1 offset is far beyond any real table.
const maxPaginateOffset = math.MaxInt32

// intQuery mirrors the TypeScript helper: absent, non-numeric, NaN, and
// infinite values fall back; fractions floor; results are clamped. Clamp in
// float space before converting: int() on an out-of-range float is
// implementation-defined and can wrap to a negative value.
func intQuery(raw string, fallback, min, maxValue int) int {
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return fallback
	}
	floored := math.Floor(parsed)
	if floored < float64(min) {
		return min
	}
	if floored > float64(maxValue) {
		return maxValue
	}
	return int(floored)
}

// parseAllowedKinds validates the optional X-Allowed-Kinds header. An absent
// header means unrestricted (nil, nil). A present header must be one field
// value containing non-empty comma-separated lowercase kind names; duplicates
// are removed preserving first occurrence. Any malformed value is rejected.
func parseAllowedKinds(header http.Header) ([]store.MediaKind, error) {
	values := header.Values("X-Allowed-Kinds")
	if len(values) == 0 {
		return nil, nil
	}
	invalid := apierr.New(400, "invalid_allowed_kinds")
	if len(values) != 1 {
		return nil, invalid
	}
	kinds := []store.MediaKind{}
	seen := map[store.MediaKind]struct{}{}
	for _, entry := range strings.Split(values[0], ",") {
		token := strings.Trim(entry, " \t")
		kind := store.MediaKind(token)
		if token == "" || !kind.Valid() {
			return nil, invalid
		}
		if _, exists := seen[kind]; exists {
			continue
		}
		seen[kind] = struct{}{}
		kinds = append(kinds, kind)
	}
	return kinds, nil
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
	allowedKinds, err := parseAllowedKinds(r.Header)
	if err != nil {
		return err
	}
	filename, err := uploadFilename(r)
	if err != nil {
		return err
	}
	var visibility store.Visibility
	switch value := strings.TrimSpace(r.Header.Get("X-Visibility")); value {
	case "", string(store.VisibilityPublic):
		visibility = store.VisibilityPublic
	case string(store.VisibilityPrivate):
		visibility = store.VisibilityPrivate
	default:
		return apierr.New(400, "invalid_visibility")
	}

	uploadID, err := uploadguard.NewUploadID()
	if err != nil {
		return err
	}
	releaseRequest := s.guard.BeginRequest(uploadID)
	defer releaseRequest()

	releaseSlot, ok := s.guard.TryAcquireStream()
	if !ok {
		return apierr.NewRetryAfter(503, "upload_capacity_exhausted", 1)
	}
	paced := s.guard.Pace(
		r.Context(), r.Body, uploadguard.ServicePrincipal, releaseSlot, refreshResponseDeadlines(w),
	)
	defer paced.Finish()

	session, err := s.guard.AdmitInternal(r.Context(), uploadID)
	if err != nil {
		var apiErr *apierr.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests {
			s.counters.RateLimited().Add(1)
		}
		return err
	}

	failed := true
	failSession := func() {
		if !failed {
			return
		}
		failed = false
		s.failInternalUpload(r.Context(), session.UploadID)
	}
	defer failSession()

	temp := s.storage.CreateTempPath(".upload")
	limit := int64(s.settings.Get("max_upload_mb")) * 1024 * 1024
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o660)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(file, io.LimitReader(paced, limit+1))
	closeErr := file.Close()
	paced.Finish()
	s.recordInternalBytes(r.Context(), session.UploadID, paced.BytesRead())
	if copyErr != nil {
		_ = s.storage.Remove(temp)
		failSession()
		return copyErr
	}
	if closeErr != nil {
		_ = s.storage.Remove(temp)
		failSession()
		return closeErr
	}
	if written > limit {
		_ = s.storage.Remove(temp)
		failSession()
		return apierr.New(413, "payload_too_large")
	}
	media, err := s.ingest.Ingest(r.Context(), temp, ingest.Options{
		OriginalName:    filename,
		Visibility:      visibility,
		AllowedKinds:    allowedKinds,
		UploadSessionID: session.UploadID,
	})
	if err != nil {
		failSession()
		return err
	}
	failed = false
	s.writeJSON(w, http.StatusOK, media)
	return nil
}

func (s *Server) failInternalUpload(ctx context.Context, uploadID string) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := s.guard.FailSession(writeCtx, uploadID); err != nil {
		s.logger.Warn("internal upload session cleanup failed", "id", uploadID, "err", err)
	}
}

func (s *Server) recordInternalBytes(ctx context.Context, uploadID string, delivered int64) {
	if delivered <= 0 {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.guard.AddBytes(writeCtx, uploadID, delivered); err != nil {
		s.logger.Warn("internal upload bytes accounting failed", "id", uploadID, "err", err)
	}
}

func refreshResponseDeadlines(w http.ResponseWriter) func() {
	return func() {
		controller := http.NewResponseController(w)
		now := time.Now()
		_ = controller.SetReadDeadline(now.Add(60 * time.Second))
		_ = controller.SetWriteDeadline(now.Add(120 * time.Second))
	}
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
	items, err := s.db.ListMedia(r.Context(), store.ListOptions{Limit: limit, Offset: offset, Kind: kind, Visibility: visibility})
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, mediaListResponse{Items: items, Limit: limit, Offset: offset})
	return nil
}

func (s *Server) mediaOr404(r *http.Request) (*store.MediaRow, error) {
	mediaID := r.PathValue("mediaId")
	if !storage.IsValidHash(mediaID) {
		return nil, apierr.New(404, "not_found")
	}
	media, err := s.db.GetMedia(r.Context(), mediaID)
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
	s.writeJSON(w, http.StatusOK, media)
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
	s.writeJSON(w, http.StatusOK, deleteMediaResponse{Success: true, Purged: result.BlobPurged})
	return nil
}

func (s *Server) capabilityContract(w http.ResponseWriter, _ *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, authcontract.Contract())
	return nil
}

func (s *Server) getSettings(w http.ResponseWriter, _ *http.Request) error {
	s.writeJSON(w, http.StatusOK, mediaSettingsResponse{
		Settings:    s.settings.All(),
		Definitions: s.settings.Definitions(),
		Variants:    s.cfg.Variants,
	})
	return nil
}

func (s *Server) patchSettings(w http.ResponseWriter, r *http.Request) error {
	patch, err := decodeObject[settings.Patch](w, r, nil)
	if err != nil {
		return err
	}
	updated, err := s.settings.Update(r.Context(), patch)
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, settingsUpdateResponse{Settings: updated})
	return nil
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) error {
	usage, err := s.db.UsageBytes(r.Context())
	if err != nil {
		return err
	}
	assets, _, err := s.db.CountMedia(r.Context())
	if err != nil {
		return err
	}
	referenced, err := s.db.CountReferencedAssets(r.Context())
	if err != nil {
		return err
	}
	derivativeCounts, err := s.db.DerivativeStats(r.Context())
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
	s.writeJSON(w, http.StatusOK, mediaStatsResponse{
		UptimeSeconds: int(time.Since(s.started).Seconds() + 0.5),
		Counters:      s.counters.Snapshot(),
		Storage: storageStats{
			Bytes:  usage,
			Media:  int64(referenced),
			Assets: int64(assets),
			Derivatives: derivativeStorageStats{
				Pending: derivativeCounts.Pending,
				Running: derivativeCounts.Running,
				Ready:   derivativeCounts.Ready,
				Failed:  derivativeCounts.Failed,
				Bytes:   derivativeCounts.Bytes,
			},
		},
		Settings:             s.settings.All(),
		Maintenance:          status,
		PendingFileDeletions: pending,
		References:           references,
		MissingFiles:         status.MissingFiles,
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
		s.writeJSON(w, http.StatusOK, gcPartialResponse{
			Result: result,
			Errors: []string{err.Error()},
		})
		return nil
	}
	s.writeJSON(w, http.StatusOK, result)
	return nil
}
