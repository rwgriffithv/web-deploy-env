package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

const maxReferencePayload = 4096

var (
	namespacePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	refKeyPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	prefixPattern    = regexp.MustCompile(`^[A-Za-z0-9._:-]{0,127}$`)
)

func referenceParams(r *http.Request) (string, string, error) {
	namespace := r.PathValue("namespace")
	key := r.PathValue("key")
	if !namespacePattern.MatchString(namespace) {
		return "", "", apierr.New(400, "invalid_namespace")
	}
	if !refKeyPattern.MatchString(key) {
		return "", "", apierr.New(400, "invalid_ref_key")
	}
	return namespace, key, nil
}

func referenceStoreError(err error) error {
	switch {
	case errors.Is(err, store.ErrAssetNotFound):
		return apierr.New(404, "asset_not_found")
	case errors.Is(err, store.ErrAssetReferenced):
		return apierr.New(409, "asset_referenced")
	case errors.Is(err, store.ErrReferenceMissing):
		return apierr.New(404, "reference_not_found")
	default:
		return err
	}
}

// parseReferencePayload accepts any valid JSON value up to the size cap. The
// media service never inspects application fields such as file/kind/mime.
func parseReferencePayload(value any) (json.RawMessage, error) {
	if value == nil {
		return json.RawMessage(`{}`), nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, apierr.New(400, "invalid_payload")
	}
	if len(encoded) > maxReferencePayload {
		return nil, apierr.New(413, "payload_too_large")
	}
	if !json.Valid(encoded) {
		return nil, apierr.New(400, "invalid_payload")
	}
	return encoded, nil
}

func (s *Server) putReference(w http.ResponseWriter, r *http.Request) error {
	namespace, key, err := referenceParams(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[putReferenceRequest](w, r, apierr.New(400, "invalid_reference_body"))
	if err != nil {
		return err
	}
	assetID := request.AssetID.Value()
	if !request.AssetID.Valid() || !storage.IsValidHash(assetID) {
		return apierr.New(400, "invalid_asset_id")
	}
	payload, err := parseReferencePayload(request.Payload.Any())
	if err != nil {
		return err
	}
	ref, asset, err := s.db.PutReference(r.Context(), store.NewReference{
		Namespace: namespace,
		Key:       key,
		AssetID:   assetID,
		Payload:   payload,
	})
	if err != nil {
		return referenceStoreError(err)
	}
	s.writeJSON(w, http.StatusOK, referenceResponse{Ref: ref, Asset: asset})
	return nil
}

func (s *Server) getReference(w http.ResponseWriter, r *http.Request) error {
	namespace, key, err := referenceParams(r)
	if err != nil {
		return err
	}
	ref, asset, err := s.db.GetReference(r.Context(), namespace, key)
	if err != nil {
		return err
	}
	if ref == nil {
		return apierr.New(404, "reference_not_found")
	}
	s.writeJSON(w, http.StatusOK, referenceResponse{Ref: ref, Asset: asset})
	return nil
}

// listReferences supports parent-owned library/collection pages. The prefix
// is an exact string prefix, not a SQL LIKE pattern.
func (s *Server) listReferences(w http.ResponseWriter, r *http.Request) error {
	query := r.URL.Query()
	namespace := query.Get("namespace")
	if !namespacePattern.MatchString(namespace) {
		return apierr.New(400, "invalid_namespace")
	}
	prefix := query.Get("prefix")
	if !prefixPattern.MatchString(prefix) {
		return apierr.New(400, "invalid_prefix")
	}
	limit := intQuery(query.Get("limit"), 50, 1, 200)
	offset := intQuery(query.Get("offset"), 0, 0, maxPaginateOffset)
	items, total, err := s.db.ListReferences(r.Context(), namespace, prefix, limit, offset)
	if err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, referenceListResponse{
		Items: items, Total: total, Limit: limit, Offset: offset,
	})
	return nil
}

func (s *Server) deleteReference(w http.ResponseWriter, r *http.Request) error {
	namespace, key, err := referenceParams(r)
	if err != nil {
		return err
	}
	if _, err := s.db.DeleteReference(r.Context(), namespace, key); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}
