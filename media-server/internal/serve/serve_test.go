package serve

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSample(t *testing.T, content string) (baseDir, relative string) {
	t.Helper()
	baseDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(baseDir, "originals", "aa"), 0o755); err != nil {
		t.Fatal(err)
	}
	relative = filepath.Join("originals", "aa", "sample.txt")
	if err := os.WriteFile(filepath.Join(baseDir, relative), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return baseDir, relative
}

func TestServesWithCachingHeaders(t *testing.T) {
	baseDir, relative := writeSample(t, "hello media")
	request := httptest.NewRequest(http.MethodGet, "/media/public/x/original.txt", nil)
	recorder := httptest.NewRecorder()
	ServeStoredFile(recorder, request, baseDir, relative, Options{})
	response := recorder.Result()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if got := response.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("cache-control = %q", got)
	}
	if response.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff")
	}
	if response.Header.Get("Cross-Origin-Resource-Policy") != "same-site" {
		t.Fatal("missing cross-origin-resource-policy")
	}
	if response.Header.Get("ETag") == "" {
		t.Fatal("missing ETag")
	}
	if got := response.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("content-type = %q", got)
	}
}

func TestRangeAndConditional(t *testing.T) {
	baseDir, relative := writeSample(t, "0123456789")
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Range", "bytes=0-3")
	recorder := httptest.NewRecorder()
	ServeStoredFile(recorder, request, baseDir, relative, Options{})
	response := recorder.Result()
	if response.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if recorder.Body.String() != "0123" {
		t.Fatalf("body = %q", recorder.Body.String())
	}

	first := httptest.NewRecorder()
	ServeStoredFile(first, httptest.NewRequest(http.MethodGet, "/", nil), baseDir, relative, Options{})
	etag := first.Result().Header.Get("ETag")
	conditional := httptest.NewRequest(http.MethodGet, "/", nil)
	conditional.Header.Set("If-None-Match", etag)
	second := httptest.NewRecorder()
	ServeStoredFile(second, conditional, baseDir, relative, Options{})
	if second.Result().StatusCode != http.StatusNotModified {
		t.Fatalf("conditional status = %d", second.Result().StatusCode)
	}

	// Browsers resume video with If-Range carrying the ETag we advertised.
	// ServeContent only matches a strong validator, so the ETag must not be
	// weak or the range is ignored and the whole file is sent again.
	if strings.HasPrefix(etag, "W/") {
		t.Fatalf("ETag must be strong for If-Range: %q", etag)
	}
	resume := httptest.NewRequest(http.MethodGet, "/", nil)
	resume.Header.Set("Range", "bytes=4-6")
	resume.Header.Set("If-Range", etag)
	third := httptest.NewRecorder()
	ServeStoredFile(third, resume, baseDir, relative, Options{})
	if third.Result().StatusCode != http.StatusPartialContent {
		t.Fatalf("if-range status = %d", third.Result().StatusCode)
	}
	if third.Body.String() != "456" {
		t.Fatalf("if-range body = %q", third.Body.String())
	}
}

func TestPrivateAndDownloadHeaders(t *testing.T) {
	baseDir, relative := writeSample(t, "pdf-ish")
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	recorder := httptest.NewRecorder()
	ServeStoredFile(recorder, request, baseDir, relative, Options{
		Private:      true,
		DownloadName: "résumé final.txt",
		Sandbox:      true,
	})
	header := recorder.Result().Header
	if header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("cache-control = %q", header.Get("Cache-Control"))
	}
	if header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("missing referrer policy")
	}
	if got := header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment; filename=\"") {
		t.Fatalf("content-disposition = %q", got)
	}
	if got := header.Get("Content-Disposition"); !strings.Contains(got, "filename*=UTF-8''r%C3%A9sum%C3%A9%20final.txt") {
		t.Fatalf("encoded filename = %q", got)
	}
	if header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatal("missing sandbox CSP")
	}
}

func TestRejectsMissingAndTraversal(t *testing.T) {
	baseDir := t.TempDir()
	recorder := httptest.NewRecorder()
	ServeStoredFile(recorder, httptest.NewRequest(http.MethodGet, "/", nil), baseDir, "missing.txt", Options{})
	if recorder.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("missing status = %d", recorder.Result().StatusCode)
	}
	outside := filepath.Join(baseDir, "..", "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(outside) }()
	recorder = httptest.NewRecorder()
	ServeStoredFile(recorder, httptest.NewRequest(http.MethodGet, "/", nil), baseDir, "../outside.txt", Options{})
	if recorder.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("traversal status = %d", recorder.Result().StatusCode)
	}
}
