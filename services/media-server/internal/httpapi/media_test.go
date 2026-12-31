package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"
)

var samplePDF = []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\ntrailer\n<<>>\n%%EOF\n")
var privatePDF = []byte("%PDF-1.5\nprivate document\n%%EOF\n")

func (e *env) upload(t *testing.T, content []byte, contentType, filename, visibility, allowedKinds string) (*http.Response, []byte) {
	t.Helper()
	headers := map[string]string{
		"Authorization":  "Bearer " + apiToken,
		"Content-Type":   contentType,
		"X-Filename-B64": base64.RawURLEncoding.EncodeToString([]byte(filename)),
		"X-Visibility":   visibility,
	}
	if allowedKinds != "" {
		headers["X-Allowed-Kinds"] = allowedKinds
	}
	return e.request(t, http.MethodPost, "/media/api/v1/media", headers, content)
}

func (e *env) putReference(t *testing.T, namespace, key, assetID string, payload any) (*http.Response, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"assetId": assetID, "payload": payload})
	if err != nil {
		t.Fatal(err)
	}
	return e.api(t, http.MethodPut, "/media/api/v1/refs/"+namespace+"/"+key, body)
}

func (e *env) referenceAsset(t *testing.T, assetID string) {
	t.Helper()
	e.referenceAs(t, "background", assetID)
}

func (e *env) referenceAs(t *testing.T, key, assetID string) {
	t.Helper()
	response, payload := e.putReference(t, "test", key, assetID, map[string]any{"file": "original.pdf"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put reference %s = %d %s", key, response.StatusCode, payload)
	}
}

func (e *env) deleteReference(t *testing.T, namespace, key string) {
	t.Helper()
	response, payload := e.api(t, http.MethodDelete, "/media/api/v1/refs/"+namespace+"/"+key, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete reference = %d %s", response.StatusCode, payload)
	}
}

func TestUploadPreservesNonLatinFilename(t *testing.T) {
	e := newEnv(t)
	response, payload := e.upload(t, samplePDF, "application/pdf", "测试文档.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	media := decode(t, payload)
	if media["originalName"] != "测试文档.pdf" {
		t.Fatalf("originalName = %v", media["originalName"])
	}
}

func TestUploadRejectsUnknownVisibility(t *testing.T) {
	e := newEnv(t)
	for _, visibility := range []string{"Private", "pubic", "public,private"} {
		t.Run(visibility, func(t *testing.T) {
			response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", visibility, "")
			if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "invalid_visibility" {
				t.Fatalf("visibility %q = %d %s", visibility, response.StatusCode, payload)
			}
		})
	}
}

func TestUploadRejectsInvalidFilenameEncoding(t *testing.T) {
	e := newEnv(t)
	response, payload := e.request(t, http.MethodPost, "/media/api/v1/media", map[string]string{
		"Authorization":  "Bearer " + apiToken,
		"Content-Type":   "application/pdf",
		"X-Filename-B64": "not valid base64!",
	}, samplePDF)
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid filename encoding = %d %s", response.StatusCode, payload)
	}
}

func TestUploadStreamsTextBody(t *testing.T) {
	e := newEnv(t)
	content := []byte("plain text upload\n")
	response, payload := e.upload(t, content, "text/plain", "note.txt", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	media := decode(t, payload)
	if media["mime"] != "text/plain" || media["ext"] != "txt" || media["kind"] != "document" {
		t.Fatalf("media = %v", media)
	}
	if media["size"].(float64) != float64(len(content)) {
		t.Fatalf("size = %v, want %d", media["size"], len(content))
	}
}

func TestDocumentLifecycle(t *testing.T) {
	e := newEnv(t)
	response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	media := decode(t, payload)
	hash := media["id"].(string)
	if media["mime"] != "application/pdf" || media["ext"] != "pdf" || media["kind"] != "document" {
		t.Fatalf("media = %v", media)
	}

	originalPath := "/media/public/" + hash + "/original.pdf"
	if media["referenced"] != false {
		t.Fatalf("new upload should be unreferenced: %v", media)
	}
	if response, _ := e.request(t, http.MethodGet, originalPath, nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("unreferenced asset read = %d", response.StatusCode)
	}
	// An upload is live only after the app creates a reference.
	e.referenceAsset(t, hash)

	response, body := e.request(t, http.MethodGet, originalPath, nil, nil)
	if response.StatusCode != http.StatusOK || string(body) != string(samplePDF) {
		t.Fatalf("read = %d %q", response.StatusCode, body)
	}
	if response.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("cache-control = %q", response.Header.Get("Cache-Control"))
	}
	if response.Header.Get("Content-Type") != "application/pdf" {
		t.Fatalf("content-type = %q", response.Header.Get("Content-Type"))
	}
	if disposition := response.Header.Get("Content-Disposition"); !strings.HasPrefix(disposition, "attachment;") {
		t.Fatalf("content-disposition = %q", disposition)
	}
	if response.Header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatal("missing document sandbox")
	}
	if response.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatal("missing accept-ranges")
	}

	response, body = e.request(t, http.MethodGet, originalPath, map[string]string{"Range": "bytes=0-3"}, nil)
	if response.StatusCode != http.StatusPartialContent || string(body) != "%PDF" {
		t.Fatalf("range = %d %q", response.StatusCode, body)
	}

	response, _ = e.request(t, http.MethodHead, originalPath, nil, nil)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Length") == "" {
		t.Fatalf("head = %d", response.StatusCode)
	}

	etag := response.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing etag")
	}
	response, _ = e.request(t, http.MethodGet, originalPath, map[string]string{"If-None-Match": etag}, nil)
	if response.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional = %d", response.StatusCode)
	}

	_, payload = e.api(t, http.MethodGet, "/media/api/v1/media?visibility=public", nil)
	items := decode(t, payload)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", items)
	}

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/media/"+hash, nil)
	metadata := decode(t, payload)
	if response.StatusCode != http.StatusOK || metadata["originalName"] != "doc.pdf" {
		t.Fatalf("metadata = %d %s", response.StatusCode, payload)
	}
	if blobID, ok := metadata["blobId"].(string); !ok || len(blobID) != 64 {
		t.Fatalf("metadata must expose the blob id: %v", metadata["blobId"])
	}

	// An upload is unreferenced until the app creates a reference; reads and
	// signing require a live reference.
	if metadata["referenced"] != true {
		t.Fatalf("referenced metadata = %v", metadata)
	}
	_, payload = e.api(t, http.MethodGet, "/media/api/v1/media?visibility=public", nil)
	items = decode(t, payload)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items after reference = %v", items)
	}

	// A public asset may still be read through the private route when a
	// capability covers it; visibility controls anonymous access only.
	token := e.readAssetToken(hash, "original.pdf")
	response, body = e.request(t, http.MethodGet, privatePath(hash, "original.pdf", token), nil, nil)
	if response.StatusCode != http.StatusOK || string(body) != string(samplePDF) {
		t.Fatalf("capability read of public asset = %d %q", response.StatusCode, body)
	}

	// Admin delete refuses a referenced asset; removing the reference first
	// makes it an unreferenced cleanup.
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/media/"+hash, nil)
	if response.StatusCode != http.StatusConflict || decode(t, payload)["error"] != "asset_referenced" {
		t.Fatalf("delete referenced = %d %s", response.StatusCode, payload)
	}
	if response, _ := e.request(t, http.MethodGet, originalPath, nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("referenced asset must survive delete = %d", response.StatusCode)
	}
	e.deleteReference(t, "test", "background")
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/media/"+hash, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"purged":true`) {
		t.Fatalf("purge = %d %s", response.StatusCode, payload)
	}
	response, _ = e.request(t, http.MethodGet, originalPath, nil, nil)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("after purge = %d", response.StatusCode)
	}
}

func TestMissingOriginalReturns404(t *testing.T) {
	e := newEnv(t)
	response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	media := decode(t, payload)
	assetID := media["id"].(string)
	blobID := media["blobId"].(string)
	e.referenceAsset(t, assetID)
	original, err := e.server.storage.OriginalPath(blobID, "pdf")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}

	response, _ = e.request(t, http.MethodGet, "/media/public/"+assetID+"/original.pdf", nil, nil)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("missing bytes must return 404, got %d", response.StatusCode)
	}
}

func TestPrivateMediaCapabilities(t *testing.T) {
	e := newEnv(t)
	response, payload := e.upload(t, privatePDF, "application/pdf", "secret.pdf", "private", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	hash := decode(t, payload)["id"].(string)
	e.referenceAsset(t, hash)

	response, payload = e.upload(t, []byte("%PDF-1.6\nsecond private document\n%%EOF\n"), "application/pdf", "second.pdf", "private", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("second upload = %d %s", response.StatusCode, payload)
	}
	other := decode(t, payload)["id"].(string)
	e.referenceAs(t, "other", other)

	if response, _ := e.request(t, http.MethodGet, "/media/public/"+hash+"/original.pdf", nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("public read of private media = %d", response.StatusCode)
	}

	response, payload = e.request(t, http.MethodGet, "/media/private/"+hash+"/original.pdf", nil, nil)
	if response.StatusCode != http.StatusUnauthorized || decode(t, payload)["error"] != "capability_required" {
		t.Fatalf("missing capability = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodGet, "/media/private/"+hash+"/original.pdf?cap=not-a-token", nil, nil)
	if response.StatusCode != http.StatusUnauthorized || decode(t, payload)["error"] != "invalid_capability" {
		t.Fatalf("malformed capability = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodGet,
		privatePath(hash, "original.pdf", e.readAssetToken(hash, ""))+"&cap="+e.readAssetToken(hash, ""), nil, nil)
	if response.StatusCode != http.StatusUnauthorized || decode(t, payload)["error"] != "invalid_capability" {
		t.Fatalf("duplicate capability = %d %s", response.StatusCode, payload)
	}

	token := e.readAssetToken(hash, "original.pdf")
	response, body := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", token), nil, nil)
	if response.StatusCode != http.StatusOK || string(body) != string(privatePDF) {
		t.Fatalf("capability read = %d %q", response.StatusCode, body)
	}
	if response.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("cache-control = %q", response.Header.Get("Cache-Control"))
	}
	if response.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("missing referrer policy")
	}

	// A file claim pins the derivative; a mismatch is a scope failure.
	response, payload = e.request(t, http.MethodGet,
		privatePath(hash, "original.pdf", e.readAssetToken(hash, "poster.webp")), nil, nil)
	if response.StatusCode != http.StatusForbidden || decode(t, payload)["error"] != "capability_scope" {
		t.Fatalf("file claim mismatch = %d %s", response.StatusCode, payload)
	}
	if response, _ := e.request(t, http.MethodGet,
		privatePath(hash, "poster.webp", e.readAssetToken(hash, "poster.webp")), nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("pinned nonexistent file = %d", response.StatusCode)
	}

	// A valid token for another asset must not read this one.
	otherToken := e.readAssetToken(other, "")
	response, payload = e.request(t, http.MethodGet, privatePath(hash, "original.pdf", otherToken), nil, nil)
	if response.StatusCode != http.StatusForbidden || decode(t, payload)["error"] != "capability_scope" {
		t.Fatalf("wrong asset = %d %s", response.StatusCode, payload)
	}

	// Tampered signatures and expired tokens are invalid capabilities.
	tamperedBytes, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[2])
	if err != nil {
		t.Fatal(err)
	}
	tamperedBytes[0] ^= 0xff
	parts := strings.Split(token, ".")
	tampered := parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(tamperedBytes)
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", tampered), nil, nil); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered = %d", response.StatusCode)
	}
	expired := e.auth.Sign("media_read_asset", map[string]any{"asset_id": hash}, func(claims *authkitjwt.Claims) {
		now := time.Now()
		claims.IssuedAt = now.Add(-2 * time.Minute).Unix()
		claims.NotBefore = claims.IssuedAt
		claims.ExpiresAt = now.Add(-time.Minute).Unix()
	})
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", expired), nil, nil); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired = %d", response.StatusCode)
	}
	// The live media setting caps the claimed lifetime.
	tooLong := e.auth.Sign("media_read_asset", map[string]any{"asset_id": hash}, func(claims *authkitjwt.Claims) {
		now := time.Now()
		claims.IssuedAt = now.Unix()
		claims.NotBefore = now.Unix()
		claims.ExpiresAt = now.Add(2 * time.Hour).Unix()
	})
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", tooLong), nil, nil); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("lifetime cap = %d", response.StatusCode)
	}

	// Access tokens are not capabilities.
	access := e.auth.SignWithHeader(authkitjwt.Header{Typ: "at+jwt"}, authkitjwt.Claims{
		Subject: "user:test", Audience: "reports", ClientID: "test-client",
		TokenUse: "access", Scope: "reports:read",
	})
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", access), nil, nil); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("access token = %d", response.StatusCode)
	}

	// Reference scope follows the live reference, not a pinned key.
	referenceToken := e.readReferenceToken("test", "background", "")
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", referenceToken), nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("reference read = %d", response.StatusCode)
	}
	response, payload = e.request(t, http.MethodGet, privatePath(other, "original.pdf", referenceToken), nil, nil)
	if response.StatusCode != http.StatusForbidden || decode(t, payload)["error"] != "capability_scope" {
		t.Fatalf("reference moved = %d %s", response.StatusCode, payload)
	}
	if response, _ := e.request(t, http.MethodGet,
		privatePath(hash, "original.pdf", e.readReferenceToken("test", "missing", "")), nil, nil); response.StatusCode != http.StatusForbidden {
		t.Fatalf("missing reference = %d", response.StatusCode)
	}

	// Namespace scope is a namespace plus optional exact key prefix.
	e.referenceAs(t, "library:first", hash)
	namespaceToken := e.readNamespaceToken("test", "library:", "")
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", namespaceToken), nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("namespace read = %d", response.StatusCode)
	}
	response, payload = e.request(t, http.MethodGet, privatePath(other, "original.pdf", namespaceToken), nil, nil)
	if response.StatusCode != http.StatusForbidden || decode(t, payload)["error"] != "capability_scope" {
		t.Fatalf("namespace prefix = %d %s", response.StatusCode, payload)
	}
	if response, _ := e.request(t, http.MethodGet,
		privatePath(hash, "original.pdf", e.readNamespaceToken("other_ns", "", "")), nil, nil); response.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong namespace = %d", response.StatusCode)
	}
	if response, _ := e.request(t, http.MethodGet,
		privatePath(hash, "original.pdf", e.readNamespaceToken("test", "", "original.pdf")), nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("namespace file claim = %d", response.StatusCode)
	}
	if response, _ := e.request(t, http.MethodGet,
		privatePath(hash, "original.pdf", e.readNamespaceToken("test", "", "poster.webp")), nil, nil); response.StatusCode != http.StatusForbidden {
		t.Fatalf("namespace file mismatch = %d", response.StatusCode)
	}
}

func TestAuthOutageIsolation(t *testing.T) {
	e := newEnv(t)
	response, payload := e.upload(t, samplePDF, "application/pdf", "public.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	hash := decode(t, payload)["id"].(string)
	e.referenceAsset(t, hash)
	token := e.readAssetToken(hash, "")

	// Warm issuer and JWKS caches.
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", token), nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("warm read = %d", response.StatusCode)
	}
	e.auth.Server.Close()
	if response, _ := e.request(t, http.MethodGet, "/media/public/"+hash+"/original.pdf", nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("public read during auth outage = %d", response.StatusCode)
	}
	if response, _ := e.request(t, http.MethodGet, privatePath(hash, "original.pdf", token), nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("warm capability read during auth outage = %d", response.StatusCode)
	}
}

func TestAuthColdOutageFailsClosed(t *testing.T) {
	e := newEnv(t)
	e.auth.Server.Close()
	response, payload := e.upload(t, samplePDF, "application/pdf", "public.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	hash := decode(t, payload)["id"].(string)
	e.referenceAsset(t, hash)

	if response, _ := e.request(t, http.MethodGet, "/media/public/"+hash+"/original.pdf", nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("public read during cold auth outage = %d", response.StatusCode)
	}
	response, payload = e.request(t, http.MethodGet,
		privatePath(hash, "original.pdf", e.readAssetToken(hash, "")), nil, nil)
	if response.StatusCode != http.StatusServiceUnavailable || decode(t, payload)["error"] != "auth_unavailable" {
		t.Fatalf("cold capability read = %d %s", response.StatusCode, payload)
	}
}

func TestSharedBlobKeepsPerAssetVisibility(t *testing.T) {
	e := newEnv(t)
	publicResponse, publicPayload := e.upload(t, samplePDF, "application/pdf", "public.pdf", "public", "")
	if publicResponse.StatusCode != http.StatusOK {
		t.Fatalf("public upload = %d %s", publicResponse.StatusCode, publicPayload)
	}
	privateResponse, privatePayload := e.upload(t, samplePDF, "application/pdf", "private.pdf", "private", "")
	if privateResponse.StatusCode != http.StatusOK {
		t.Fatalf("private upload = %d %s", privateResponse.StatusCode, privatePayload)
	}
	publicAsset := decode(t, publicPayload)
	privateAsset := decode(t, privatePayload)
	publicID := publicAsset["id"].(string)
	privateID := privateAsset["id"].(string)
	if publicID == privateID {
		t.Fatal("identical bytes must still be distinct assets")
	}
	if publicAsset["blobId"] != privateAsset["blobId"] {
		t.Fatalf("identical bytes must share a blob: %v / %v", publicAsset["blobId"], privateAsset["blobId"])
	}
	e.referenceAs(t, "public", publicID)
	e.referenceAs(t, "private", privateID)

	if response, _ := e.request(t, http.MethodGet, "/media/public/"+publicID+"/original.pdf", nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("public asset read = %d", response.StatusCode)
	}
	if response, _ := e.request(t, http.MethodGet, "/media/public/"+privateID+"/original.pdf", nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("private asset must not be public = %d", response.StatusCode)
	}

	privateURL := privatePath(privateID, "original.pdf", e.readAssetToken(privateID, ""))
	if response, body := e.request(t, http.MethodGet, privateURL, nil, nil); response.StatusCode != http.StatusOK || string(body) != string(samplePDF) {
		t.Fatalf("private capability read = %d %q", response.StatusCode, body)
	}

	if response, _ := e.api(t, http.MethodDelete, "/media/api/v1/media/"+publicID, nil); response.StatusCode != http.StatusConflict {
		t.Fatalf("delete referenced public asset = %d", response.StatusCode)
	}
	e.deleteReference(t, "test", "public")
	response, payload := e.api(t, http.MethodDelete, "/media/api/v1/media/"+publicID, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"purged":false`) {
		t.Fatalf("deleting a shared asset must not purge the blob: %d %s", response.StatusCode, payload)
	}
	if response, _ := e.request(t, http.MethodGet, "/media/public/"+publicID+"/original.pdf", nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted public asset read = %d", response.StatusCode)
	}
	if response, _ := e.request(t, http.MethodGet, privateURL, nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("private asset should still read after the public asset is deleted: %d", response.StatusCode)
	}

	e.deleteReference(t, "test", "private")
	response, payload = e.api(t, http.MethodDelete, "/media/api/v1/media/"+privateID, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"purged":true`) {
		t.Fatalf("deleting the last asset should purge the blob: %d %s", response.StatusCode, payload)
	}
	if response, _ := e.request(t, http.MethodGet, privateURL, nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("capability read after last asset = %d", response.StatusCode)
	}
}

func metadataHeader(values map[string]string) string {
	parts := []string{}
	for key, value := range values {
		parts = append(parts, key+" "+base64.StdEncoding.EncodeToString([]byte(value)))
	}
	return strings.Join(parts, ",")
}

func (e *env) tusCreate(t *testing.T, token string, length int, metadata map[string]string) (*http.Response, string) {
	t.Helper()
	if metadata == nil {
		metadata = map[string]string{"filename": "tus.pdf", "visibility": "public"}
	}
	headers := map[string]string{
		"Tus-Resumable":   "1.0.0",
		"Upload-Length":   strconv.Itoa(length),
		"Upload-Metadata": metadataHeader(metadata),
		"Authorization":   "Upload " + token,
	}
	response, _ := e.request(t, http.MethodPost, "/media/uploads", headers, nil)
	return response, response.Header.Get("Location")
}

func TestTusUploads(t *testing.T) {
	e := newEnv(t)
	grant := e.uploadToken(1024*1024, "public", "")

	response, location := e.tusCreate(t, grant, len(samplePDF), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", response.StatusCode)
	}
	if !strings.HasPrefix(location, "/media/uploads/") {
		t.Fatalf("location = %q", location)
	}
	id := strings.TrimPrefix(location, "/media/uploads/")

	response, payload := e.request(t, http.MethodPatch, location, map[string]string{
		"Tus-Resumable": "1.0.0",
		"Upload-Offset": "0",
		"Content-Type":  "application/offset+octet-stream",
		"Authorization": "Upload " + grant,
	}, samplePDF)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("patch = %d %s", response.StatusCode, payload)
	}
	if assetID := response.Header.Get("X-Media-Asset-Id"); len(assetID) != 64 {
		t.Fatalf("completion asset header = %q", assetID)
	}
	if response.Header.Get("X-Media-Kind") != "document" ||
		response.Header.Get("X-Media-Mime") != "application/pdf" ||
		response.Header.Get("X-Media-Ext") != "pdf" {
		t.Fatalf("completion headers = %v", response.Header)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TusDir, id+".info")); !os.IsNotExist(err) {
		t.Fatalf("tus metadata should be cleaned, err = %v", err)
	}
	// Ingest succeeded, but under the reference-first model an upload is not
	// live until the app references it.
	count, _, err := e.server.db.CountMedia(context.Background())
	if err != nil || count != 1 {
		t.Fatalf("ingested asset count = %d, %v", count, err)
	}
	_, payload = e.api(t, http.MethodGet, "/media/api/v1/media", nil)
	items := decode(t, payload)["items"].([]any)
	if len(items) != 0 {
		t.Fatalf("unreferenced tus upload must not appear in the list: %v", items)
	}

	// The capability is bound to the first upload it created.
	response, _ = e.tusCreate(t, grant, 4, nil)
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("grant reuse = %d", response.StatusCode)
	}

	// A different capability cannot touch an upload it did not create.
	other := e.uploadToken(1024*1024, "public", "")
	response, _ = e.request(t, http.MethodHead, location, map[string]string{
		"Tus-Resumable": "1.0.0",
		"Authorization": "Upload " + other,
	}, nil)
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("grant mismatch = %d", response.StatusCode)
	}

	response, _ = e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Tus-Resumable": "1.0.0",
		"Authorization": "Upload " + other,
	}, nil)
	if response.StatusCode != http.StatusLengthRequired {
		t.Fatalf("missing length = %d", response.StatusCode)
	}
	response, _ = e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Tus-Resumable": "1.0.0",
		"Upload-Length": "99999999",
		"Authorization": "Upload " + other,
	}, nil)
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized = %d", response.StatusCode)
	}

	// Visibility must be present in metadata and match the claim.
	privateGrant := e.uploadToken(1024*1024, "private", "")
	response, _ = e.tusCreate(t, privateGrant, 4, map[string]string{"filename": "tus.pdf", "visibility": "public"})
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("visibility mismatch = %d", response.StatusCode)
	}
	response, _ = e.tusCreate(t, privateGrant, 4, map[string]string{"filename": "tus.pdf"})
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("missing visibility = %d", response.StatusCode)
	}

	// A kind claim must be declared and must match the sniffed kind.
	imageGrant := e.uploadToken(1024*1024, "public", "image")
	response, _ = e.tusCreate(t, imageGrant, 4, map[string]string{"filename": "tus.pdf", "visibility": "public"})
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("missing kind = %d", response.StatusCode)
	}
	response, imageLocation := e.tusCreate(t, imageGrant, len(samplePDF),
		map[string]string{"filename": "tus.pdf", "visibility": "public", "kind": "image"})
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("kind create = %d", response.StatusCode)
	}
	response, _ = e.request(t, http.MethodPatch, imageLocation, map[string]string{
		"Tus-Resumable": "1.0.0",
		"Upload-Offset": "0",
		"Content-Type":  "application/offset+octet-stream",
		"Authorization": "Upload " + imageGrant,
	}, samplePDF)
	if response.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("kind mismatch ingest = %d", response.StatusCode)
	}

	// Expired capabilities fail closed on every tus request.
	expired := e.auth.Sign("media_upload", map[string]any{"max_bytes": float64(1024), "visibility": "public"}, func(claims *authkitjwt.Claims) {
		now := time.Now()
		claims.IssuedAt = now.Add(-2 * time.Minute).Unix()
		claims.NotBefore = claims.IssuedAt
		claims.ExpiresAt = now.Add(-time.Minute).Unix()
	})
	response, _ = e.tusCreate(t, expired, 4, nil)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired capability = %d", response.StatusCode)
	}

	// The live upload size cap is lower than the claim and still wins.
	large := e.uploadToken(2*1024*1024, "public", "")
	response, _ = e.tusCreate(t, large, 1024*1024+1, nil)
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("live size cap = %d", response.StatusCode)
	}
}

func TestTusCleansInfoWhenIngestFails(t *testing.T) {
	e := newEnv(t)
	grant := e.uploadToken(1024*1024, "public", "")
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>`)

	response, location := e.tusCreate(t, grant, len(svg), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", response.StatusCode)
	}
	id := strings.TrimPrefix(location, "/media/uploads/")

	response, payload := e.request(t, http.MethodPatch, location, map[string]string{
		"Tus-Resumable": "1.0.0",
		"Upload-Offset": "0",
		"Content-Type":  "application/offset+octet-stream",
		"Authorization": "Upload " + grant,
	}, svg)
	if response.StatusCode == http.StatusNoContent {
		t.Fatalf("svg ingest should fail: %d %s", response.StatusCode, payload)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TusDir, id+".info")); !os.IsNotExist(err) {
		t.Fatalf("failed ingest must remove the .info file (no retry path exists): %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TusDir, id)); !os.IsNotExist(err) {
		t.Fatalf("failed ingest must leave no source bytes behind: %v", err)
	}
}

func TestTusExpirationSweep(t *testing.T) {
	e := newEnv(t)
	grant := e.uploadToken(1024*1024, "public", "")
	response, location := e.tusCreate(t, grant, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", response.StatusCode)
	}
	id := strings.TrimPrefix(location, "/media/uploads/")
	infoPath := filepath.Join(e.cfg.TusDir, id+".info")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(infoPath, old, old); err != nil {
		t.Fatal(err)
	}
	if err := e.server.db.BackdateUploadSessionCreated(context.Background(), id, old); err != nil {
		t.Fatal(err)
	}

	response, payload := e.api(t, http.MethodPost, "/media/api/v1/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc = %d %s", response.StatusCode, payload)
	}
	body := decode(t, payload)
	if body["removedUploads"].(float64) < 1 {
		t.Fatalf("removedUploads = %v", body["removedUploads"])
	}
	if _, ok := body["removedSessions"]; !ok {
		t.Fatalf("removedSessions missing: %v", body)
	}
	if _, err := os.Stat(infoPath); !os.IsNotExist(err) {
		t.Fatalf("expired info file remains: %v", err)
	}
}

func TestInternalUploadLimits(t *testing.T) {
	e := newEnv(t)

	oversized := make([]byte, 1024*1024+1)
	response, _ := e.upload(t, oversized, "application/octet-stream", "big.bin", "public", "")
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("streamed oversized = %d", response.StatusCode)
	}

	jsonBody := []byte(`{"padding":"` + strings.Repeat("x", 1024*1024) + `"}`)
	response, _ = e.upload(t, jsonBody, "application/json", "body.json", "public", "")
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("json oversized = %d", response.StatusCode)
	}

	response, _ = e.upload(t, []byte(`{}`), "application/json", "body.json", "public", "")
	if response.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("buffered json = %d", response.StatusCode)
	}

	response, _ = e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "video")
	if response.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("allowed kinds = %d", response.StatusCode)
	}
}

func TestStatsAndGC(t *testing.T) {
	e := newEnv(t)
	response, payload := e.api(t, http.MethodGet, "/media/api/v1/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d", response.StatusCode)
	}
	body := decode(t, payload)
	counters := body["counters"].(map[string]any)
	if counters["requests"].(float64) <= 0 {
		t.Fatalf("counters = %v", counters)
	}
	storage := body["storage"].(map[string]any)
	for _, key := range []string{"bytes", "media", "assets", "derivatives"} {
		if _, ok := storage[key]; !ok {
			t.Fatalf("storage missing %q: %v", key, storage)
		}
	}
	derivatives := storage["derivatives"].(map[string]any)
	for _, key := range []string{"pending", "running", "ready", "failed", "bytes"} {
		if _, ok := derivatives[key]; !ok {
			t.Fatalf("storage.derivatives missing %q: %v", key, derivatives)
		}
	}
	for _, key := range []string{"maintenance", "pendingFileDeletions", "references", "missingFiles"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("stats missing %q: %v", key, body)
		}
	}

	response, payload = e.api(t, http.MethodPost, "/media/api/v1/maintenance/gc", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("gc = %d %s", response.StatusCode, payload)
	}
	gc := decode(t, payload)
	for _, key := range []string{"purgedAssets", "purgedBlobs", "removedFiles", "removedSessions", "removedUploads", "removedTmp", "missingFiles"} {
		if _, ok := gc[key]; !ok {
			t.Fatalf("gc missing %q: %v", key, gc)
		}
	}

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats after gc = %d", response.StatusCode)
	}
	status := decode(t, payload)["maintenance"].(map[string]any)
	if status["runs"].(float64) < 1 || status["lastRunAt"] == nil {
		t.Fatalf("maintenance status = %v", status)
	}
}
