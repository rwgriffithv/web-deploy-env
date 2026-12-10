package httpapi

import (
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/poster"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/serve"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/token"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/variants"
)

var (
	originalPattern = regexp.MustCompile(`^original\.([a-z0-9]+)$`)
	variantPattern  = regexp.MustCompile(`^([a-z][a-z0-9_-]*)\.([a-z0-9]+)$`)
)

type parsedFile struct {
	variant string
	format  variants.Format
	ext     string
}

func hasVariant(cfg config.Config, name string) bool {
	for _, entry := range cfg.Variants {
		if entry.Name == name {
			return true
		}
	}
	return false
}

func parseReadFile(file string, cfg config.Config) (parsedFile, error) {
	if match := originalPattern.FindStringSubmatch(file); match != nil {
		return parsedFile{variant: "original", ext: match[1]}, nil
	}
	// Posters live in the variant namespace but are generated at ingest, not
	// on demand, so they are matched before the configured image variants.
	if file == poster.FileName {
		return parsedFile{variant: poster.VariantName, format: variants.FormatWebP}, nil
	}
	match := variantPattern.FindStringSubmatch(file)
	if match == nil {
		return parsedFile{}, apierr.New(404, "not_found")
	}
	variant, format := match[1], match[2]
	if !variants.ValidFormat(format) || !hasVariant(cfg, variant) {
		return parsedFile{}, apierr.New(404, "not_found")
	}
	return parsedFile{variant: variant, format: variants.Format(format)}, nil
}

func (s *Server) authorizePrivate(r *http.Request, mediaID, file string) error {
	query := r.URL.Query()
	rawExp := query.Get("exp")
	expValue, err := strconv.ParseFloat(rawExp, 64)
	validExp := err == nil && !math.IsNaN(expValue) && !math.IsInf(expValue, 0) &&
		expValue == math.Trunc(expValue) && expValue <= math.MaxInt64
	sig := query.Get("sig")
	if s.cfg.SigningSecret == "" || !validExp || sig == "" {
		return apierr.New(401, "invalid_signature")
	}
	urlPath := "/media/private/" + mediaID + "/" + file
	if !token.VerifySignedURL(s.cfg.SigningSecret, urlPath, int64(expValue), sig, time.Now()) {
		return apierr.New(401, "invalid_signature")
	}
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
		if err := s.authorizePrivate(r, mediaID, file); err != nil {
			return err
		}
	}

	parsed, err := parseReadFile(file, s.cfg)
	if err != nil {
		return err
	}

	if parsed.variant == "original" {
		if parsed.ext != media.Ext {
			return apierr.New(404, "not_found")
		}
		original, err := s.storage.OriginalPath(media.BlobID, media.Ext)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(s.storage.BaseDir(), original)
		if err != nil {
			return err
		}
		isDocument := media.Kind == store.KindDocument
		options := serve.Options{Private: private, Sandbox: isDocument}
		if isDocument {
			options.DownloadName = media.OriginalName
		}
		serve.ServeStoredFile(w, r, s.storage.BaseDir(), relative, options)
		return nil
	}

	if parsed.variant == poster.VariantName {
		if media.Kind != store.KindVideo {
			return apierr.New(404, "not_found")
		}
		row, err := s.db.GetVariant(r.Context(), media.BlobID, poster.VariantName, poster.Format)
		if err != nil {
			return err
		}
		if row == nil {
			// Existing videos without a poster stay readable as originals; the
			// read path never generates one.
			return apierr.New(404, "not_found")
		}
		path, err := s.storage.VariantPath(media.BlobID, poster.VariantName, poster.Format)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(s.storage.BaseDir(), path)
		if err != nil {
			return err
		}
		serve.ServeStoredFile(w, r, s.storage.BaseDir(), relative, serve.Options{Private: private})
		return nil
	}

	if media.Kind != store.KindImage {
		return apierr.New(404, "not_found")
	}
	width := 0
	for _, entry := range s.cfg.Variants {
		if entry.Name == parsed.variant {
			width = entry.Width
			break
		}
	}
	if width == 0 {
		return apierr.New(404, "not_found")
	}
	generated, err := s.variants.Get(r.Context(), media, parsed.variant, width, parsed.format)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(s.storage.BaseDir(), generated.Path)
	if err != nil {
		return err
	}
	serve.ServeStoredFile(w, r, s.storage.BaseDir(), relative, serve.Options{Private: private})
	return nil
}
