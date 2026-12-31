package httpapi

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

var posterBytes = []byte("RIFF0000WEBP")

// insertVideoAsset writes a video asset directly. Poster generation itself is
// covered by the ingest and variants package tests; these tests exercise
// serving an already-stored poster without requiring ffmpeg.
func (e *env) insertVideoAsset(t *testing.T, assetID, blobID string, visibility store.Visibility, withPoster bool) {
	t.Helper()
	width, height := 640, 360
	size := int64(len(posterBytes))
	var posters []store.NewDerivative
	var posterRel string
	if withPoster {
		_, published, err := e.server.storage.DerivativeTokenPaths(blobID, "poster", "webp", "postertoken1")
		if err != nil {
			t.Fatal(err)
		}
		posterRel = published
		posters = append(posters, store.NewDerivative{
			Variant: "poster", Format: "webp", Role: "poster", Status: "ready",
			Mime: "image/webp", Width: &width, Height: &height, Size: &size, PublishedPath: &published,
		})
	}
	originalRel, err := e.server.storage.OriginalTokenPath(blobID, "mp4", "originaltoken1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.server.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: blobID, Mime: "video/mp4", Ext: "mp4", Size: 11, Kind: store.KindVideo,
			OriginalPath: originalRel,
		},
		Asset: store.NewAsset{
			ID: assetID, BlobID: blobID, OriginalName: "clip.mp4", Visibility: visibility,
		},
		Posters: posters,
	}); err != nil {
		t.Fatal(err)
	}

	original, err := e.server.storage.AbsDataPath(originalRel)
	if err != nil {
		t.Fatal(err)
	}
	e.writeStored(t, original, []byte("video-bytes"))
	if withPoster {
		posterPath, err := e.server.storage.AbsDataPath(posterRel)
		if err != nil {
			t.Fatal(err)
		}
		e.writeStored(t, posterPath, posterBytes)
	}
}

func (e *env) writeStored(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVideoPosterPublicRead(t *testing.T) {
	e := newEnv(t)
	assetID := strings.Repeat("e", 64)
	blobID := strings.Repeat("d", 64)
	e.insertVideoAsset(t, assetID, blobID, store.VisibilityPublic, true)
	e.referenceAsset(t, assetID)

	path := "/media/public/" + assetID + "/poster.webp"
	response, body := e.request(t, http.MethodGet, path, nil, nil)
	if response.StatusCode != http.StatusOK || string(body) != string(posterBytes) {
		t.Fatalf("poster read = %d %q", response.StatusCode, body)
	}
	if response.Header.Get("Content-Type") != "image/webp" {
		t.Fatalf("content-type = %q", response.Header.Get("Content-Type"))
	}
	if response.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("cache-control = %q", response.Header.Get("Cache-Control"))
	}
	etag := response.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing etag")
	}

	response, _ = e.request(t, http.MethodHead, path, nil, nil)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Length") == "" {
		t.Fatalf("head = %d", response.StatusCode)
	}
	response, _ = e.request(t, http.MethodGet, path, map[string]string{"If-None-Match": etag}, nil)
	if response.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional = %d", response.StatusCode)
	}
	response, body = e.request(t, http.MethodGet, path, map[string]string{"Range": "bytes=0-3"}, nil)
	if response.StatusCode != http.StatusPartialContent || string(body) != "RIFF" {
		t.Fatalf("range = %d %q", response.StatusCode, body)
	}
}

func TestPosterOnlyExistsForVideo(t *testing.T) {
	e := newEnv(t)

	// A video whose poster was never generated is not readable as a poster;
	// the read path must not generate one.
	videoID := strings.Repeat("f", 64)
	e.insertVideoAsset(t, videoID, strings.Repeat("a", 64), store.VisibilityPublic, false)
	e.referenceAsset(t, videoID)
	response, _ := e.request(t, http.MethodGet, "/media/public/"+videoID+"/poster.webp", nil, nil)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("video without poster = %d", response.StatusCode)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing derivative no-store = %q", response.Header.Get("Cache-Control"))
	}

	// Documents never have posters, even if a derivative row existed.
	response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	documentID := decode(t, payload)["id"].(string)
	e.referenceAsset(t, documentID)
	if response, _ := e.request(t, http.MethodGet, "/media/public/"+documentID+"/poster.webp", nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("document poster = %d", response.StatusCode)
	}
}

func TestVideoPosterPrivateCapability(t *testing.T) {
	e := newEnv(t)
	assetID := strings.Repeat("1", 64)
	blobID := strings.Repeat("2", 64)
	e.insertVideoAsset(t, assetID, blobID, store.VisibilityPrivate, true)
	e.referenceAsset(t, assetID)

	if response, _ := e.request(t, http.MethodGet, "/media/public/"+assetID+"/poster.webp", nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("public read of private poster = %d", response.StatusCode)
	}

	// One asset grant without a file claim covers the original and poster.
	token := e.readAssetToken(assetID, "")
	response, body := e.request(t, http.MethodGet, privatePath(assetID, "poster.webp", token), nil, nil)
	if response.StatusCode != http.StatusOK || string(body) != string(posterBytes) {
		t.Fatalf("poster read = %d %q", response.StatusCode, body)
	}
	if response.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("cache-control = %q", response.Header.Get("Cache-Control"))
	}

	if response, _ := e.request(t, http.MethodGet,
		privatePath(assetID, "poster.webp", e.readAssetToken(assetID, "poster.webp")), nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("poster file claim = %d", response.StatusCode)
	}
	if response, _ := e.request(t, http.MethodGet,
		privatePath(assetID, "poster.webp", e.readAssetToken(assetID, "original.mp4")), nil, nil); response.StatusCode != http.StatusForbidden {
		t.Fatalf("poster file mismatch = %d", response.StatusCode)
	}

	// A document cannot expose a poster even with a valid asset capability.
	documentResponse, documentPayload := e.upload(t, privatePDF, "application/pdf", "secret.pdf", "private", "")
	if documentResponse.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", documentResponse.StatusCode, documentPayload)
	}
	documentID := decode(t, documentPayload)["id"].(string)
	e.referenceAsset(t, documentID)
	if response, _ := e.request(t, http.MethodGet,
		privatePath(documentID, "poster.webp", e.readAssetToken(documentID, "")), nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("document poster = %d", response.StatusCode)
	}
}
