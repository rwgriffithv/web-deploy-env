package httpapi

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

func TestParseAllowedKinds(t *testing.T) {
	tests := []struct {
		name    string
		values  []string
		want    []store.MediaKind
		wantErr bool
	}{
		{name: "absent", values: nil, want: nil},
		{name: "single", values: []string{"image"}, want: []store.MediaKind{store.KindImage}},
		{name: "combined with OWS", values: []string{"image, video,\tdocument"},
			want: []store.MediaKind{store.KindImage, store.KindVideo, store.KindDocument}},
		{name: "surrounding SP HTAB", values: []string{"\t image \t, audio "},
			want: []store.MediaKind{store.KindImage, store.KindAudio}},
		{name: "duplicates dedupe preserving order", values: []string{"video,image,video,audio,image"},
			want: []store.MediaKind{store.KindVideo, store.KindImage, store.KindAudio}},
		{name: "all four", values: []string{"image,video,audio,document"},
			want: []store.MediaKind{store.KindImage, store.KindVideo, store.KindAudio, store.KindDocument}},
		{name: "empty value", values: []string{""}, wantErr: true},
		{name: "whitespace only", values: []string{" \t "}, wantErr: true},
		{name: "only commas", values: []string{",,,"}, wantErr: true},
		{name: "leading comma", values: []string{",image"}, wantErr: true},
		{name: "trailing comma", values: []string{"image,"}, wantErr: true},
		{name: "repeated comma", values: []string{"image,,video"}, wantErr: true},
		{name: "uppercase", values: []string{"IMAGE"}, wantErr: true},
		{name: "mixed case", values: []string{"Image"}, wantErr: true},
		{name: "unknown kind", values: []string{"image,text"}, wantErr: true},
		{name: "internal space", values: []string{"image video"}, wantErr: true},
		{name: "vertical tab", values: []string{"image\vaudio"}, wantErr: true},
		{name: "newline", values: []string{"image\nvideo"}, wantErr: true},
		{name: "multiple header values", values: []string{"image", "video"}, wantErr: true},
		{name: "duplicate header values", values: []string{"image", "image"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			for _, value := range tc.values {
				header.Add("X-Allowed-Kinds", value)
			}
			got, err := parseAllowedKinds(header)
			if tc.wantErr {
				if err == nil || err.Error() != "invalid_allowed_kinds" {
					t.Fatalf("err = %v, want invalid_allowed_kinds", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("kinds = %v, want %v", got, tc.want)
			}
		})
	}
}

type countingBody struct {
	reads int
	data  []byte
	index int
}

func (b *countingBody) Read(p []byte) (int, error) {
	b.reads++
	if b.index >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.index:])
	b.index += n
	return n, nil
}

func uploadSessionCount(t *testing.T, dbPath string) int {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	var count int
	if err := raw.QueryRow("SELECT COUNT(*) FROM upload_sessions").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestUploadMediaInvalidAllowedKindsHasNoSideEffects(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	releases := []func(){}
	for {
		release, ok := e.server.guard.TryAcquireStream()
		if !ok {
			break
		}
		releases = append(releases, release)
	}
	if len(releases) == 0 {
		t.Fatal("no upload stream slots acquired")
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	beforeRows := uploadSessionCount(t, e.cfg.DBPath)
	tmpDir := e.server.storage.TmpDir()
	beforeTmp, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		values []string
	}{
		{name: "empty value", values: []string{""}},
		{name: "repeated comma", values: []string{"image,,video"}},
		{name: "uppercase", values: []string{"IMAGE"}},
		{name: "multiple header values", values: []string{"image", "video"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingBody{data: samplePDF}
			request := httptest.NewRequest(http.MethodPost, "/media/api/v1/media", nil)
			request.Body = io.NopCloser(body)
			request.ContentLength = int64(len(samplePDF))
			request.Header.Set("Authorization", "Bearer "+apiToken)
			request.Header.Set("X-Filename-B64", base64.RawURLEncoding.EncodeToString([]byte("doc.pdf")))
			request.Header.Set("X-Visibility", "public")
			for _, value := range tc.values {
				request.Header.Add("X-Allowed-Kinds", value)
			}
			recorder := httptest.NewRecorder()
			e.server.mgmt(e.server.uploadMedia).ServeHTTP(recorder, request)

			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.Bytes())
			}
			var payload map[string]string
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode %q: %v", recorder.Body.Bytes(), err)
			}
			if payload["error"] != "invalid_allowed_kinds" {
				t.Fatalf("error = %q", payload["error"])
			}
			if body.reads != 0 {
				t.Fatalf("request body read %d times before validation", body.reads)
			}
			if afterRows := uploadSessionCount(t, e.cfg.DBPath); afterRows != beforeRows {
				t.Fatalf("upload session rows = %d, want %d", afterRows, beforeRows)
			}
			afterTmp, err := os.ReadDir(tmpDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(afterTmp) != len(beforeTmp) {
				t.Fatalf("temp entries = %v, want %v", afterTmp, beforeTmp)
			}
			if _, err := e.server.db.ListActiveUploadSessions(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUploadAllowedKindsEarlyRejectAndRestrictIngest(t *testing.T) {
	e := newEnv(t)

	response, payload := e.request(t, http.MethodPost, "/media/api/v1/media", map[string]string{
		"Authorization":   "Bearer " + apiToken,
		"X-Allowed-Kinds": "",
	}, samplePDF)
	if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "invalid_allowed_kinds" {
		t.Fatalf("empty header = %d %s", response.StatusCode, payload)
	}
	if rows := uploadSessionCount(t, e.cfg.DBPath); rows != 0 {
		t.Fatalf("upload session rows = %d, want 0", rows)
	}

	response, payload = e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "image")
	if response.StatusCode != http.StatusUnsupportedMediaType ||
		!strings.Contains(decode(t, payload)["error"].(string), "unsupported_media_kind: document") {
		t.Fatalf("restricted kind = %d %s", response.StatusCode, payload)
	}
	count, _, err := e.server.db.CountMedia(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("media count = %d, err = %v", count, err)
	}

	response, payload = e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "document, document")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("allowed document = %d %s", response.StatusCode, payload)
	}

	found := false
	err = filepath.WalkDir(e.server.storage.BaseDir(), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type().IsRegular() && strings.HasPrefix(path, filepath.Join(e.server.storage.BaseDir(), "originals")) {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o007 != 0 {
				t.Errorf("original %s mode = %o has world bits", path, info.Mode().Perm())
			}
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("uploaded original not found")
	}
}
