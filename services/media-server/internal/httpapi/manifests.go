package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

const (
	minBatchManifestIDs = 1
	maxBatchManifestIDs = 256
)

func manifestConfig(cfg config.Config) derivatives.ManifestConfig {
	variants := make([]derivatives.Variant, 0, len(cfg.Variants))
	for _, variant := range cfg.Variants {
		variants = append(variants, derivatives.Variant{Name: variant.Name, Width: variant.Width})
	}
	return derivatives.ManifestConfig{Variants: variants, PosterWidth: cfg.PosterWidth}
}

func manifestFromMedia(media *store.MediaRow, rows []store.DerivativeRow, cfg derivatives.ManifestConfig) derivatives.Manifest {
	derivRows := make([]derivatives.ManifestDerivative, 0, len(rows))
	for _, row := range rows {
		derivRows = append(derivRows, derivatives.ManifestDerivative{
			Variant:    row.Variant,
			Format:     row.Format,
			Role:       row.Role,
			Status:     row.Status,
			Mime:       row.Mime,
			VideoCodec: row.VideoCodec,
			AudioCodec: row.AudioCodec,
			Width:      row.Width,
			Height:     row.Height,
			DurationMs: row.DurationMs,
			Size:       row.Size,
		})
	}
	return derivatives.BuildManifest(derivatives.ManifestAsset{
		ID:           media.ID,
		BlobID:       media.BlobID,
		OriginalName: media.OriginalName,
		Kind:         string(media.Kind),
		Mime:         media.Mime,
		Ext:          media.Ext,
		Size:         media.Size,
		Width:        media.Width,
		Height:       media.Height,
		DurationMs:   media.DurationMs,
	}, derivRows, cfg)
}

func (s *Server) getManifest(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	assetID := r.PathValue("assetId")
	if !storage.IsValidHash(assetID) {
		return apierr.New(404, "not_found")
	}
	media, err := s.db.GetMedia(r.Context(), assetID)
	if err != nil {
		return err
	}
	if media == nil {
		return apierr.New(404, "not_found")
	}
	rows, err := s.db.ListDerivatives(r.Context(), media.BlobID)
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, manifestFromMedia(media, rows, manifestConfig(s.cfg)))
	return nil
}

func parseBatchManifestIDs(w http.ResponseWriter, r *http.Request) ([]string, error) {
	body, err := readBody(w, r)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, apierr.New(400, "invalid_request_body")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var payload struct {
		AssetIDs []json.RawMessage `json:"assetIds"`
	}
	if err := decoder.Decode(&payload); err != nil {
		return nil, apierr.New(400, "invalid_request_body")
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, apierr.New(400, "invalid_request_body")
	}
	if len(payload.AssetIDs) < minBatchManifestIDs || len(payload.AssetIDs) > maxBatchManifestIDs {
		return nil, apierr.New(400, "invalid_request_body")
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(payload.AssetIDs))
	for _, raw := range payload.AssetIDs {
		var id string
		if err := json.Unmarshal(raw, &id); err != nil || !storage.IsValidHash(id) {
			return nil, apierr.New(400, "invalid_request_body")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func (s *Server) batchManifests(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	ids, err := parseBatchManifestIDs(w, r)
	if err != nil {
		return err
	}
	mediaByID, err := s.db.ListMediaByIDs(r.Context(), ids)
	if err != nil {
		return err
	}
	blobIDs := []string{}
	seenBlob := map[string]bool{}
	found := make([]*store.MediaRow, 0, len(ids))
	for _, id := range ids {
		media := mediaByID[id]
		if media == nil {
			continue
		}
		found = append(found, media)
		if !seenBlob[media.BlobID] {
			seenBlob[media.BlobID] = true
			blobIDs = append(blobIDs, media.BlobID)
		}
	}
	rowsByBlob, err := s.db.ListDerivativesByBlobs(r.Context(), blobIDs)
	if err != nil {
		return err
	}
	cfg := manifestConfig(s.cfg)
	items := make([]derivatives.Manifest, 0, len(found))
	for _, media := range found {
		items = append(items, manifestFromMedia(media, rowsByBlob[media.BlobID], cfg))
	}
	s.writeJSON(w, http.StatusOK, manifestBatchResponse{Items: items})
	return nil
}
