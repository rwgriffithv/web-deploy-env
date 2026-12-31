package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/speech-server/clientassets"
)

const (
	// clientAssetPrefix is the versioned public route owned by the speech
	// service. Consumers load assets from this route and never vendor a copy.
	clientAssetPrefix = "/speech/client/v1/"

	// The route version names the client API, not the asset bytes. Assets can
	// change without a path change (as the ASR-only interrupt cutover did), so
	// they must revalidate instead of being cached immutably. The ETag below
	// makes an unchanged asset a cheap 304.
	clientAssetCacheControl = "public, no-cache"
	clientAssetContentType  = "text/javascript; charset=utf-8"
)

// clientAssetFiles is the closed allowlist of publicly served asset names.
// Anything else under the prefix is a 404, including directory listings.
var clientAssetFiles = map[string]struct{}{
	"speech-client.js":   {},
	"capture-worklet.js": {},
}

// clientAsset serves one embedded client asset. The route is public and
// revalidated with an ETag, so a content change reaches existing consumers
// without a new path. It carries a fixed JavaScript MIME type, nosniff, and no
// authentication or CORS headers.
func (s *Server) clientAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, clientAssetPrefix)
	if _, ok := clientAssetFiles[name]; !ok {
		s.notFound(w, r)
		return
	}
	data, err := clientassets.ReadFile(name)
	if err != nil {
		s.logger.Error("client asset read failed", "asset", name, "err", err)
		s.writeJSON(w, http.StatusInternalServerError, errorResponse{Error: "internal_error"})
		return
	}
	digest := sha256.Sum256(data)
	header := w.Header()
	header.Set("Content-Type", clientAssetContentType)
	header.Set("Cache-Control", clientAssetCacheControl)
	header.Set("ETag", `"`+hex.EncodeToString(digest[:])+`"`)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
