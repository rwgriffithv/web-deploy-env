package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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

func testStringPointer(value string) *string { return &value }

func (e *env) uploadTokenFor(subject string, maxBytes int64, visibility, kind string) string {
	claims := map[string]any{"max_bytes": float64(maxBytes), "visibility": visibility}
	if kind != "" {
		claims["kind"] = kind
	}
	return e.auth.Sign("media_upload", claims, func(value *authkitjwt.Claims) {
		value.Subject = subject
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

func (e *env) sessionForToken(t *testing.T, token string) *store.UploadSession {
	t.Helper()
	session, err := e.server.db.GetUploadSessionByJTI(context.Background(), tokenJTI(t, token))
	if err != nil {
		t.Fatal(err)
	}
	return session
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

func (e *env) tusHead(t *testing.T, location, token string) (*http.Response, []byte) {
	t.Helper()
	return e.request(t, http.MethodHead, location, map[string]string{
		"Tus-Resumable": "1.0.0",
		"Authorization": "Upload " + token,
	}, nil)
}

func (e *env) tusDelete(t *testing.T, location, token string) (*http.Response, []byte) {
	t.Helper()
	return e.request(t, http.MethodDelete, location, map[string]string{
		"Tus-Resumable": "1.0.0",
		"Authorization": "Upload " + token,
	}, nil)
}

func (e *env) tusPatch(t *testing.T, location, token string, offset int, body []byte) (*http.Response, []byte) {
	t.Helper()
	return e.request(t, http.MethodPatch, location, map[string]string{
		"Tus-Resumable": "1.0.0",
		"Upload-Offset": strconv.Itoa(offset),
		"Content-Type":  "application/offset+octet-stream",
		"Authorization": "Upload " + token,
	}, body)
}

func (e *env) tusCreateDetailed(
	t *testing.T,
	token string,
	length int,
	metadata map[string]string,
) (*http.Response, []byte, string) {
	t.Helper()
	if metadata == nil {
		metadata = map[string]string{"filename": "tus.pdf", "visibility": "public"}
	}
	response, payload := e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Tus-Resumable":   "1.0.0",
		"Upload-Length":   strconv.Itoa(length),
		"Upload-Metadata": metadataHeader(metadata),
		"Authorization":   "Upload " + token,
	}, nil)
	return response, payload, response.Header.Get("Location")
}

func (e *env) tusCreateWithBody(
	t *testing.T,
	token string,
	length int,
	metadata map[string]string,
	body []byte,
) (*http.Response, []byte) {
	t.Helper()
	if metadata == nil {
		metadata = map[string]string{"filename": "tus.pdf", "visibility": "public"}
	}
	return e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Tus-Resumable":   "1.0.0",
		"Upload-Length":   strconv.Itoa(length),
		"Upload-Metadata": metadataHeader(metadata),
		"Content-Type":    "application/offset+octet-stream",
		"Authorization":   "Upload " + token,
	}, body)
}

type asyncTusResponse struct {
	response *http.Response
	body     []byte
	err      error
}

func (e *env) startSlowPatch(
	t *testing.T,
	location, token string,
	content []byte,
	initial int,
) (*io.PipeWriter, <-chan asyncTusResponse) {
	t.Helper()
	reader, writer := io.Pipe()
	request, err := http.NewRequest(http.MethodPatch, e.http.URL+location, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = int64(len(content))
	request.Header.Set("Tus-Resumable", "1.0.0")
	request.Header.Set("Upload-Offset", "0")
	request.Header.Set("Content-Type", "application/offset+octet-stream")
	request.Header.Set("Authorization", "Upload "+token)
	result := make(chan asyncTusResponse, 1)
	go func() {
		response, err := e.http.Client().Do(request)
		if err != nil {
			result <- asyncTusResponse{err: err}
			return
		}
		payload, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		result <- asyncTusResponse{response: response, body: payload, err: readErr}
	}()
	if _, err := writer.Write(content[:initial]); err != nil {
		t.Fatalf("prime slow patch: %v", err)
	}
	return writer, result
}

func waitForTusBytes(t *testing.T, path string, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(path); err == nil && info.Size() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("tus binary %s never reached %d bytes", path, want)
}

func finishSlowPatch(t *testing.T, writer *io.PipeWriter, content []byte, initial int, result <-chan asyncTusResponse) asyncTusResponse {
	t.Helper()
	if _, err := writer.Write(content[initial:]); err != nil {
		t.Fatalf("finish slow patch: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close slow patch: %v", err)
	}
	return <-result
}

func TestTusSessionCapRetryAfterAndRateLimitCounter(t *testing.T) {
	e := newEnv(t)
	subject := "user:limits"
	tokens := []string{
		e.uploadTokenFor(subject, 1024*1024, "public", ""),
		e.uploadTokenFor(subject, 1024*1024, "public", ""),
		e.uploadTokenFor(subject, 1024*1024, "public", ""),
	}
	locations := []string{}
	for index, token := range tokens {
		response, location := e.tusCreate(t, token, 4, nil)
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("create %d = %d", index, response.StatusCode)
		}
		locations = append(locations, location)
	}

	before := e.counterValue(t, "rateLimited")
	blocked := e.uploadTokenFor(subject, 1024*1024, "public", "")
	response, payload, _ := e.tusCreateDetailed(t, blocked, 4, nil)
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("fourth create = %d %s", response.StatusCode, payload)
	}
	if decode(t, payload)["error"] != "too_many_active_uploads" {
		t.Fatalf("body = %s", payload)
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
	response, _ = e.tusCreate(t, other, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("other subject = %d", response.StatusCode)
	}

	response, _ = e.tusDelete(t, locations[0], tokens[0])
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("abort = %d", response.StatusCode)
	}
	response, _ = e.tusCreate(t, blocked, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create after abort = %d", response.StatusCode)
	}
}

func TestTusGlobalCapRetryAfterAndOverloadedCounter(t *testing.T) {
	e := newEnv(t)
	e.patchSettings(t, `{"upload_sessions_per_subject":10,"upload_sessions_total":2}`)
	first := e.uploadTokenFor("user:a", 1024*1024, "public", "")
	second := e.uploadTokenFor("user:b", 1024*1024, "public", "")
	for _, token := range []string{first, second} {
		response, _ := e.tusCreate(t, token, 4, nil)
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("create = %d", response.StatusCode)
		}
	}

	before := e.counterValue(t, "overloaded")
	third := e.uploadTokenFor("user:c", 1024*1024, "public", "")
	response, payload, _ := e.tusCreateDetailed(t, third, 4, nil)
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("global cap = %d %s", response.StatusCode, payload)
	}
	if decode(t, payload)["error"] != "upload_capacity_exhausted" {
		t.Fatalf("body = %s", payload)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("global cap Cache-Control = %q", response.Header.Get("Cache-Control"))
	}
	retry, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err != nil || retry < 1 || retry > 300 {
		t.Fatalf("Retry-After = %q", response.Header.Get("Retry-After"))
	}
	if after := e.counterValue(t, "overloaded"); after != before+1 {
		t.Fatalf("overloaded delta = %d", after-before)
	}
}

func TestTusTerminalAndExpiredResponses(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	expired := e.uploadToken(1024*1024, "public", "")
	response, location := e.tusCreate(t, expired, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("expired create = %d", response.StatusCode)
	}
	id := strings.TrimPrefix(location, "/media/uploads/")
	if err := e.server.db.BackdateUploadSessionCreated(
		ctx, id, time.Now().Add(-2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	response, _ = e.tusHead(t, location, expired)
	if response.StatusCode != http.StatusGone {
		t.Fatalf("expired HEAD = %d", response.StatusCode)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expired HEAD Cache-Control = %q", response.Header.Get("Cache-Control"))
	}
	session := e.sessionForToken(t, expired)
	if session == nil || session.State != store.UploadExpired {
		t.Fatalf("expired session = %+v", session)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TusDir, id+".info")); !os.IsNotExist(err) {
		t.Fatalf("expired request must clean metadata: %v", err)
	}
	response, _ = e.tusHead(t, location, expired)
	if response.StatusCode != http.StatusGone {
		t.Fatalf("expired state HEAD = %d", response.StatusCode)
	}

	aborted := e.uploadToken(1024*1024, "public", "")
	response, abortedLocation := e.tusCreate(t, aborted, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("abort create = %d", response.StatusCode)
	}
	response, _ = e.tusDelete(t, abortedLocation, aborted)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("abort = %d", response.StatusCode)
	}
	session = e.sessionForToken(t, aborted)
	if session == nil || session.State != store.UploadAborted {
		t.Fatalf("aborted session = %+v", session)
	}
	response, _ = e.tusHead(t, abortedLocation, aborted)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("aborted HEAD = %d", response.StatusCode)
	}

	completed := e.uploadToken(1024*1024, "public", "")
	response, completedLocation := e.tusCreate(t, completed, len(samplePDF), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("complete create = %d", response.StatusCode)
	}
	response, payload := e.tusPatch(t, completedLocation, completed, 0, samplePDF)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("complete patch = %d %s", response.StatusCode, payload)
	}
	session = e.sessionForToken(t, completed)
	if session == nil || session.State != store.UploadCompleted ||
		session.BytesReceived != int64(len(samplePDF)) {
		t.Fatalf("completed session = %+v", session)
	}
	response, _ = e.tusHead(t, completedLocation, completed)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("completed HEAD = %d", response.StatusCode)
	}
	response, _ = e.tusCreate(t, completed, 4, nil)
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("completed reuse = %d", response.StatusCode)
	}

	failed := e.uploadToken(1024*1024, "public", "")
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>`)
	response, failedLocation := e.tusCreate(t, failed, len(svg), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("failed create = %d", response.StatusCode)
	}
	response, _ = e.tusPatch(t, failedLocation, failed, 0, svg)
	if response.StatusCode == http.StatusNoContent {
		t.Fatalf("svg ingest should fail")
	}
	session = e.sessionForToken(t, failed)
	if session == nil || session.State != store.UploadFailed {
		t.Fatalf("failed session = %+v", session)
	}
	response, _ = e.tusHead(t, failedLocation, failed)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("failed HEAD = %d", response.StatusCode)
	}
}

func TestTusExtensionAdvertisementConcatAndCreationWithUpload(t *testing.T) {
	e := newEnv(t)
	token := e.uploadToken(1024*1024, "public", "")

	response, _ := e.request(t, http.MethodOptions, "/media/uploads", map[string]string{
		"Authorization": "Upload " + token,
	}, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("options = %d", response.StatusCode)
	}
	if extensions := response.Header.Get("Tus-Extension"); extensions != "creation,creation-with-upload,termination" {
		t.Fatalf("Tus-Extension = %q", extensions)
	}

	concat := e.uploadToken(1024*1024, "public", "")
	response, payload := e.request(t, http.MethodPost, "/media/uploads", map[string]string{
		"Tus-Resumable":   "1.0.0",
		"Upload-Length":   "4",
		"Upload-Metadata": metadataHeader(map[string]string{"filename": "x.pdf", "visibility": "public"}),
		"Upload-Concat":   "partial",
		"Authorization":   "Upload " + concat,
	}, nil)
	if response.StatusCode != http.StatusBadRequest ||
		decode(t, payload)["error"] != "concatenation_unsupported" {
		t.Fatalf("concat = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("concat Cache-Control = %q", response.Header.Get("Cache-Control"))
	}
	if session := e.sessionForToken(t, concat); session != nil {
		t.Fatalf("concat rejection inserted a session: %+v", session)
	}

	created := e.uploadToken(1024*1024, "public", "")
	response, payload = e.tusCreateWithBody(t, created, len(samplePDF), nil, samplePDF)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("creation-with-upload = %d %s", response.StatusCode, payload)
	}
	if assetID := response.Header.Get("X-Media-Asset-Id"); len(assetID) != 64 {
		t.Fatalf("creation-with-upload asset = %q", assetID)
	}
	session := e.sessionForToken(t, created)
	if session == nil || session.State != store.UploadCompleted ||
		session.BytesReceived != int64(len(samplePDF)) {
		t.Fatalf("creation-with-upload session = %+v", session)
	}
}

func TestTusQuotaReservationsAtCreateAndRelease(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MEDIA_MAX_UPLOAD_MB": "1024",
		"MEDIA_MAX_TOTAL_GB":  "1",
	})
	megabyte := int64(1024 * 1024)
	first := e.uploadTokenFor("user:quota", 1024*megabyte, "public", "")
	second := e.uploadTokenFor("user:quota", 1024*megabyte, "public", "")
	third := e.uploadTokenFor("user:quota", 1024*megabyte, "public", "")

	response, firstLocation := e.tusCreate(t, first, int(700*megabyte), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("first reservation = %d", response.StatusCode)
	}
	response, payload, _ := e.tusCreateDetailed(t, second, int(400*megabyte), nil)
	if response.StatusCode != http.StatusInsufficientStorage ||
		decode(t, payload)["error"] != "storage_quota_exceeded" {
		t.Fatalf("overlapping reservation = %d %s", response.StatusCode, payload)
	}
	response, _ = e.tusCreate(t, third, int(300*megabyte), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("third reservation = %d", response.StatusCode)
	}
	response, _ = e.tusDelete(t, firstLocation, first)
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("release first = %d", response.StatusCode)
	}
	response, _ = e.tusCreate(t, second, int(400*megabyte), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("reservation after release = %d", response.StatusCode)
	}
}

func TestTusInFlightExpiryDefersCleanupAndCompletes(t *testing.T) {
	e := newEnv(t)
	token := e.uploadToken(1024*1024, "public", "")
	response, location := e.tusCreate(t, token, len(samplePDF), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", response.StatusCode)
	}
	id := strings.TrimPrefix(location, "/media/uploads/")
	infoPath := filepath.Join(e.cfg.TusDir, id+".info")
	writer, result := e.startSlowPatch(t, location, token, samplePDF, 10)
	defer func() { _ = writer.Close() }()
	waitForTusBytes(t, filepath.Join(e.cfg.TusDir, id), 10)

	if err := e.server.db.BackdateUploadSessionCreated(
		context.Background(), id, time.Now().Add(-2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	response, _ = e.tusHead(t, location, token)
	if response.StatusCode != http.StatusGone {
		t.Fatalf("in-flight HEAD = %d", response.StatusCode)
	}
	if _, err := os.Stat(infoPath); err != nil {
		t.Fatalf("in-flight expiry must not unlink files: %v", err)
	}

	completed := finishSlowPatch(t, writer, samplePDF, 10, result)
	if completed.err != nil || completed.response == nil {
		t.Fatalf("slow patch = %+v", completed)
	}
	if completed.response.StatusCode != http.StatusNoContent {
		t.Fatalf("slow patch status = %d %s", completed.response.StatusCode, completed.body)
	}
	session := e.sessionForToken(t, token)
	if session == nil || session.State != store.UploadCompleted {
		t.Fatalf("admitted-before-expiry session = %+v", session)
	}
	response, _ = e.tusHead(t, location, token)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("post-completion HEAD = %d", response.StatusCode)
	}
}

func TestTusStreamSlotRejectsPatchAndCreationBeforeInsert(t *testing.T) {
	e := newEnv(t)
	holder := e.uploadTokenFor("user:stream", 1024*1024, "public", "")
	other := e.uploadTokenFor("user:stream", 1024*1024, "public", "")
	response, holderLocation := e.tusCreate(t, holder, len(samplePDF), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("holder create = %d", response.StatusCode)
	}
	response, otherLocation := e.tusCreate(t, other, len(samplePDF), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("other create = %d", response.StatusCode)
	}
	e.patchSettings(t, `{"upload_stream_concurrency":1}`)
	writer, result := e.startSlowPatch(t, holderLocation, holder, samplePDF, 10)
	defer func() { _ = writer.Close() }()
	holderID := strings.TrimPrefix(holderLocation, "/media/uploads/")
	waitForTusBytes(t, filepath.Join(e.cfg.TusDir, holderID), 10)

	before := e.counterValue(t, "overloaded")
	response, payload := e.tusPatch(t, otherLocation, other, 0, samplePDF)
	if response.StatusCode != http.StatusServiceUnavailable ||
		decode(t, payload)["error"] != "upload_capacity_exhausted" {
		t.Fatalf("slot rejection = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Retry-After") != "1" {
		t.Fatalf("slot Retry-After = %q", response.Header.Get("Retry-After"))
	}
	if response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("slot Cache-Control = %q", response.Header.Get("Cache-Control"))
	}

	createToken := e.uploadTokenFor("user:stream", 1024*1024, "public", "")
	response, payload = e.tusCreateWithBody(t, createToken, len(samplePDF), nil, samplePDF)
	if response.StatusCode != http.StatusServiceUnavailable ||
		decode(t, payload)["error"] != "upload_capacity_exhausted" {
		t.Fatalf("creation slot rejection = %d %s", response.StatusCode, payload)
	}
	if session := e.sessionForToken(t, createToken); session != nil {
		t.Fatalf("slot rejection inserted a session: %+v", session)
	}
	if after := e.counterValue(t, "overloaded"); after != before+2 {
		t.Fatalf("overloaded delta = %d", after-before)
	}

	completed := finishSlowPatch(t, writer, samplePDF, 10, result)
	if completed.err != nil || completed.response == nil ||
		completed.response.StatusCode != http.StatusNoContent {
		t.Fatalf("holder patch = %+v", completed)
	}
}

func TestTusFailedCreateMarksSessionFailedAndBurnsJTI(t *testing.T) {
	e := newEnv(t)
	tusDir := e.cfg.TusDir
	backup := tusDir + ".backup"
	if err := os.Rename(tusDir, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tusDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	restored := false
	defer func() {
		if restored {
			return
		}
		_ = os.Remove(tusDir)
		_ = os.Rename(backup, tusDir)
	}()

	token := e.uploadToken(1024*1024, "public", "")
	response, _ := e.tusCreate(t, token, 4, nil)
	if response.StatusCode < 500 {
		t.Fatalf("failed create status = %d", response.StatusCode)
	}
	if err := os.Remove(tusDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, tusDir); err != nil {
		t.Fatal(err)
	}
	restored = true
	session := e.sessionForToken(t, token)
	if session == nil || session.State != store.UploadFailed {
		t.Fatalf("failed-create session = %+v", session)
	}
	response, payload, _ := e.tusCreateDetailed(t, token, 4, nil)
	if response.StatusCode != http.StatusForbidden ||
		decode(t, payload)["error"] != "upload_grant_reused" {
		t.Fatalf("failed-create retry = %d %s", response.StatusCode, payload)
	}

	replacement := e.uploadToken(1024*1024, "public", "")
	response, _ = e.tusCreate(t, replacement, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("replacement create = %d", response.StatusCode)
	}
}

func TestInternalServiceProfileLimitAndFailureRelease(t *testing.T) {
	e := newEnv(t)
	e.patchSettings(t, `{"upload_service_sessions":1}`)
	held, err := e.server.db.AdmitUploadSession(context.Background(), store.UploadAdmissionRequest{
		UploadID: "service-held", GrantJTI: nil, Principal: "service:management",
		DeclaredBytes: 0, MaxPrincipalSessions: 4, MaxTotalSessions: 128,
		Expiration: time.Hour, Now: time.Now(),
	})
	if err != nil || held == nil {
		t.Fatalf("hold service session: %v", err)
	}

	before := e.counterValue(t, "rateLimited")
	response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if response.StatusCode != http.StatusTooManyRequests ||
		decode(t, payload)["error"] != "too_many_active_uploads" {
		t.Fatalf("service cap = %d %s", response.StatusCode, payload)
	}
	if response.Header.Get("Retry-After") != "1" {
		t.Fatalf("service Retry-After = %q", response.Header.Get("Retry-After"))
	}
	if after := e.counterValue(t, "rateLimited"); after != before+1 {
		t.Fatalf("rateLimited delta = %d", after-before)
	}
	if _, err := e.server.db.TransitionActiveUploadSession(
		context.Background(), held.UploadID, store.UploadCompleted, time.Now(),
	); err != nil {
		t.Fatal(err)
	}

	response, payload = e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("service after release = %d %s", response.StatusCode, payload)
	}

	// A failed internal upload must immediately free the single service slot.
	oversized := make([]byte, 1024*1024+1)
	response, _ = e.upload(t, oversized, "application/octet-stream", "big.bin", "public", "")
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized internal = %d", response.StatusCode)
	}
	response, payload = e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("internal after failure = %d %s", response.StatusCode, payload)
	}
	active, err := e.server.db.ListActiveUploadSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range active {
		if session.Principal == "service:management" {
			t.Fatalf("leaked active service session: %+v", session)
		}
	}
}

func TestInternalUploadGlobalCapUsesCentralOverloadedCounter(t *testing.T) {
	e := newEnv(t)
	e.patchSettings(t, `{"upload_sessions_total":1,"upload_sessions_per_subject":10}`)
	token := e.uploadTokenFor("user:held", 1024*1024, "public", "")
	response, _ := e.tusCreate(t, token, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("holder create = %d", response.StatusCode)
	}

	before := e.counterValue(t, "overloaded")
	response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if response.StatusCode != http.StatusServiceUnavailable ||
		decode(t, payload)["error"] != "upload_capacity_exhausted" {
		t.Fatalf("global internal cap = %d %s", response.StatusCode, payload)
	}
	retry, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err != nil || retry < 1 || retry > 300 {
		t.Fatalf("internal Retry-After = %q", response.Header.Get("Retry-After"))
	}
	if after := e.counterValue(t, "overloaded"); after != before+1 {
		t.Fatalf("overloaded delta = %d", after-before)
	}
}

func TestStartupReconciliationFailsServiceAndStaleTusSessions(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	service, err := e.server.db.AdmitUploadSession(context.Background(), store.UploadAdmissionRequest{
		UploadID: "startup-service", GrantJTI: nil, Principal: "service:management",
		DeclaredBytes: 0, MaxPrincipalSessions: 4, MaxTotalSessions: 128,
		Expiration: time.Hour, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	tusSession, err := e.server.db.AdmitUploadSession(context.Background(), store.UploadAdmissionRequest{
		UploadID: "startup-tus", GrantJTI: testStringPointer("startup-jti"),
		Principal: "user:startup", DeclaredBytes: 4,
		MaxPrincipalSessions: 3, MaxTotalSessions: 128,
		Expiration: time.Hour, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.server.db.BackdateUploadSessionCreated(
		context.Background(), tusSession.UploadID, now.Add(-2*time.Minute),
	); err != nil {
		t.Fatal(err)
	}
	if err := e.server.tus.ReconcileStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	service, _ = e.server.db.GetUploadSession(context.Background(), service.UploadID)
	tusSession, _ = e.server.db.GetUploadSession(context.Background(), tusSession.UploadID)
	if service == nil || service.State != store.UploadFailed {
		t.Fatalf("service reconciliation = %+v", service)
	}
	if tusSession == nil || tusSession.State != store.UploadFailed {
		t.Fatalf("tus reconciliation = %+v", tusSession)
	}
}

func TestTusSweepSkipsInFlightUploadsAndCleansExpired(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	token := e.uploadToken(1024*1024, "public", "")
	response, location := e.tusCreate(t, token, len(samplePDF), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", response.StatusCode)
	}
	id := strings.TrimPrefix(location, "/media/uploads/")
	infoPath := filepath.Join(e.cfg.TusDir, id+".info")
	binaryPath := filepath.Join(e.cfg.TusDir, id)
	writer, result := e.startSlowPatch(t, location, token, samplePDF, 10)
	defer func() { _ = writer.Close() }()
	waitForTusBytes(t, binaryPath, 10)
	if err := e.server.db.BackdateUploadSessionCreated(
		ctx, id, time.Now().Add(-2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}

	removed, err := e.server.tus.SweepUploads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("in-flight sweep removed %d", removed)
	}
	session := e.sessionForToken(t, token)
	if session == nil || session.State != store.UploadActive {
		t.Fatalf("in-flight session = %+v", session)
	}
	if _, err := os.Stat(infoPath); err != nil {
		t.Fatalf("in-flight metadata removed: %v", err)
	}

	completed := finishSlowPatch(t, writer, samplePDF, 10, result)
	if completed.err != nil || completed.response == nil ||
		completed.response.StatusCode != http.StatusNoContent {
		t.Fatalf("slow patch = %+v", completed)
	}
	if err := os.WriteFile(binaryPath, []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}
	removed, err = e.server.tus.SweepUploads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed == 0 {
		t.Fatal("terminal sweep removed nothing")
	}
	for _, path := range []string{infoPath, binaryPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("terminal file %s remains: %v", path, err)
		}
	}

	expiredToken := e.uploadToken(1024*1024, "public", "")
	response, expiredLocation := e.tusCreate(t, expiredToken, 4, nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("expired create = %d", response.StatusCode)
	}
	expiredID := strings.TrimPrefix(expiredLocation, "/media/uploads/")
	if err := e.server.db.BackdateUploadSessionCreated(
		ctx, expiredID, time.Now().Add(-2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	removed, err = e.server.tus.SweepUploads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if removed == 0 {
		t.Fatal("expired sweep removed nothing")
	}
	expired := e.sessionForToken(t, expiredToken)
	if expired == nil || expired.State != store.UploadExpired {
		t.Fatalf("expired session = %+v", expired)
	}
	for _, path := range []string{
		filepath.Join(e.cfg.TusDir, expiredID+".info"),
		filepath.Join(e.cfg.TusDir, expiredID),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expired file %s remains: %v", path, err)
		}
	}
}

func TestTusSweepRemovesOrphanFilesPastExpiry(t *testing.T) {
	e := newEnv(t)
	e.server.StopMaintenance()
	ctx := context.Background()
	old := time.Now().Add(-2 * time.Hour)
	current := time.Now()
	writeOrphan := func(name, content string, modTime time.Time) string {
		t.Helper()
		path := filepath.Join(e.cfg.TusDir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldInfo := writeOrphan("orphan-old.info", "{}", old)
	oldBinary := writeOrphan("orphan-old", "bytes", old)
	infoOnly := writeOrphan("orphan-info.info", "{}", old)
	freshInfo := writeOrphan("orphan-fresh.info", "{}", current)
	freshBinary := writeOrphan("orphan-fresh", "bytes", current)

	removed, err := e.server.tus.SweepUploads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{oldInfo, oldBinary, infoOnly} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expired orphan %s remains after sweep (removed=%d): %v", path, removed, err)
		}
	}
	if removed != 2 {
		t.Fatalf("orphan sweep removed %d, want 2", removed)
	}
	for _, path := range []string{freshInfo, freshBinary} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("fresh orphan %s removed: %v", path, err)
		}
	}
}

func TestTusConcurrentPatchInterruptsAndResumes(t *testing.T) {
	e := newEnv(t)
	token := e.uploadToken(1024*1024, "public", "")
	response, location := e.tusCreate(t, token, len(samplePDF), nil)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", response.StatusCode)
	}
	id := strings.TrimPrefix(location, "/media/uploads/")
	writer, result := e.startSlowPatch(t, location, token, samplePDF, 10)
	defer func() { _ = writer.Close() }()
	waitForTusBytes(t, filepath.Join(e.cfg.TusDir, id), 10)

	response, payload := e.tusPatch(t, location, token, 0, samplePDF)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("competing patch = %d %s", response.StatusCode, payload)
	}
	interrupted := <-result
	if interrupted.err != nil || interrupted.response == nil {
		t.Fatalf("interrupted patch = %+v", interrupted)
	}
	if interrupted.response.StatusCode != http.StatusBadRequest {
		t.Fatalf("interrupted status = %d %s",
			interrupted.response.StatusCode, interrupted.body)
	}
	if !strings.Contains(string(interrupted.body), "ERR_UPLOAD_INTERRUPTED") {
		t.Fatalf("interrupted body = %s", interrupted.body)
	}
	response, _ = e.tusHead(t, location, token)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("HEAD after interruption = %d", response.StatusCode)
	}
	offset, err := strconv.Atoi(response.Header.Get("Upload-Offset"))
	if err != nil {
		t.Fatalf("offset = %q", response.Header.Get("Upload-Offset"))
	}
	response, payload = e.tusPatch(t, location, token, offset, samplePDF[offset:])
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("resume patch = %d %s", response.StatusCode, payload)
	}
	session := e.sessionForToken(t, token)
	if session == nil || session.State != store.UploadCompleted {
		t.Fatalf("session after interruption = %+v", session)
	}
}

func TestTusCreationWithUploadMidBodyFailureStaysResumable(t *testing.T) {
	e := newEnv(t)
	token := e.uploadToken(1024*1024, "public", "")
	address := strings.TrimPrefix(e.http.URL, "http://")
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	partial := samplePDF[:len(samplePDF)/2]
	metadata := metadataHeader(map[string]string{"filename": "tus.pdf", "visibility": "public"})
	request := "POST /media/uploads HTTP/1.1\r\n" +
		"Host: " + address + "\r\n" +
		"Tus-Resumable: 1.0.0\r\n" +
		"Upload-Length: " + strconv.Itoa(len(samplePDF)) + "\r\n" +
		"Upload-Metadata: " + metadata + "\r\n" +
		"Content-Type: application/offset+octet-stream\r\n" +
		"Authorization: Upload " + token + "\r\n" +
		"Content-Length: " + strconv.Itoa(len(samplePDF)) + "\r\n" +
		"Connection: close\r\n\r\n"
	if _, err := connection.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Write(partial); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()

	var session *store.UploadSession
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		session = e.sessionForToken(t, token)
		if session != nil && session.State == store.UploadActive {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if session == nil || session.State != store.UploadActive {
		t.Fatalf("session after mid-body failure = %+v", session)
	}
	location := "/media/uploads/" + session.UploadID
	response, _ := e.tusHead(t, location, token)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("resumable HEAD = %d", response.StatusCode)
	}
	offset, err := strconv.Atoi(response.Header.Get("Upload-Offset"))
	if err != nil {
		t.Fatalf("offset = %q", response.Header.Get("Upload-Offset"))
	}
	response, payload := e.tusPatch(t, location, token, offset, samplePDF[offset:])
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("resume patch = %d %s", response.StatusCode, payload)
	}
	session = e.sessionForToken(t, token)
	if session == nil || session.State != store.UploadCompleted ||
		session.BytesReceived != int64(len(samplePDF)) {
		t.Fatalf("resumed session = %+v", session)
	}
}

func TestInternalUploadStreamsWithoutContentLength(t *testing.T) {
	e := newEnv(t)
	content := []byte("chunked internal upload without a length header\n")
	reader, writer := io.Pipe()
	request, err := http.NewRequest(http.MethodPost, e.http.URL+"/media/api/v1/media", reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+apiToken)
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Set("X-Filename-B64", base64.RawURLEncoding.EncodeToString([]byte("note.txt")))
	request.Header.Set("X-Visibility", "public")
	done := make(chan struct{})
	go func() {
		_, _ = writer.Write(content)
		_ = writer.Close()
		close(done)
	}()
	response, err := e.http.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	payload, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	<-done
	if readErr != nil {
		t.Fatal(readErr)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("chunked upload = %d %s", response.StatusCode, payload)
	}
	media := decode(t, payload)
	if media["size"].(float64) != float64(len(content)) {
		t.Fatalf("size = %v", media["size"])
	}
}

func TestInternalUploadDisconnectReleasesServiceSession(t *testing.T) {
	e := newEnv(t)
	address := strings.TrimPrefix(e.http.URL, "http://")
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	request := "POST /media/api/v1/media HTTP/1.1\r\n" +
		"Host: " + address + "\r\n" +
		"Authorization: Bearer " + apiToken + "\r\n" +
		"Content-Type: application/pdf\r\n" +
		"X-Filename-B64: " + base64.RawURLEncoding.EncodeToString([]byte("doc.pdf")) + "\r\n" +
		"X-Visibility: public\r\n" +
		"Content-Length: 1000000\r\n" +
		"Connection: close\r\n\r\n"
	if _, err := connection.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Write(samplePDF[:32]); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		active, err := e.server.db.ListActiveUploadSessions(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		blocked := false
		for _, session := range active {
			if session.Principal == "service:management" {
				blocked = true
			}
		}
		if !blocked {
			response, payload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
			if response.StatusCode != http.StatusOK {
				t.Fatalf("upload after disconnect = %d %s", response.StatusCode, payload)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("service session leaked after client disconnect")
}

func TestInternalUploadPacingThrottlesWithoutCorruption(t *testing.T) {
	e := newEnvWith(t, map[string]string{
		"MEDIA_MAX_UPLOAD_MB":                  "2",
		"MEDIA_UPLOAD_SERVICE_RATE_MB_PER_MIN": "1",
		"MEDIA_UPLOAD_SERVICE_RATE_BURST_MB":   "1",
	})
	content := bytes.Repeat([]byte("a"), 1024*1024+32*1024)
	started := time.Now()
	response, payload := e.upload(t, content, "text/plain", "paced.txt", "public", "")
	elapsed := time.Since(started)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("paced upload = %d %s", response.StatusCode, payload)
	}
	if elapsed < time.Second {
		t.Fatalf("paced upload completed in %s", elapsed)
	}
	media := decode(t, payload)
	if media["size"].(float64) != float64(len(content)) {
		t.Fatalf("paced size = %v", media["size"])
	}
}
