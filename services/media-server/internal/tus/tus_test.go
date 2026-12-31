package tus

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	tusdfilestore "github.com/tus/tusd/v2/pkg/filestore"
	tusdhandler "github.com/tus/tusd/v2/pkg/handler"

	_ "modernc.org/sqlite"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/authcap"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/uploadguard"
)

func testService(t *testing.T, dbPath, tusDir string) *Service {
	t.Helper()
	if err := os.MkdirAll(tusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := settings.New(context.Background(), db, nil, nil)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return &Service{
		cfg:      config.Config{TusDir: tusDir},
		db:       db,
		settings: policy,
		guard:    uploadguard.New(db, policy),
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func execRawSQL(t *testing.T, dbPath, query string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func TestValidateUploadMetadata(t *testing.T) {
	tests := []struct {
		name     string
		grant    authcap.UploadGrant
		metadata tusdhandler.MetaData
		wantErr  bool
	}{
		{
			name:     "matching visibility and kind",
			grant:    authcap.UploadGrant{Visibility: "private", Kind: "image"},
			metadata: tusdhandler.MetaData{"visibility": "private", "kind": "image"},
		},
		{
			name:     "missing visibility",
			grant:    authcap.UploadGrant{Visibility: "private", Kind: "image"},
			metadata: tusdhandler.MetaData{"kind": "image"},
			wantErr:  true,
		},
		{
			name:     "visibility mismatch",
			grant:    authcap.UploadGrant{Visibility: "private", Kind: "image"},
			metadata: tusdhandler.MetaData{"visibility": "public", "kind": "image"},
			wantErr:  true,
		},
		{
			name:     "missing claimed kind",
			grant:    authcap.UploadGrant{Visibility: "private", Kind: "image"},
			metadata: tusdhandler.MetaData{"visibility": "private"},
			wantErr:  true,
		},
		{
			name:     "claimed kind mismatch",
			grant:    authcap.UploadGrant{Visibility: "private", Kind: "image"},
			metadata: tusdhandler.MetaData{"visibility": "private", "kind": "audio"},
			wantErr:  true,
		},
		{
			name:     "unclaimed kind permits omission",
			grant:    authcap.UploadGrant{Visibility: "private"},
			metadata: tusdhandler.MetaData{"visibility": "private"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateUploadMetadata(&test.grant, test.metadata)
			if !test.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Status != 403 ||
				apiErr.Message != "upload_claim_mismatch" {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestRelativeLocationWriterStripsOrigin(t *testing.T) {
	tests := []struct {
		name     string
		location string
		want     string
	}{
		{
			name:     "absolute URL becomes request URI",
			location: "https://media.example/media/uploads/abc?x=1",
			want:     "/media/uploads/abc?x=1",
		},
		{
			name:     "relative URL is unchanged",
			location: "/media/uploads/def",
			want:     "/media/uploads/def",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := &relativeLocationWriter{ResponseWriter: recorder}
			writer.Header().Set("Location", test.location)
			writer.WriteHeader(http.StatusCreated)
			if got := recorder.Header().Get("Location"); got != test.want {
				t.Fatalf("Location = %q, want %q", got, test.want)
			}
		})
	}
}

func TestToTusError(t *testing.T) {
	converted := toTusError(apierr.NewRetryAfter(429, "too_many_active_uploads", 12))
	tusErr, ok := converted.(tusdhandler.Error)
	if !ok {
		t.Fatalf("converted type = %T", converted)
	}
	if tusErr.ErrorCode != "ERR_MEDIA" || tusErr.Message != "too_many_active_uploads" {
		t.Fatalf("tus error = %+v", tusErr)
	}
	if tusErr.HTTPResponse.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d", tusErr.HTTPResponse.StatusCode)
	}
	if got := tusErr.HTTPResponse.Header["Retry-After"]; got != "12" {
		t.Fatalf("Retry-After = %q", got)
	}
	if got := tusErr.HTTPResponse.Header["Cache-Control"]; got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(tusErr.HTTPResponse.Body), &body); err != nil {
		t.Fatalf("body %q: %v", tusErr.HTTPResponse.Body, err)
	}
	if body["error"] != "too_many_active_uploads" {
		t.Fatalf("body = %v", body)
	}

	plain := errors.New("plain error")
	if got := toTusError(plain); got != plain {
		t.Fatalf("non-API error = %v, want passthrough", got)
	}
}

func TestRemoveUploadFiles(t *testing.T) {
	t.Run("removes default binary and metadata", func(t *testing.T) {
		dir := t.TempDir()
		service := &Service{cfg: config.Config{TusDir: dir}}
		binaryPath := filepath.Join(dir, "upload-default")
		infoPath := binaryPath + ".info"
		for _, path := range []string{binaryPath, infoPath} {
			if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		removed, err := service.removeUploadFiles("upload-default")
		if err != nil || !removed {
			t.Fatalf("remove = %v, %v", removed, err)
		}
		for _, path := range []string{binaryPath, infoPath} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s remains: %v", path, err)
			}
		}
	})

	t.Run("removes custom path inside tus dir", func(t *testing.T) {
		dir := t.TempDir()
		service := &Service{cfg: config.Config{TusDir: dir}}
		customPath := filepath.Join(dir, "custom-binary")
		if err := os.WriteFile(customPath, []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		infoPath := filepath.Join(dir, "upload-custom.info")
		data, err := json.Marshal(map[string]map[string]string{
			"Storage": {tusdfilestore.StorageKeyPath: customPath},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(infoPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		removed, err := service.removeUploadFiles("upload-custom")
		if err != nil || !removed {
			t.Fatalf("remove = %v, %v", removed, err)
		}
		for _, path := range []string{customPath, infoPath} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s remains: %v", path, err)
			}
		}
	})

	t.Run("does not remove path outside tus dir", func(t *testing.T) {
		dir := t.TempDir()
		outsideDir := t.TempDir()
		service := &Service{cfg: config.Config{TusDir: dir}}
		outsidePath := filepath.Join(outsideDir, "keep")
		if err := os.WriteFile(outsidePath, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		defaultBinary := filepath.Join(dir, "upload-outside")
		infoPath := filepath.Join(dir, "upload-outside.info")
		if err := os.WriteFile(defaultBinary, []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(map[string]map[string]string{
			"Storage": {tusdfilestore.StorageKeyPath: outsidePath},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(infoPath, data, 0o644); err != nil {
			t.Fatal(err)
		}
		removed, err := service.removeUploadFiles("upload-outside")
		if err != nil || !removed {
			t.Fatalf("remove = %v, %v", removed, err)
		}
		if _, err := os.Stat(outsidePath); err != nil {
			t.Fatalf("outside path was removed: %v", err)
		}
		for _, path := range []string{defaultBinary, infoPath} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s remains: %v", path, err)
			}
		}
	})

	t.Run("missing files return false", func(t *testing.T) {
		dir := t.TempDir()
		service := &Service{cfg: config.Config{TusDir: dir}}
		removed, err := service.removeUploadFiles("missing")
		if err != nil || removed {
			t.Fatalf("remove = %v, %v", removed, err)
		}
	})
}

func TestExpireClaimedSkipsFileRemovalOnTransitionError(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "media.db")
	tusDir := filepath.Join(dir, "tus")
	service := testService(t, dbPath, tusDir)
	defer func() { _ = service.db.Close() }()
	ctx := context.Background()

	uploadID := "expire-me"
	jti := "jti-expire"
	if _, err := service.db.AdmitUploadSession(ctx, store.UploadAdmissionRequest{
		UploadID:             uploadID,
		GrantJTI:             &jti,
		Principal:            "user:expire",
		DeclaredBytes:        1,
		MaxPrincipalSessions: 3,
		MaxTotalSessions:     10,
		Expiration:           time.Hour,
		Now:                  time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(tusDir, uploadID)
	infoPath := binaryPath + ".info"
	for _, path := range []string{binaryPath, infoPath} {
		if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	execRawSQL(t, dbPath, `CREATE TRIGGER fail_expire
		BEFORE UPDATE OF state ON upload_sessions
		WHEN NEW.state = 'expired'
		BEGIN
			SELECT RAISE(ABORT, 'forced expire failure');
		END`)

	service.expireClaimed(ctx, uploadID)
	for _, path := range []string{binaryPath, infoPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("file %s removed after transition error: %v", path, err)
		}
	}
	session, err := service.db.GetUploadSession(ctx, uploadID)
	if err != nil {
		t.Fatal(err)
	}
	if session == nil || session.State != store.UploadActive {
		t.Fatalf("session after transition error = %+v", session)
	}

	execRawSQL(t, dbPath, "DROP TRIGGER fail_expire")
	service.expireClaimed(ctx, uploadID)
	session, err = service.db.GetUploadSession(ctx, uploadID)
	if err != nil {
		t.Fatal(err)
	}
	if session == nil || session.State != store.UploadExpired {
		t.Fatalf("session after retry = %+v", session)
	}
	for _, path := range []string{binaryPath, infoPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("file %s remains after successful expiry: %v", path, err)
		}
	}
}
