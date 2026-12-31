package httpapi

import (
	"net/http"
	"path/filepath"
	"regexp"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcontract"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/serve"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/variants"
)

var originalPattern = regexp.MustCompile(`^original\.([a-z0-9]+)$`)

func derivativeNotFound(w http.ResponseWriter) error {
	w.Header().Set("Cache-Control", "no-store")
	return apierr.New(404, "not_found")
}

func (s *Server) authorizeReadScope(r *http.Request, grant *authcap.ReadGrant, media *store.MediaRow, file string) error {
	if grant.File != "" && grant.File != file {
		return authcap.ErrScope
	}
	switch grant.Purpose {
	case authcontract.PurposeReadAsset:
		if grant.AssetID != media.ID {
			return authcap.ErrScope
		}
	case authcontract.PurposeReadReference:
		if grant.Reference == nil {
			return authcap.ErrInvalid
		}
		ref, _, err := s.db.GetReference(r.Context(), grant.Reference.Namespace, grant.Reference.Key)
		if err != nil {
			return err
		}
		if ref == nil || ref.AssetID != media.ID {
			return authcap.ErrScope
		}
	case authcontract.PurposeReadNamespace:
		ok, err := s.db.AssetHasReference(r.Context(), media.ID, grant.Namespace, grant.Prefix)
		if err != nil {
			return err
		}
		if !ok {
			return authcap.ErrScope
		}
	default:
		return authcap.ErrInvalid
	}
	return nil
}

func (s *Server) serveDerivative(
	w http.ResponseWriter,
	r *http.Request,
	private bool,
	media *store.MediaRow,
	row *store.DerivativeRow,
) error {
	if row == nil || row.Status != "ready" {
		return derivativeNotFound(w)
	}
	if row.PublishedPath == nil || *row.PublishedPath == "" {
		return derivativeNotFound(w)
	}
	path, err := s.storage.AbsDataPath(*row.PublishedPath)
	if err != nil || !s.storage.Exists(path) {
		return derivativeNotFound(w)
	}
	relative, err := filepath.Rel(s.storage.BaseDir(), path)
	if err != nil {
		return err
	}
	serve.ServeStoredFile(w, r, s.storage.BaseDir(), relative, serve.Options{
		Private:     private,
		ContentType: row.Mime,
	})
	return nil
}

func (s *Server) readMedia(w http.ResponseWriter, r *http.Request, private bool) error {
	mediaID := r.PathValue("mediaId")
	file := r.PathValue("file")
	if !storage.IsValidHash(mediaID) {
		return apierr.New(404, "not_found")
	}
	media, err := s.db.GetReferencedMedia(r.Context(), mediaID)
	if err != nil {
		return err
	}
	if media == nil {
		return apierr.New(404, "not_found")
	}
	if !private && media.Visibility != store.VisibilityPublic {
		return apierr.New(404, "not_found")
	}
	if private {
		token, err := authcap.CapabilityFromQuery(r)
		if err != nil {
			return err
		}
		grant, err := s.verifier.VerifyRead(r.Context(), token)
		if err != nil {
			return err
		}
		if grant.LifetimeSeconds() > int64(s.settings.Get("private_url_ttl")) {
			return authcap.ErrInvalid
		}
		if err := s.authorizeReadScope(r, grant, media, file); err != nil {
			return err
		}
	}

	if match := originalPattern.FindStringSubmatch(file); match != nil {
		ext := match[1]
		if ext != media.Ext {
			w.Header().Set("Cache-Control", "no-store")
			return apierr.New(404, "not_found")
		}
		blob, err := s.db.GetBlob(r.Context(), media.BlobID)
		if err != nil {
			return err
		}
		if blob == nil || blob.OriginalPath == "" {
			return apierr.New(404, "not_found")
		}
		original, err := s.storage.AbsDataPath(blob.OriginalPath)
		if err != nil || !s.storage.Exists(original) {
			return apierr.New(404, "not_found")
		}
		relative, err := filepath.Rel(s.storage.BaseDir(), original)
		if err != nil {
			return err
		}
		isDocument := media.Kind == store.KindDocument
		options := serve.Options{Private: private, Sandbox: isDocument, ContentType: media.Mime}
		if isDocument {
			options.DownloadName = media.OriginalName
		}
		serve.ServeStoredFile(w, r, s.storage.BaseDir(), relative, options)
		return nil
	}

	parsed, ok := derivatives.ParseDerivativeFile(file)
	if !ok {
		return derivativeNotFound(w)
	}
	switch parsed.Role {
	case derivatives.RoleImage:
		if media.Kind != store.KindImage || media.Width == nil || media.Height == nil {
			return derivativeNotFound(w)
		}
		variantsCfg := make([]derivatives.Variant, 0, len(s.cfg.Variants))
		for _, entry := range s.cfg.Variants {
			variantsCfg = append(variantsCfg, derivatives.Variant{Name: entry.Name, Width: entry.Width})
		}
		effective := derivatives.EffectiveVariants(variantsCfg, *media.Width, *media.Height)
		plannedWidth := 0
		for _, entry := range effective {
			if entry.Name == parsed.Variant {
				plannedWidth = entry.Width
				break
			}
		}
		if plannedWidth == 0 {
			return derivativeNotFound(w)
		}
		generated, err := s.variants.Get(
			r.Context(), media, parsed.Variant, plannedWidth, variants.Format(parsed.Format),
		)
		if err != nil {
			return err
		}
		if generated.Row.Role != string(derivatives.RoleImage) || generated.Row.Status != "ready" {
			return derivativeNotFound(w)
		}
		relative, err := filepath.Rel(s.storage.BaseDir(), generated.Path)
		if err != nil {
			return err
		}
		serve.ServeStoredFile(w, r, s.storage.BaseDir(), relative, serve.Options{
			Private:     private,
			ContentType: generated.Row.Mime,
		})
		return nil

	case derivatives.RolePoster:
		if media.Kind != store.KindVideo {
			return derivativeNotFound(w)
		}
		row, err := s.db.GetDerivative(r.Context(), media.BlobID, "poster", parsed.Format)
		if err != nil {
			return err
		}
		if row == nil || row.Role != string(derivatives.RolePoster) {
			return derivativeNotFound(w)
		}
		return s.serveDerivative(w, r, private, media, row)

	case derivatives.RoleVideo:
		if media.Kind != store.KindVideo {
			return derivativeNotFound(w)
		}
		row, err := s.db.GetDerivative(r.Context(), media.BlobID, parsed.Variant, parsed.Format)
		if err != nil {
			return err
		}
		if row == nil || row.Role != string(derivatives.RoleVideo) {
			return derivativeNotFound(w)
		}
		return s.serveDerivative(w, r, private, media, row)

	case derivatives.RoleAudio:
		if media.Kind != store.KindAudio {
			return derivativeNotFound(w)
		}
		row, err := s.db.GetDerivative(r.Context(), media.BlobID, parsed.Variant, parsed.Format)
		if err != nil {
			return err
		}
		if row == nil || row.Role != string(derivatives.RoleAudio) {
			return derivativeNotFound(w)
		}
		return s.serveDerivative(w, r, private, media, row)

	default:
		return derivativeNotFound(w)
	}
}
