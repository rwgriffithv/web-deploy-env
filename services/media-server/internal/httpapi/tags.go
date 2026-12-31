package httpapi

import (
	"errors"
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

func tagStoreError(err error) error {
	switch {
	case errors.Is(err, store.ErrInvalidTagName):
		return apierr.New(400, "invalid_tag_name")
	case errors.Is(err, store.ErrInvalidTagID):
		return apierr.New(400, "invalid_tag_id")
	case errors.Is(err, store.ErrTooManyTags):
		return apierr.New(400, "too_many_tags")
	case errors.Is(err, store.ErrTagNotFound):
		return apierr.New(404, "tag_not_found")
	case errors.Is(err, store.ErrTagNameConflict):
		return apierr.New(409, "tag_name_conflict")
	default:
		return err
	}
}

func tagIDParam(r *http.Request) (string, error) {
	id := r.PathValue("tagId")
	if !store.IsValidTagID(id) {
		return "", apierr.New(400, "invalid_tag_id")
	}
	return id, nil
}

// listTags lists namespace-scoped tag definitions with namespace-wide live
// reference counts.
func (s *Server) listTags(w http.ResponseWriter, r *http.Request) error {
	values, err := strictQuery(r.URL.RawQuery)
	if err != nil {
		return err
	}
	namespace := values.Get("namespace")
	if !namespacePattern.MatchString(namespace) {
		return apierr.New(400, "invalid_namespace")
	}
	search, err := normalizedSearchQuery(values)
	if err != nil {
		return err
	}
	limit := intQuery(values.Get("limit"), 50, 1, 200)
	offset := intQuery(values.Get("offset"), 0, 0, maxPaginateOffset)
	items, total, err := s.db.ListTags(r.Context(), namespace, search, limit, offset)
	if err != nil {
		return tagStoreError(err)
	}
	s.writeJSON(w, http.StatusOK, tagListResponse{
		Items: items, Total: total, Limit: limit, Offset: offset,
	})
	return nil
}

func (s *Server) createTag(w http.ResponseWriter, r *http.Request) error {
	request, err := decodeObject[createTagRequest](w, r, nil)
	if err != nil {
		return err
	}
	if !request.Namespace.Valid() || !namespacePattern.MatchString(request.Namespace.Value()) {
		return apierr.New(400, "invalid_namespace")
	}
	if !request.Name.Valid() {
		return apierr.New(400, "invalid_tag_name")
	}
	tag, created, err := s.db.EnsureTag(r.Context(), request.Namespace.Value(), request.Name.Value())
	if err != nil {
		return tagStoreError(err)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, tag)
	return nil
}

func (s *Server) getTag(w http.ResponseWriter, r *http.Request) error {
	id, err := tagIDParam(r)
	if err != nil {
		return err
	}
	tag, err := s.db.GetTag(r.Context(), id)
	if err != nil {
		return tagStoreError(err)
	}
	if tag == nil {
		return apierr.New(404, "tag_not_found")
	}
	s.writeJSON(w, http.StatusOK, tag)
	return nil
}

func (s *Server) patchTag(w http.ResponseWriter, r *http.Request) error {
	id, err := tagIDParam(r)
	if err != nil {
		return err
	}
	request, err := decodeObject[renameTagRequest](w, r, nil)
	if err != nil {
		return err
	}
	if !request.Name.Valid() {
		return apierr.New(400, "invalid_tag_name")
	}
	tag, err := s.db.RenameTag(r.Context(), id, request.Name.Value())
	if err != nil {
		return tagStoreError(err)
	}
	s.writeJSON(w, http.StatusOK, tag)
	return nil
}

func (s *Server) deleteTag(w http.ResponseWriter, r *http.Request) error {
	id, err := tagIDParam(r)
	if err != nil {
		return err
	}
	if _, err := s.db.DeleteTag(r.Context(), id); err != nil {
		return tagStoreError(err)
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}
