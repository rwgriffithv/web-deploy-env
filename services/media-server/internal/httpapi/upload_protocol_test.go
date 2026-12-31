package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	authkitjwt "github.com/rwgriffithv/web-deploy-env/services/go-authkit/jwt"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

func (e *env) uploadTokenFor(subject string, maxBytes int64, visibility, kind string) string {
	claims := map[string]any{"max_bytes": float64(maxBytes), "visibility": visibility}
	if kind != "" {
		claims["kind"] = kind
	}
	return e.auth.Sign("media_upload", claims, func(value *authkitjwt.Claims) {
		now := time.Now()
		value.Subject = subject
		value.IssuedAt = now.Unix()
		value.NotBefore = now.Unix()
		value.ExpiresAt = now.Add(48 * time.Hour).Unix()
	})
}

func tokenJTI(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("malformed token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		JTI string `json:"jti"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.JTI == "" {
		t.Fatal("token has no jti")
	}
	return claims.JTI
}

func (e *env) counterValue(t *testing.T, name string) int64 {
	t.Helper()
	response, payload := e.api(t, http.MethodGet, "/media/api/v1/stats", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stats = %d %s", response.StatusCode, payload)
	}
	counters := decode(t, payload)["counters"].(map[string]any)
	return int64(counters[name].(float64))
}

func (e *env) patchSettings(t *testing.T, body string) {
	t.Helper()
	response, payload := e.api(t, http.MethodPatch, "/media/api/v1/settings", []byte(body))
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch settings = %d %s", response.StatusCode, payload)
	}
}

func (e *env) uploadSession(t *testing.T, uploadID string) *store.UploadSession {
	t.Helper()
	session, err := e.server.db.GetUploadSession(context.Background(), uploadID)
	if err != nil {
		t.Fatal(err)
	}
	if session == nil {
		t.Fatalf("upload session %s not found", uploadID)
	}
	return session
}

func (e *env) createSessionFor(t *testing.T, token string, length int64, filename, visibility, kind string) string {
	t.Helper()
	response, payload := e.capabilityCreateUpload(t, token, length, filename, visibility, kind)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create session = %d %s", response.StatusCode, payload)
	}
	return uploadIDFromPayload(t, payload)
}

func (e *env) createServiceSession(t *testing.T, length int64, filename, visibility, kind string) string {
	t.Helper()
	response, payload := e.serviceCreateUpload(
		t, length, filename, visibility, kind, nextUploadIdempotencyKey(),
	)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service create session = %d %s", response.StatusCode, payload)
	}
	return uploadIDFromPayload(t, payload)
}

func (e *env) putChunkWithAuth(
	t *testing.T,
	uploadID string,
	auth string,
	offset int64,
	content []byte,
) (*http.Response, []byte) {
	t.Helper()
	digest := sha256.Sum256(content)
	return e.request(t, http.MethodPut, fmt.Sprintf("/media/uploads/%s/chunks/%d", uploadID, offset),
		map[string]string{
			"Authorization":       auth,
			"Content-Type":        "application/octet-stream",
			"Upload-Chunk-SHA256": hex.EncodeToString(digest[:]),
		}, content)
}

func (e *env) putServiceChunk(t *testing.T, uploadID string, offset int64, content []byte) (*http.Response, []byte) {
	t.Helper()
	return e.putChunkWithAuth(t, uploadID, "Bearer "+apiToken, offset, content)
}

func (e *env) completeUpload(t *testing.T, uploadID string) (*http.Response, []byte) {
	t.Helper()
	return e.request(t, http.MethodPost, "/media/uploads/"+uploadID+"/complete",
		map[string]string{"Authorization": "Bearer " + apiToken}, nil)
}

func (e *env) uploadStatus(t *testing.T, uploadID, auth string) (*http.Response, []byte) {
	t.Helper()
	return e.request(t, http.MethodGet, "/media/uploads/"+uploadID,
		map[string]string{"Authorization": auth}, nil)
}

func waitForUploadTemp(t *testing.T, tmpDir, uploadID string, want int64) string {
	t.Helper()
	dir := filepath.Join(tmpDir, "uploads", uploadID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(dir)
		if err == nil {
			for _, entry := range entries {
				if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".tmp") {
					info, statErr := entry.Info()
					if statErr == nil && info.Size() >= want {
						return filepath.Join(dir, entry.Name())
					}
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("upload temp for %s never reached %d bytes", uploadID, want)
	return ""
}

type asyncUploadResponse struct {
	response *http.Response
	body     []byte
	err      error
}

func (e *env) startSlowChunk(
	t *testing.T,
	uploadID, auth string,
	content []byte,
	initial int,
) (*io.PipeWriter, <-chan asyncUploadResponse) {
	t.Helper()
	reader, writer := io.Pipe()
	request, err := http.NewRequest(http.MethodPut,
		e.http.URL+"/media/uploads/"+uploadID+"/chunks/0", reader)
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = int64(len(content))
	request.Header.Set("Authorization", auth)
	request.Header.Set("Content-Type", "application/octet-stream")
	digest := sha256.Sum256(content)
	request.Header.Set("Upload-Chunk-SHA256", hex.EncodeToString(digest[:]))
	result := make(chan asyncUploadResponse, 1)
	go func() {
		response, doErr := e.http.Client().Do(request)
		if doErr != nil {
			result <- asyncUploadResponse{err: doErr}
			return
		}
		payload, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		result <- asyncUploadResponse{response: response, body: payload, err: readErr}
	}()
	if _, err := writer.Write(content[:initial]); err != nil {
		t.Fatalf("prime slow chunk: %v", err)
	}
	return writer, result
}

func finishSlowChunk(
	t *testing.T,
	writer *io.PipeWriter,
	content []byte,
	initial int,
	result <-chan asyncUploadResponse,
) asyncUploadResponse {
	t.Helper()
	if _, err := writer.Write(content[initial:]); err != nil {
		t.Fatalf("finish slow chunk: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close slow chunk: %v", err)
	}
	return <-result
}

func TestUploadProtocolRouteContractAndValidation(t *testing.T) {
	e := newEnv(t)
	token := e.uploadTokenFor("user:routes", 1024*1024, "public", "")

	// Legacy Tus methods and unknown methods under the prefix are 405 + Allow.
	for _, method := range []string{http.MethodOptions, http.MethodPatch, http.MethodDelete} {
		response, payload := e.request(t, method, "/media/uploads", map[string]string{
			"Authorization": "Upload " + token,
		}, nil)
		if response.StatusCode != http.StatusMethodNotAllowed ||
			decode(t, payload)["error"] != "method_not_allowed" {
			t.Fatalf("%s /media/uploads = %d %s", method, response.StatusCode, payload)
		}
		if response.Header.Get("Allow") != http.MethodPost {
			t.Fatalf("%s Allow = %q", method, response.Header.Get("Allow"))
		}
		if response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s Cache-Control = %q", method, response.Header.Get("Cache-Control"))
		}
	}

	response, payload := e.request(t, http.MethodPost, "/media/uploads", nil,
		uploadCreateJSON(t, 4, "x.pdf", "public", ""))
	if response.StatusCode != http.StatusUnauthorized ||
		decode(t, payload)["error"] != "capability_invalid" {
		t.Fatalf("unauthenticated create = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("unauthenticated Cache-Control = %q", response.Header.Get("Cache-Control"))
	}

	// Service callers require Idempotency-Key.
	response, payload = e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Authorization": "Bearer " + apiToken,
		"Content-Type":  "application/json",
	}, uploadCreateJSON(t, 4, "x.pdf", "public", ""))
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "validation_error" {
		t.Fatalf("missing idempotency key = %d %s", response.StatusCode, payload)
	}

	// Zero-byte uploads are rejected by design.
	response, payload = e.capabilityCreateUpload(t, token, 0, "x.pdf", "public", "")
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "validation_error" {
		t.Fatalf("zero length create = %d %s", response.StatusCode, payload)
	}

	// Unknown fields and malformed JSON are validation errors.
	response, payload = e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Authorization": "Upload " + token,
		"Content-Type":  "application/json",
	}, []byte(`{"length":4,"filename":"x.pdf","visibility":"public","extra":true}`))
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "validation_error" {
		t.Fatalf("unknown field create = %d %s", response.StatusCode, payload)
	}

	// Create returns the documented response shape.
	response, payload = e.capabilityCreateUpload(t, token, 4, "x.pdf", "public", "")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", response.StatusCode, payload)
	}
	created := decode(t, payload)
	for _, key := range []string{"uploadId", "state", "offset", "length", "chunkSize", "expiresAt"} {
		if _, ok := created[key]; !ok {
			t.Fatalf("create response missing %q: %s", key, payload)
		}
	}
	if created["state"] != "active" || created["offset"] != float64(0) ||
		created["length"] != float64(4) || created["chunkSize"] != float64(e.cfg.UploadChunkBytes) {
		t.Fatalf("create response = %v", created)
	}
	uploadID := created["uploadId"].(string)

	// GET status and HEAD status share the same metadata without a body.
	response, payload = e.uploadStatus(t, uploadID, "Upload "+token)
	if response.StatusCode != http.StatusOK || decode(t, payload)["uploadId"] != uploadID {
		t.Fatalf("status = %d %s", response.StatusCode, payload)
	}
	headResponse, headBody := e.request(t, http.MethodHead, "/media/uploads/"+uploadID,
		map[string]string{"Authorization": "Upload " + token}, nil)
	if headResponse.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD status = %d body=%q", headResponse.StatusCode, headBody)
	}
	if headResponse.ContentLength != int64(len(payload)) {
		t.Fatalf("HEAD Content-Length = %d, want %d", headResponse.ContentLength, len(payload))
	}

	// Wrong binding is 403 without leaking existence; unknown id is 404.
	otherToken := e.uploadTokenFor("user:routes", 1024*1024, "private", "")
	response, payload = e.uploadStatus(t, uploadID, "Upload "+otherToken)
	if response.StatusCode != http.StatusForbidden ||
		decode(t, payload)["error"] != "binding_mismatch" {
		t.Fatalf("cross-binding status = %d %s", response.StatusCode, payload)
	}
	missingID := strings.Repeat("a", 32)
	response, payload = e.uploadStatus(t, missingID, "Upload "+token)
	if response.StatusCode != http.StatusNotFound ||
		decode(t, payload)["error"] != "upload_not_found" {
		t.Fatalf("missing status = %d %s", response.StatusCode, payload)
	}
	response, payload = e.uploadStatus(t, "not-an-id", "Upload "+token)
	if response.StatusCode != http.StatusNotFound ||
		decode(t, payload)["error"] != "upload_not_found" {
		t.Fatalf("malformed id status = %d %s", response.StatusCode, payload)
	}

	// Method mismatches on upload resource routes return 405 + exact Allow.
	response, payload = e.request(t, http.MethodPatch, "/media/uploads/"+uploadID,
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusMethodNotAllowed ||
		response.Header.Get("Allow") != "GET, HEAD, DELETE" {
		t.Fatalf("PATCH resource = %d Allow=%q %s", response.StatusCode, response.Header.Get("Allow"), payload)
	}
	response, payload = e.request(t, http.MethodGet, "/media/uploads/"+uploadID+"/complete",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusMethodNotAllowed ||
		response.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET complete = %d Allow=%q %s", response.StatusCode, response.Header.Get("Allow"), payload)
	}
	response, payload = e.request(t, http.MethodPost, "/media/uploads/"+uploadID+"/chunks/0",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusMethodNotAllowed ||
		response.Header.Get("Allow") != http.MethodPut {
		t.Fatalf("POST chunk = %d Allow=%q %s", response.StatusCode, response.Header.Get("Allow"), payload)
	}
	response, payload = e.request(t, http.MethodPut, "/media/uploads/"+uploadID+"/chunks/01",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "validation_error" {
		t.Fatalf("non-canonical offset = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodPost, "/media/uploads/"+uploadID+"/unknown",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("unknown subroute = %d %s", response.StatusCode, payload)
	}

	// DELETE aborts idempotently and status reflects the terminal state.
	for attempt := 0; attempt < 2; attempt++ {
		response, payload = e.request(t, http.MethodDelete, "/media/uploads/"+uploadID,
			map[string]string{"Authorization": "Upload " + token}, nil)
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("DELETE attempt %d = %d %s", attempt, response.StatusCode, payload)
		}
	}
	response, payload = e.uploadStatus(t, uploadID, "Upload "+token)
	if response.StatusCode != http.StatusOK || decode(t, payload)["state"] != "aborted" {
		t.Fatalf("aborted status = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodPost, "/media/uploads/"+uploadID+"/complete",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("complete aborted = %d %s", response.StatusCode, payload)
	}
	body := decode(t, payload)
	if body["error"] != "upload_terminal" || body["state"] != "aborted" {
		t.Fatalf("complete aborted body = %s", payload)
	}
}

func TestUploadCapabilityBindingKindAndIdempotency(t *testing.T) {
	e := newEnv(t)

	// Capability visibility/kind are enforced at create.
	token := e.uploadTokenFor("user:binding", 1024*1024, "public", "document")
	response, payload := e.capabilityCreateUpload(t, token, 4, "x.pdf", "private", "document")
	if response.StatusCode != http.StatusForbidden ||
		decode(t, payload)["error"] != "binding_mismatch" {
		t.Fatalf("visibility mismatch = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capabilityCreateUpload(t, token, 4, "x.pdf", "public", "image")
	if response.StatusCode != http.StatusForbidden ||
		decode(t, payload)["error"] != "binding_mismatch" {
		t.Fatalf("kind mismatch = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capabilityCreateUpload(t, token, 4, "x.pdf", "public", "")
	if response.StatusCode != http.StatusForbidden ||
		decode(t, payload)["error"] != "binding_mismatch" {
		t.Fatalf("omitted kind mismatch = %d %s", response.StatusCode, payload)
	}
	// Invalid kind is a validation error for unrestricted service callers.
	response, payload = e.serviceCreateUpload(
		t, 4, "x.pdf", "public", "text", nextUploadIdempotencyKey(),
	)
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "validation_error" {
		t.Fatalf("invalid kind = %d %s", response.StatusCode, payload)
	}

	// Matching capability create returns 201, idempotent retry returns 200/status.
	response, payload = e.capabilityCreateUpload(t, token, 4, "x.pdf", "public", "document")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("matching create = %d %s", response.StatusCode, payload)
	}
	firstID := uploadIDFromPayload(t, payload)
	session := e.uploadSession(t, firstID)
	if session.Principal != "user:binding" || session.Visibility != store.VisibilityPublic ||
		session.Kind != store.KindDocument || session.DeclaredBytes != 4 {
		t.Fatalf("session binding = %+v", session)
	}
	response, payload = e.capabilityCreateUpload(t, token, 4, "x.pdf", "public", "document")
	if response.StatusCode != http.StatusOK || uploadIDFromPayload(t, payload) != firstID {
		t.Fatalf("idempotent retry = %d %s", response.StatusCode, payload)
	}
	// Same JTI with a changed binding conflicts.
	response, payload = e.capabilityCreateUpload(t, token, 5, "x.pdf", "public", "document")
	if response.StatusCode != http.StatusConflict ||
		decode(t, payload)["error"] != "upload_claim_mismatch" {
		t.Fatalf("changed binding retry = %d %s", response.StatusCode, payload)
	}

	// Capability callers may send Idempotency-Key only when it equals the JTI.
	otherToken := e.uploadTokenFor("user:binding", 1024*1024, "public", "")
	response, payload = e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Authorization":   "Upload " + otherToken,
		"Content-Type":    "application/json",
		"Idempotency-Key": "wrong-key",
	}, uploadCreateJSON(t, 4, "y.pdf", "public", ""))
	if response.StatusCode != http.StatusConflict ||
		decode(t, payload)["error"] != "upload_claim_mismatch" {
		t.Fatalf("wrong idempotency header = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Authorization":   "Upload " + otherToken,
		"Content-Type":    "application/json",
		"Idempotency-Key": tokenJTI(t, otherToken),
	}, uploadCreateJSON(t, 4, "y.pdf", "public", ""))
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("matching idempotency header = %d %s", response.StatusCode, payload)
	}

	// Capability lifetime must cover session TTL + finish budget + retry window.
	short := e.auth.Sign("media_upload", map[string]any{
		"max_bytes": float64(1024), "visibility": "public",
	}, func(value *authkitjwt.Claims) {
		value.Subject = "user:short"
	})
	response, payload = e.capabilityCreateUpload(t, short, 4, "x.pdf", "public", "")
	if response.StatusCode != http.StatusUnauthorized ||
		decode(t, payload)["error"] != "capability_ttl_too_short" {
		t.Fatalf("short ttl = %d %s", response.StatusCode, payload)
	}

	// Grant max_bytes caps declared length independently of the service setting.
	small := e.uploadTokenFor("user:small", 10, "public", "")
	response, payload = e.capabilityCreateUpload(t, small, 11, "x.pdf", "public", "")
	if response.StatusCode != http.StatusRequestEntityTooLarge ||
		decode(t, payload)["error"] != "length_exceeds_limit" {
		t.Fatalf("grant length cap = %d %s", response.StatusCode, payload)
	}

	// Service idempotency uses the caller-supplied key.
	key := nextUploadIdempotencyKey()
	response, payload = e.serviceCreateUpload(t, 4, "x.pdf", "public", "", key)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service create = %d %s", response.StatusCode, payload)
	}
	serviceID := uploadIDFromPayload(t, payload)
	response, payload = e.serviceCreateUpload(t, 4, "x.pdf", "public", "", key)
	if response.StatusCode != http.StatusOK || uploadIDFromPayload(t, payload) != serviceID {
		t.Fatalf("service idempotent retry = %d %s", response.StatusCode, payload)
	}
	response, payload = e.serviceCreateUpload(t, 4, "other.pdf", "public", "", key)
	if response.StatusCode != http.StatusConflict ||
		decode(t, payload)["error"] != "upload_claim_mismatch" {
		t.Fatalf("service binding mismatch = %d %s", response.StatusCode, payload)
	}
}

func TestUploadChunkValidationLifecycleAndIdempotentReplay(t *testing.T) {
	e := newEnv(t)
	content := samplePDF
	contentHash := sha256.Sum256(content)
	hashHex := hex.EncodeToString(contentHash[:])
	uploadID := e.createServiceSession(t, int64(len(content)), "doc.pdf", "public", "")

	// Chunk validation: header, length, offset, hash.
	response, payload := e.putChunkWithAuth(t, uploadID, "Bearer "+apiToken, 0, nil)
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "validation_error" {
		t.Fatalf("zero chunk = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodPut, "/media/uploads/"+uploadID+"/chunks/0",
		map[string]string{
			"Authorization":       "Bearer " + apiToken,
			"Upload-Chunk-SHA256": strings.ToUpper(hashHex),
		}, content)
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "validation_error" {
		t.Fatalf("uppercase hash = %d %s", response.StatusCode, payload)
	}
	// Transfer-Encoding chunked / unknown Content-Length is 411.
	chunkedRequest, err := http.NewRequest(http.MethodPut,
		e.http.URL+"/media/uploads/"+uploadID+"/chunks/0", io.NopCloser(bytes.NewReader(content)))
	if err != nil {
		t.Fatal(err)
	}
	chunkedRequest.ContentLength = -1
	chunkedRequest.Header.Set("Authorization", "Bearer "+apiToken)
	chunkedRequest.Header.Set("Upload-Chunk-SHA256", hashHex)
	chunkedResponse, err := e.http.Client().Do(chunkedRequest)
	if err != nil {
		t.Fatal(err)
	}
	chunkedBody, _ := io.ReadAll(chunkedResponse.Body)
	_ = chunkedResponse.Body.Close()
	if chunkedResponse.StatusCode != http.StatusLengthRequired ||
		decode(t, chunkedBody)["error"] != "length_required" {
		t.Fatalf("chunked chunk = %d %s", chunkedResponse.StatusCode, chunkedBody)
	}
	// Offset beyond committed boundary is 409 offset_mismatch.
	response, payload = e.putServiceChunk(t, uploadID, 4, content)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("future offset = %d %s", response.StatusCode, payload)
	}
	body := decode(t, payload)
	if body["error"] != "offset_mismatch" || body["offset"] != float64(0) {
		t.Fatalf("future offset body = %s", payload)
	}
	// Wrong hash on an uncommitted boundary does not advance offset.
	badHash := strings.Repeat("0", 64)
	response, payload = e.request(t, http.MethodPut, "/media/uploads/"+uploadID+"/chunks/0",
		map[string]string{
			"Authorization":       "Bearer " + apiToken,
			"Upload-Chunk-SHA256": badHash,
		}, content)
	if response.StatusCode != http.StatusUnprocessableEntity ||
		decode(t, payload)["error"] != "chunk_hash_mismatch" {
		t.Fatalf("bad hash = %d %s", response.StatusCode, payload)
	}
	if session := e.uploadSession(t, uploadID); session.BytesReceived != 0 {
		t.Fatalf("bad hash advanced offset: %+v", session)
	}
	// Incomplete completion reports committed offset.
	response, payload = e.completeUpload(t, uploadID)
	if response.StatusCode != http.StatusConflict ||
		decode(t, payload)["error"] != "upload_incomplete" ||
		decode(t, payload)["offset"] != float64(0) {
		t.Fatalf("incomplete complete = %d %s", response.StatusCode, payload)
	}

	// Successful chunk advances and commits.
	response, payload = e.putServiceChunk(t, uploadID, 0, content)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("chunk = %d %s", response.StatusCode, payload)
	}
	if decode(t, payload)["offset"] != float64(len(content)) {
		t.Fatalf("chunk response = %s", payload)
	}
	// Replay at committed offset returns current offset without changing state.
	response, payload = e.putServiceChunk(t, uploadID, 0, content)
	if response.StatusCode != http.StatusOK ||
		decode(t, payload)["offset"] != float64(len(content)) {
		t.Fatalf("replay chunk = %d %s", response.StatusCode, payload)
	}
	// Oversized chunk for remaining declared bytes is 413.
	response, payload = e.putServiceChunk(t, uploadID, int64(len(content)), content)
	if response.StatusCode != http.StatusRequestEntityTooLarge ||
		decode(t, payload)["error"] != "length_exceeds_limit" {
		t.Fatalf("oversized chunk = %d %s", response.StatusCode, payload)
	}

	// Completion is asynchronous 202 and idempotent until completed.
	response, payload = e.completeUpload(t, uploadID)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("complete = %d %s", response.StatusCode, payload)
	}
	if decode(t, payload)["state"] != "finishing" || response.Header.Get("Retry-After") == "" {
		t.Fatalf("complete response = %d %s Retry-After=%q",
			response.StatusCode, payload, response.Header.Get("Retry-After"))
	}
	completedResponse, completedPayload := e.waitForUploadAsset(t, uploadID)
	if completedResponse.StatusCode != http.StatusOK {
		t.Fatalf("completed asset = %d %s", completedResponse.StatusCode, completedPayload)
	}
	assetID := decode(t, completedPayload)["id"].(string)
	response, payload = e.uploadStatus(t, uploadID, "Bearer "+apiToken)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("completed status = %d %s", response.StatusCode, payload)
	}
	status := decode(t, payload)
	if status["state"] != "completed" || status["assetId"] != assetID {
		t.Fatalf("completed status body = %s", payload)
	}
	response, payload = e.completeUpload(t, uploadID)
	if response.StatusCode != http.StatusOK ||
		decode(t, payload)["assetId"] != assetID {
		t.Fatalf("complete completed = %d %s", response.StatusCode, payload)
	}
	response, payload = e.putServiceChunk(t, uploadID, int64(len(content)), content)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("chunk after complete = %d %s", response.StatusCode, payload)
	}
	body = decode(t, payload)
	if body["error"] != "upload_terminal" || body["state"] != "completed" {
		t.Fatalf("chunk after complete body = %s", payload)
	}
	response, payload = e.request(t, http.MethodDelete, "/media/uploads/"+uploadID,
		map[string]string{"Authorization": "Bearer " + apiToken}, nil)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("delete completed = %d %s", response.StatusCode, payload)
	}
}

func TestUploadCommittedOffsetDivergenceBurnsSession(t *testing.T) {
	e := newEnv(t)
	content := samplePDF
	uploadID := e.createServiceSession(t, int64(len(content)*2), "doc.pdf", "public", "")
	response, payload := e.putServiceChunk(t, uploadID, 0, content)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("initial chunk = %d %s", response.StatusCode, payload)
	}
	badHash := strings.Repeat("a", 64)
	for attempt := 1; attempt <= 4; attempt++ {
		response, payload = e.request(t, http.MethodPut, "/media/uploads/"+uploadID+"/chunks/0",
			map[string]string{
				"Authorization":       "Bearer " + apiToken,
				"Upload-Chunk-SHA256": badHash,
			}, content)
		if response.StatusCode != http.StatusUnprocessableEntity ||
			decode(t, payload)["error"] != "chunk_hash_mismatch" {
			t.Fatalf("divergence %d = %d %s", attempt, response.StatusCode, payload)
		}
	}
	response, payload = e.request(t, http.MethodPut, "/media/uploads/"+uploadID+"/chunks/0",
		map[string]string{
			"Authorization":       "Bearer " + apiToken,
			"Upload-Chunk-SHA256": badHash,
		}, content)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("fifth divergence = %d %s", response.StatusCode, payload)
	}
	body := decode(t, payload)
	if body["error"] != "upload_terminal" || body["state"] != "failed" {
		t.Fatalf("fifth divergence body = %s", payload)
	}
}

func TestUploadFailedIngestIsTerminal(t *testing.T) {
	e := newEnv(t)
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>`)
	token := e.uploadTokenFor("user:failed", 1024*1024, "public", "document")
	uploadID := e.createSessionFor(t, token, int64(len(svg)), "bad.svg", "public", "document")
	response, payload := e.putChunkWithAuth(t, uploadID, "Upload "+token, 0, svg)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("chunk = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodPost, "/media/uploads/"+uploadID+"/complete",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("complete = %d %s", response.StatusCode, payload)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		response, payload = e.uploadStatus(t, uploadID, "Upload "+token)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d %s", response.StatusCode, payload)
		}
		status := decode(t, payload)
		if status["state"] == "failed" {
			if reason, _ := status["error"].(string); reason == "" {
				t.Fatalf("failed status has no error: %s", payload)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upload never failed: %s", payload)
		}
		time.Sleep(10 * time.Millisecond)
	}
	response, payload = e.completeUpload(t, uploadID)
	// Service token is a different binding from the capability session.
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("service complete cross-binding = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodPost, "/media/uploads/"+uploadID+"/complete",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("complete failed = %d %s", response.StatusCode, payload)
	}
	if body := decode(t, payload); body["error"] != "upload_terminal" || body["state"] != "failed" {
		t.Fatalf("complete failed body = %s", payload)
	}
	response, payload = e.putChunkWithAuth(t, uploadID, "Upload "+token, int64(len(svg)), svg)
	if response.StatusCode != http.StatusConflict ||
		decode(t, payload)["error"] != "upload_terminal" {
		t.Fatalf("chunk failed upload = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodDelete, "/media/uploads/"+uploadID,
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("delete failed upload = %d %s", response.StatusCode, payload)
	}
}

func TestUploadSessionCapsCountersAndAbortRelease(t *testing.T) {
	e := newEnv(t)
	subject := "user:limits"
	tokens := []string{
		e.uploadTokenFor(subject, 1024*1024, "public", ""),
		e.uploadTokenFor(subject, 1024*1024, "public", ""),
		e.uploadTokenFor(subject, 1024*1024, "public", ""),
	}
	uploadIDs := []string{}
	for index, token := range tokens {
		response, payload := e.capabilityCreateUpload(t, token, 4, "x.pdf", "public", "")
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("create %d = %d %s", index, response.StatusCode, payload)
		}
		uploadIDs = append(uploadIDs, uploadIDFromPayload(t, payload))
	}

	before := e.counterValue(t, "rateLimited")
	blocked := e.uploadTokenFor(subject, 1024*1024, "public", "")
	response, payload := e.capabilityCreateUpload(t, blocked, 4, "x.pdf", "public", "")
	if response.StatusCode != http.StatusTooManyRequests ||
		decode(t, payload)["error"] != "rate_limited" {
		t.Fatalf("fourth create = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("session cap Cache-Control = %q", response.Header.Get("Cache-Control"))
	}
	retry, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err != nil || retry < 1 || retry > 300 {
		t.Fatalf("Retry-After = %q", response.Header.Get("Retry-After"))
	}
	if after := e.counterValue(t, "rateLimited"); after != before+1 {
		t.Fatalf("rateLimited delta = %d", after-before)
	}

	other := e.uploadTokenFor("user:other", 1024*1024, "public", "")
	response, payload = e.capabilityCreateUpload(t, other, 4, "x.pdf", "public", "")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("other subject create = %d %s", response.StatusCode, payload)
	}

	response, payload = e.request(t, http.MethodDelete, "/media/uploads/"+uploadIDs[0],
		map[string]string{"Authorization": "Upload " + tokens[0]}, nil)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("abort = %d %s", response.StatusCode, payload)
	}
	response, payload = e.capabilityCreateUpload(t, blocked, 4, "x.pdf", "public", "")
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create after abort = %d %s", response.StatusCode, payload)
	}
}

func TestUploadGlobalCapAndServiceSessionCap(t *testing.T) {
	e := newEnv(t)
	e.patchSettings(t, `{"upload_sessions_per_subject":10,"upload_sessions_total":2}`)
	first := e.uploadTokenFor("user:global-a", 1024*1024, "public", "")
	second := e.uploadTokenFor("user:global-b", 1024*1024, "public", "")
	for index, token := range []string{first, second} {
		response, payload := e.capabilityCreateUpload(t, token, 4, "x.pdf", "public", "")
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("global create %d = %d %s", index, response.StatusCode, payload)
		}
	}
	before := e.counterValue(t, "overloaded")
	third := e.uploadTokenFor("user:global-c", 1024*1024, "public", "")
	response, payload := e.capabilityCreateUpload(t, third, 4, "x.pdf", "public", "")
	if response.StatusCode != http.StatusServiceUnavailable ||
		decode(t, payload)["error"] != "storage_unavailable" {
		t.Fatalf("global cap = %d %s", response.StatusCode, payload)
	}
	retry, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err != nil || retry < 1 || retry > 300 {
		t.Fatalf("global Retry-After = %q", response.Header.Get("Retry-After"))
	}
	if after := e.counterValue(t, "overloaded"); after != before+1 {
		t.Fatalf("overloaded delta = %d", after-before)
	}

	// Service profile has its own session cap under service:management.
	e2 := newEnv(t)
	e2.patchSettings(t, `{"upload_service_sessions":1,"upload_sessions_total":10}`)
	serviceID := e2.createServiceSession(t, 4, "a.pdf", "public", "")
	response, payload = e2.serviceCreateUpload(
		t, 4, "b.pdf", "public", "", nextUploadIdempotencyKey(),
	)
	if response.StatusCode != http.StatusTooManyRequests ||
		decode(t, payload)["error"] != "rate_limited" {
		t.Fatalf("service cap = %d %s", response.StatusCode, payload)
	}
	serviceRetry, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err != nil || serviceRetry < 1 || serviceRetry > 300 {
		t.Fatalf("service Retry-After = %q", response.Header.Get("Retry-After"))
	}
	response, payload = e2.request(t, http.MethodDelete, "/media/uploads/"+serviceID,
		map[string]string{"Authorization": "Bearer " + apiToken}, nil)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("service abort = %d %s", response.StatusCode, payload)
	}
	response, payload = e2.serviceCreateUpload(t, 4, "b.pdf", "public", "", nextUploadIdempotencyKey())
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service create after abort = %d %s", response.StatusCode, payload)
	}
}

func TestUploadStreamSlotRejectsConcurrentTransfer(t *testing.T) {
	e := newEnv(t)
	e.patchSettings(t, `{"upload_stream_concurrency":1}`)
	holderID := e.createServiceSession(t, int64(len(samplePDF)), "holder.pdf", "public", "")
	otherID := e.createServiceSession(t, int64(len(samplePDF)), "other.pdf", "public", "")

	writer, result := e.startSlowChunk(t, holderID, "Bearer "+apiToken, samplePDF, 10)
	defer func() { _ = writer.Close() }()
	waitForUploadTemp(t, e.server.storage.TmpDir(), holderID, 10)

	before := e.counterValue(t, "overloaded")
	response, payload := e.putServiceChunk(t, otherID, 0, samplePDF)
	if response.StatusCode != http.StatusServiceUnavailable ||
		decode(t, payload)["error"] != "storage_unavailable" {
		t.Fatalf("slot rejection = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Retry-After") != "1" {
		t.Fatalf("slot Retry-After = %q", response.Header.Get("Retry-After"))
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("slot Cache-Control = %q", response.Header.Get("Cache-Control"))
	}
	if after := e.counterValue(t, "overloaded"); after != before+1 {
		t.Fatalf("overloaded delta = %d", after-before)
	}

	completed := finishSlowChunk(t, writer, samplePDF, 10, result)
	if completed.err != nil || completed.response == nil ||
		completed.response.StatusCode != http.StatusOK {
		t.Fatalf("holder chunk = %+v", completed)
	}
	response, payload = e.putServiceChunk(t, otherID, 0, samplePDF)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("other chunk after slot release = %d %s", response.StatusCode, payload)
	}
}

func TestUploadByteRateBucketReservationAndRefund(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MEDIA_MAX_UPLOAD_MB":                  "2",
		"MEDIA_UPLOAD_SERVICE_RATE_MB_PER_MIN": "1",
		"MEDIA_UPLOAD_SERVICE_RATE_BURST_MB":   "1",
	})
	ctx := context.Background()
	megabyte := int64(1024 * 1024)
	total := int64(2 * 1024 * 1024)
	uploadID := e.createServiceSession(t, total, "big.bin", "public", "")

	// A partial body reserves then refunds the unread portion: only the bytes
	// actually streamed are charged against the shared bucket.
	address := strings.TrimPrefix(e.http.URL, "http://")
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	declaredPartial := 512 * 1024
	digest := sha256.Sum256(bytes.Repeat([]byte("a"), declaredPartial))
	rawRequest := "PUT /media/uploads/" + uploadID + "/chunks/0 HTTP/1.1\r\n" +
		"Host: " + address + "\r\n" +
		"Authorization: Bearer " + apiToken + "\r\n" +
		"Upload-Chunk-SHA256: " + hex.EncodeToString(digest[:]) + "\r\n" +
		"Content-Length: " + strconv.Itoa(declaredPartial) + "\r\n" +
		"Connection: close\r\n\r\n"
	if _, err := connection.Write([]byte(rawRequest)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Write(bytes.Repeat([]byte("a"), 10)); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		var tokens float64
		err := e.server.db.DB().QueryRowContext(ctx,
			`SELECT tokens FROM upload_byte_rates WHERE principal = $1`,
			"service:management",
		).Scan(&tokens)
		if err == nil && tokens > float64(megabyte)-1000 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("partial upload tokens after refund = %v err=%v", tokens, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Without the refund, only ~512 KiB would remain and this would fail.
	large := bytes.Repeat([]byte("b"), 1000*1024)
	response, payload := e.putServiceChunk(t, uploadID, 0, large)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("chunk after refund = %d %s", response.StatusCode, payload)
	}

	before := e.counterValue(t, "rateLimited")
	blocked := bytes.Repeat([]byte("c"), 128*1024)
	response, payload = e.putServiceChunk(t, uploadID, int64(len(large)), blocked)
	if response.StatusCode != http.StatusTooManyRequests ||
		decode(t, payload)["error"] != "rate_limited" {
		t.Fatalf("exhausted bucket = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Retry-After") == "" {
		t.Fatal("rate limit missing Retry-After")
	}
	if after := e.counterValue(t, "rateLimited"); after != before+1 {
		t.Fatalf("rateLimited delta = %d", after-before)
	}
	if session := e.uploadSession(t, uploadID); session.BytesReceived != int64(len(large)) {
		t.Fatalf("denied reservation advanced offset: %+v", session)
	}
}

func TestUploadExpiryRetentionAndTerminalErrors(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	token := e.uploadTokenFor("user:expiry", 1024*1024, "public", "")
	uploadID := e.createSessionFor(t, token, int64(len(samplePDF)), "x.pdf", "public", "")

	// Backdate expiry: status reports expired deterministically before GC.
	if _, err := e.server.db.DB().ExecContext(ctx,
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE upload_id = $1`,
		uploadID,
	); err != nil {
		t.Fatal(err)
	}
	response, payload := e.uploadStatus(t, uploadID, "Upload "+token)
	if response.StatusCode != http.StatusOK || decode(t, payload)["state"] != "expired" {
		t.Fatalf("expired status = %d %s", response.StatusCode, payload)
	}
	response, payload = e.putChunkWithAuth(t, uploadID, "Upload "+token, 0, samplePDF)
	if response.StatusCode != http.StatusConflict ||
		decode(t, payload)["error"] != "upload_expired" {
		t.Fatalf("expired chunk = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodPost, "/media/uploads/"+uploadID+"/complete",
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusConflict ||
		decode(t, payload)["error"] != "upload_expired" {
		t.Fatalf("expired complete = %d %s", response.StatusCode, payload)
	}
	response, payload = e.request(t, http.MethodDelete, "/media/uploads/"+uploadID,
		map[string]string{"Authorization": "Upload " + token}, nil)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("expired delete = %d %s", response.StatusCode, payload)
	}

	// Sweep transitions lapsed rows to expired, then cleans terminal chunks
	// after grace without deleting the session row before retention.
	secondToken := e.uploadTokenFor("user:expiry2", 1024*1024, "public", "")
	secondID := e.createSessionFor(t, secondToken, int64(len(samplePDF)), "y.pdf", "public", "")
	response, payload = e.putChunkWithAuth(t, secondID, "Upload "+secondToken, 0, samplePDF)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("chunk = %d %s", response.StatusCode, payload)
	}
	if _, err := e.server.db.DB().ExecContext(ctx,
		`UPDATE upload_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE upload_id = $1`,
		secondID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := e.server.uploads.SweepUploads(ctx); err != nil {
		t.Fatal(err)
	}
	if session := e.uploadSession(t, secondID); session.State != store.UploadExpired {
		t.Fatalf("swept session = %+v", session)
	}
	if _, err := e.server.db.DB().ExecContext(ctx,
		`UPDATE upload_sessions SET updated_at = clock_timestamp() - interval '11 minutes' WHERE upload_id = $1`,
		secondID,
	); err != nil {
		t.Fatal(err)
	}
	removed, err := e.server.uploads.SweepUploads(ctx)
	if err != nil || removed == 0 {
		t.Fatalf("second sweep removed=%d err=%v", removed, err)
	}
	chunks, err := e.server.db.ListUploadChunks(ctx, secondID)
	if err != nil || len(chunks) != 0 {
		t.Fatalf("chunks after sweep = %v, %v", chunks, err)
	}

	// Terminal row retention requires retention + capability expiry + 1h.
	if _, err := e.server.db.DB().ExecContext(ctx,
		`UPDATE upload_sessions SET updated_at = clock_timestamp() - interval '25 hours',
		     capability_expires_at = clock_timestamp() - interval '2 hours'
		 WHERE upload_id = $1`,
		secondID,
	); err != nil {
		t.Fatal(err)
	}
	purged, err := e.server.db.CleanupTerminalUploadSessions(ctx, 24*time.Hour)
	if err != nil || purged == 0 {
		t.Fatalf("retention cleanup = %d, %v", purged, err)
	}
	response, payload = e.uploadStatus(t, secondID, "Upload "+secondToken)
	if response.StatusCode != http.StatusNotFound ||
		decode(t, payload)["error"] != "upload_not_found" {
		t.Fatalf("purged status = %d %s", response.StatusCode, payload)
	}
}

func TestUploadChunkDisconnectCleansTempAndReleasesLease(t *testing.T) {
	e := newEnv(t)
	e.patchSettings(t, `{"upload_service_sessions":1}`)
	uploadID := e.createServiceSession(t, int64(len(samplePDF)), "doc.pdf", "public", "")
	address := strings.TrimPrefix(e.http.URL, "http://")
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(samplePDF)
	request := "PUT /media/uploads/" + uploadID + "/chunks/0 HTTP/1.1\r\n" +
		"Host: " + address + "\r\n" +
		"Authorization: Bearer " + apiToken + "\r\n" +
		"Upload-Chunk-SHA256: " + hex.EncodeToString(digest[:]) + "\r\n" +
		"Content-Length: " + strconv.Itoa(len(samplePDF)+1024) + "\r\n" +
		"Connection: close\r\n\r\n"
	if _, err := connection.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Write(samplePDF[:10]); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()

	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		session := e.uploadSession(t, uploadID)
		var leaseCount int
		if err := e.server.db.DB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM upload_leases WHERE upload_id = $1`, uploadID,
		).Scan(&leaseCount); err != nil {
			t.Fatal(err)
		}
		tmpDir := filepath.Join(e.server.storage.TmpDir(), "uploads", uploadID)
		entries, _ := os.ReadDir(tmpDir)
		if session.State == store.UploadActive && session.BytesReceived == 0 &&
			leaseCount == 0 && len(entries) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upload state after disconnect = %+v lease=%d entries=%d",
				session, leaseCount, len(entries))
		}
		time.Sleep(10 * time.Millisecond)
	}
	response, payload := e.serviceCreateUpload(
		t, 4, "blocked.pdf", "public", "", nextUploadIdempotencyKey(),
	)
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("service cap after disconnect = %d %s", response.StatusCode, payload)
	}
	// The interrupted session is still resumable and can complete normally.
	response, payload = e.putServiceChunk(t, uploadID, 0, samplePDF)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("resumed chunk = %d %s", response.StatusCode, payload)
	}
	response, payload = e.completeUpload(t, uploadID)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("resumed complete = %d %s", response.StatusCode, payload)
	}
	completedResponse, completedPayload := e.waitForUploadAsset(t, uploadID)
	if completedResponse.StatusCode != http.StatusOK {
		t.Fatalf("resumed asset = %d %s", completedResponse.StatusCode, completedPayload)
	}
	response, payload = e.serviceCreateUpload(t, 4, "after.pdf", "public", "", nextUploadIdempotencyKey())
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("service create after completion = %d %s", response.StatusCode, payload)
	}
}
