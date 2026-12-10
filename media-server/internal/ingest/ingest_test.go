package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/poster"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

// Minimal containers are enough for media-type sniffing. Ingest never decodes
// them in these tests because the extractor is a fake.
var (
	minimalMP4 = []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2")
	minimalWAV = []byte("RIFF0000WAVEfmt ")
)

type fakeExtractor struct {
	calls  int
	result poster.Result
	err    error
}

func (f *fakeExtractor) Extract(_ context.Context, request poster.Request) (poster.Result, error) {
	f.calls++
	if f.err != nil {
		return poster.Result{}, f.err
	}
	if err := os.WriteFile(request.OutputPath, []byte("RIFF0000WEBP"), 0o644); err != nil {
		return poster.Result{}, err
	}
	return f.result, nil
}

type fixture struct {
	service   *Service
	db        *store.Store
	policy    *settings.Store
	dir       string
	storage   *storage.FileStorage
	extractor *fakeExtractor
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	fileStorage := storage.New(filepath.Join(dir, "media"))
	if err := fileStorage.Init(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(dir, "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(context.Background(), db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(func(name string) string {
		switch name {
		case "MEDIA_DATA_DIR":
			return filepath.Join(dir, "media")
		case "MEDIA_DB_PATH":
			return filepath.Join(dir, "media.db")
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	extractor := &fakeExtractor{result: poster.Result{Width: 640, Height: 360, Size: 12}}
	service := New(fileStorage, db, cfg, policy, semaphore.New(), storage.NewHashLocks())
	service.extractor = extractor
	return &fixture{
		service:   service,
		db:        db,
		policy:    policy,
		dir:       dir,
		storage:   fileStorage,
		extractor: extractor,
	}
}

func (f *fixture) write(t *testing.T, name, content string) string {
	t.Helper()
	return f.writeBytes(t, name, []byte(content))
}

func (f *fixture) writeBytes(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIngestTextDocument(t *testing.T) {
	f := newFixture(t)
	source := f.write(t, "note.txt", "hello world")
	row, err := f.service.Ingest(context.Background(), source, Options{
		OriginalName: "note.txt",
		Visibility:   store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Mime != "text/plain" || row.Ext != "txt" || row.Kind != store.KindDocument {
		t.Fatalf("row = %+v", row)
	}
	if row.OriginalName != "note.txt" || row.Width != nil || row.Height != nil {
		t.Fatalf("row metadata = %+v", row)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("source should be consumed")
	}
}

func TestRejectsSVG(t *testing.T) {
	f := newFixture(t)
	source := f.write(t, "logo.svg", `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>`)
	_, err := f.service.Ingest(context.Background(), source, Options{
		OriginalName: "logo.svg",
		Visibility:   store.VisibilityPublic,
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 415 {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRejectsGIF(t *testing.T) {
	f := newFixture(t)
	// 1x1 transparent GIF89a; enough for magic-byte detection.
	source := f.write(t, "anim.gif", "GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	_, err := f.service.Ingest(context.Background(), source, Options{
		OriginalName: "anim.gif",
		Visibility:   store.VisibilityPublic,
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 415 {
		t.Fatalf("unexpected error: %v", err)
	}
}

func isAssetID(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func TestDeduplicatesBlobButKeepsVisibilityPerAsset(t *testing.T) {
	f := newFixture(t)
	content := "identical bytes"

	first, err := f.service.Ingest(context.Background(), f.write(t, "a.txt", content), Options{
		OriginalName: "a.txt", Visibility: store.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.service.Ingest(context.Background(), f.write(t, "b.txt", content), Options{
		OriginalName: "b.txt", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	third, err := f.service.Ingest(context.Background(), f.write(t, "c.txt", content), Options{
		OriginalName: "c.txt", Visibility: store.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID || second.ID == third.ID || first.ID == third.ID {
		t.Fatalf("each upload must be its own asset: %s / %s / %s", first.ID, second.ID, third.ID)
	}
	for _, id := range []string{first.ID, second.ID, third.ID} {
		if !isAssetID(id) {
			t.Fatalf("asset id must be 64 lowercase hex: %q", id)
		}
	}
	if first.BlobID != second.BlobID || second.BlobID != third.BlobID {
		t.Fatalf("identical bytes must share a blob: %s / %s / %s", first.BlobID, second.BlobID, third.BlobID)
	}
	sum := sha256.Sum256([]byte(content))
	if expected := hex.EncodeToString(sum[:]); first.BlobID != expected {
		t.Fatalf("blob id must be the content hash: %s != %s", first.BlobID, expected)
	}
	if first.Visibility != store.VisibilityPrivate || second.Visibility != store.VisibilityPublic || third.Visibility != store.VisibilityPrivate {
		t.Fatalf("visibility must stay per asset: %s / %s / %s", first.Visibility, second.Visibility, third.Visibility)
	}
}

func TestUnreferencedUploadIsNotRevived(t *testing.T) {
	f := newFixture(t)
	content := "revive me"
	first, err := f.service.Ingest(context.Background(), f.write(t, "a.txt", content), Options{
		OriginalName: "a.txt", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.service.Ingest(context.Background(), f.write(t, "b.txt", content), Options{
		OriginalName: "b.txt", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID || second.BlobID != first.BlobID {
		t.Fatalf("second upload should be a new asset sharing the blob: %+v / %+v", first, second)
	}
	if first.Referenced || second.Referenced {
		t.Fatal("uploads are unreferenced until an app creates a reference")
	}
	old, _ := f.db.GetMedia(context.Background(), first.ID)
	if old == nil || old.Referenced {
		t.Fatalf("old asset must remain unreferenced: %+v", old)
	}
	// A reference restores an unreferenced asset within retention.
	if _, _, err := f.db.PutReference(context.Background(), store.NewReference{
		Namespace: "app", Key: "restored", AssetID: first.ID, Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if live, _ := f.db.GetReferencedMedia(context.Background(), first.ID); live == nil {
		t.Fatal("referencing must make the asset live again")
	}
}

func TestQuota(t *testing.T) {
	f := newFixture(t)
	if _, err := f.db.InsertBlob(context.Background(), store.NewBlob{
		ID: "d" + repeat("0", 63), Mime: "application/pdf",
		Ext: "pdf", Size: 21 * 1024 * 1024 * 1024, Kind: store.KindDocument,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := f.service.Ingest(context.Background(), f.write(t, "small.txt", "small"), Options{
		OriginalName: "small.txt", Visibility: store.VisibilityPublic,
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 507 {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestVideoIngestGeneratesPoster(t *testing.T) {
	f := newFixture(t)
	row, err := f.service.Ingest(context.Background(), f.writeBytes(t, "clip.mp4", minimalMP4), Options{
		OriginalName: "clip.mp4",
		Visibility:   store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != store.KindVideo || row.Mime != "video/mp4" || row.Ext != "mp4" {
		t.Fatalf("row = %+v", row)
	}
	if f.extractor.calls != 1 {
		t.Fatalf("extractor calls = %d, want 1", f.extractor.calls)
	}
	variant, err := f.db.GetVariant(context.Background(), row.BlobID, poster.VariantName, poster.Format)
	if err != nil || variant == nil {
		t.Fatalf("poster variant = %+v, %v", variant, err)
	}
	if variant.Width != 640 || variant.Height != 360 || variant.Size == 0 {
		t.Fatalf("poster variant = %+v", variant)
	}
	path, err := f.storage.VariantPath(row.BlobID, poster.VariantName, poster.Format)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("poster file: %v", err)
	}
	original, err := f.storage.OriginalPath(row.BlobID, row.Ext)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(original); err != nil {
		t.Fatalf("original file: %v", err)
	}
}

func TestDuplicateVideoReusesPoster(t *testing.T) {
	f := newFixture(t)
	first, err := f.service.Ingest(context.Background(), f.writeBytes(t, "a.mp4", minimalMP4), Options{
		OriginalName: "a.mp4", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.service.Ingest(context.Background(), f.writeBytes(t, "b.mp4", minimalMP4), Options{
		OriginalName: "b.mp4", Visibility: store.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID || first.BlobID != second.BlobID {
		t.Fatalf("assets = %+v / %+v", first, second)
	}
	if f.extractor.calls != 1 {
		t.Fatalf("identical bytes must not be decoded twice, calls = %d", f.extractor.calls)
	}
	variants, err := f.db.ListVariants(context.Background(), first.BlobID)
	if err != nil || len(variants) != 1 {
		t.Fatalf("variants = %+v, %v", variants, err)
	}
}

func TestVideoPosterFailureRejectsUpload(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
	}{
		{name: "decode", err: poster.ErrDecode, status: 422},
		{name: "unavailable", err: poster.ErrUnavailable, status: 503},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			f.extractor.err = testCase.err
			source := f.writeBytes(t, "broken.mp4", minimalMP4)
			hash, err := storage.HashFile(source)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.service.Ingest(context.Background(), source, Options{
				OriginalName: "broken.mp4", Visibility: store.VisibilityPublic,
			})
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Status != testCase.status {
				t.Fatalf("error = %v, want status %d", err, testCase.status)
			}
			if blob, _ := f.db.GetBlob(context.Background(), hash); blob != nil {
				t.Fatal("a rejected video must not store blob metadata")
			}
			original, _ := f.storage.OriginalPath(hash, "mp4")
			if _, statErr := os.Stat(original); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("a rejected video must not store its original")
			}
		})
	}
}

func TestAudioIngestDoesNotGeneratePoster(t *testing.T) {
	f := newFixture(t)
	row, err := f.service.Ingest(context.Background(), f.writeBytes(t, "sound.wav", minimalWAV), Options{
		OriginalName: "sound.wav",
		Visibility:   store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != store.KindAudio {
		t.Fatalf("kind = %s, want audio", row.Kind)
	}
	if f.extractor.calls != 0 {
		t.Fatalf("audio must not be decoded, calls = %d", f.extractor.calls)
	}
	if variants, err := f.db.ListVariants(context.Background(), row.BlobID); err != nil || len(variants) != 0 {
		t.Fatalf("audio variants = %+v, %v", variants, err)
	}
}

func TestAllowedKinds(t *testing.T) {
	f := newFixture(t)
	_, err := f.service.Ingest(context.Background(), f.write(t, "note.txt", "hello"), Options{
		OriginalName: "note.txt",
		Visibility:   store.VisibilityPublic,
		AllowedKinds: []store.MediaKind{store.KindVideo},
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 415 {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCleanName(t *testing.T) {
	cases := map[string]string{
		"photo.png":       "photo.png",
		"../evil.png":     "evil.png",
		"bad\x01name.png": "badname.png",
		"   ":             "upload",
	}
	for input, want := range cases {
		if got := BaseName(input); got != want {
			t.Fatalf("BaseName(%q) = %q, want %q", input, got, want)
		}
	}
}

func repeat(value string, count int) string {
	out := ""
	for i := 0; i < count; i++ {
		out += value
	}
	return out
}
