package uploads

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

func apiErrorFrom(err error) *apierr.Error {
	var target *apierr.Error
	if errors.As(err, &target) {
		return target
	}
	return nil
}

func stateErrorFrom(err error) *stateError {
	var target *stateError
	if errors.As(err, &target) {
		return target
	}
	return nil
}

func decodeUploadTestBody(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode %q: %v", recorder.Body.Bytes(), err)
	}
	return payload
}

func TestUploadRouteMethodAndPathContract(t *testing.T) {
	service := &Service{cfg: config.Config{APIToken: "token"}}
	handler := service.Handler()
	id := strings.Repeat("a", 32)
	tests := []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantError  string
		wantAllow  string
	}{
		{"root options", http.MethodOptions, "/media/uploads", http.StatusMethodNotAllowed, "method_not_allowed", http.MethodPost},
		{"root patch", http.MethodPatch, "/media/uploads", http.StatusMethodNotAllowed, "method_not_allowed", http.MethodPost},
		{"root get", http.MethodGet, "/media/uploads", http.StatusMethodNotAllowed, "method_not_allowed", http.MethodPost},
		{"resource patch", http.MethodPatch, "/media/uploads/" + id, http.StatusMethodNotAllowed, "method_not_allowed", "GET, HEAD, DELETE"},
		{"resource invalid id", http.MethodGet, "/media/uploads/not-an-id", http.StatusNotFound, "upload_not_found", ""},
		{"complete get", http.MethodGet, "/media/uploads/" + id + "/complete", http.StatusMethodNotAllowed, "method_not_allowed", http.MethodPost},
		{"chunk post", http.MethodPost, "/media/uploads/" + id + "/chunks/0", http.StatusMethodNotAllowed, "method_not_allowed", http.MethodPut},
		{"chunk non-canonical offset", http.MethodPut, "/media/uploads/" + id + "/chunks/01", http.StatusBadRequest, "validation_error", ""},
		{"chunk negative offset", http.MethodPut, "/media/uploads/" + id + "/chunks/-1", http.StatusBadRequest, "validation_error", ""},
		{"unknown form", http.MethodPost, "/media/uploads/" + id + "/other", http.StatusMethodNotAllowed, "method_not_allowed", "GET, HEAD, POST, PUT, DELETE"},
		{"unauthenticated create", http.MethodPost, "/media/uploads", http.StatusUnauthorized, "capability_invalid", ""},
		{"unauthenticated status", http.MethodGet, "/media/uploads/" + id, http.StatusUnauthorized, "capability_invalid", ""},
		{"unauthorized complete", http.MethodPost, "/media/uploads/" + id + "/complete", http.StatusUnauthorized, "capability_invalid", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, tc.path, nil)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", recorder.Code, tc.wantStatus, recorder.Body.Bytes())
			}
			if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q", got)
			}
			if tc.wantAllow != "" && recorder.Header().Get("Allow") != tc.wantAllow {
				t.Fatalf("Allow = %q, want %q", recorder.Header().Get("Allow"), tc.wantAllow)
			}
			if payload := decodeUploadTestBody(t, recorder); payload["error"] != tc.wantError {
				t.Fatalf("error = %v, want %q", payload["error"], tc.wantError)
			}
		})
	}
}

func TestUploadWrongBearerRejected(t *testing.T) {
	service := &Service{cfg: config.Config{APIToken: "token"}}
	request := httptest.NewRequest(http.MethodPost, "/media/uploads", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer wrong")
	recorder := httptest.NewRecorder()
	service.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d body=%s", recorder.Code, recorder.Body.Bytes())
	}
	if payload := decodeUploadTestBody(t, recorder); payload["error"] != "capability_invalid" {
		t.Fatalf("body = %s", recorder.Body.Bytes())
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
}

func TestUploadIdentityAndFilenameNormalization(t *testing.T) {
	id, err := newUploadID()
	if err != nil || len(id) != 32 || !uploadIDPattern.MatchString(id) {
		t.Fatalf("upload id = %q err=%v", id, err)
	}
	other, err := newUploadID()
	if err != nil || other == id {
		t.Fatalf("second upload id = %q err=%v", other, err)
	}
	token, err := randomToken()
	if err != nil || len(token) != 32 || !uploadIDPattern.MatchString(token) {
		t.Fatalf("token = %q err=%v", token, err)
	}

	for _, invalid := range []string{"", "   ", "a/b.pdf", `a\b.pdf`, "\x00\n", strings.Repeat("a", 256)} {
		if _, err := normalizeFilename(invalid); err == nil {
			t.Fatalf("normalizeFilename(%q) accepted", invalid)
		}
	}
	valid, err := normalizeFilename("  \tdoc.pdf  ")
	if err != nil || valid != "doc.pdf" {
		t.Fatalf("trimmed = %q err=%v", valid, err)
	}
	nonLatin, err := normalizeFilename("测试文档.pdf")
	if err != nil || nonLatin != "测试文档.pdf" {
		t.Fatalf("non-Latin = %q err=%v", nonLatin, err)
	}
}

func TestUploadStateAndErrorMapping(t *testing.T) {
	if got := effectiveState(&store.UploadSession{State: store.UploadActive, Lapsed: true}); got != "expired" {
		t.Fatalf("lapsed effective state = %q", got)
	}
	if got := effectiveState(&store.UploadSession{State: store.UploadCompleted}); got != "completed" {
		t.Fatalf("completed effective state = %q", got)
	}

	writable := []*store.UploadSession{
		{State: store.UploadActive},
	}
	for _, session := range writable {
		if err := checkWritableState(session); err != nil {
			t.Fatalf("writable error = %v", err)
		}
	}
	if err := checkWritableState(&store.UploadSession{State: store.UploadActive, Lapsed: true}); err == nil {
		t.Fatal("lapsed active accepted")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Message != "upload_expired" {
		t.Fatalf("lapsed error = %v", err)
	}
	if err := checkWritableState(&store.UploadSession{State: store.UploadFinishing}); err == nil {
		t.Fatal("finishing accepted")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Message != "upload_finishing" {
		t.Fatalf("finishing error = %v", err)
	}
	for _, state := range []store.UploadState{store.UploadCompleted, store.UploadFailed, store.UploadAborted, store.UploadExpired} {
		err := checkWritableState(&store.UploadSession{State: state})
		stateErr := stateErrorFrom(err)
		if stateErr == nil || stateErr.message != "upload_terminal" || stateErr.state != string(state) {
			t.Fatalf("terminal %s error = %v", state, err)
		}
	}

	service := &Service{}
	if err := service.mapStoreError(context.Background(), &store.ActiveUploadLimitError{Scope: "principal", RetryAfterSeconds: 3}); err == nil {
		t.Fatal("principal limit not mapped")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Status != 429 || apiErr.Message != "rate_limited" || apiErr.RetryAfter != 3 {
		t.Fatalf("principal limit = %v", err)
	}
	if err := service.mapStoreError(context.Background(), &store.ActiveUploadLimitError{Scope: "global", RetryAfterSeconds: 9}); err == nil {
		t.Fatal("global limit not mapped")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Status != 503 || apiErr.Message != "storage_unavailable" || apiErr.RetryAfter != 9 {
		t.Fatalf("global limit = %v", err)
	}
	if err := service.mapStoreError(context.Background(), store.ErrCapabilityTTLTooShort); err == nil {
		t.Fatal("ttl not mapped")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Status != 401 || apiErr.Message != "capability_ttl_too_short" {
		t.Fatalf("ttl = %v", err)
	}
	if err := service.mapStoreError(context.Background(), store.ErrUploadLeaseLost); err == nil {
		t.Fatal("lease lost not mapped")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Status != 503 || apiErr.Message != "lock_busy" || apiErr.RetryAfter != 1 {
		t.Fatalf("lease lost = %v", err)
	}
	if err := service.mapStoreError(context.Background(), store.ErrStorageQuotaExceeded); err == nil {
		t.Fatal("quota not mapped")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Status != 507 || apiErr.Message != "storage_full" {
		t.Fatalf("quota = %v", err)
	}
	if err := mapAuthError(authcap.ErrExpired); err == nil {
		t.Fatal("expired auth not mapped")
	} else if apiErr := apiErrorFrom(err); apiErr == nil || apiErr.Status != 401 || apiErr.Message != "capability_expired" {
		t.Fatalf("expired auth = %v", err)
	}
}

func TestUploadBindingMatches(t *testing.T) {
	service := &Service{}
	session := &store.UploadSession{
		Principal: "user:one", CapabilityIssuer: "issuer", CapabilitySubject: "user:one",
		IdempotencyKey: "jti",
	}
	if !service.bindingMatches(session, &authInfo{
		Principal: "user:one", Issuer: "issuer", Subject: "user:one", IdempotencyKey: "jti",
	}) {
		t.Fatal("capability binding should match")
	}
	if service.bindingMatches(session, &authInfo{
		Principal: "user:one", Issuer: "issuer", Subject: "user:one", IdempotencyKey: "other",
	}) {
		t.Fatal("different JTI matched")
	}
	serviceSession := &store.UploadSession{
		Principal: ServicePrincipal, CapabilityIssuer: "service", CapabilitySubject: ServicePrincipal,
		IdempotencyKey: "key",
	}
	if !service.bindingMatches(serviceSession, &authInfo{
		Principal: ServicePrincipal, Issuer: "service", Subject: ServicePrincipal, IsService: true,
	}) {
		t.Fatal("service binding should match")
	}
	if service.bindingMatches(session, nil) {
		t.Fatal("nil auth matched")
	}
}
