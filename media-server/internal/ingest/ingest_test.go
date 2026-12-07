package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/media-server/internal/store"
)

type fixture struct {
	service *Service
	db      *store.Store
	policy  *settings.Store
	dir     string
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
	policy, err := settings.New(db, nil, nil)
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
	return &fixture{
		service: New(fileStorage, db, cfg, policy, semaphore.New()),
		db:      db,
		policy:  policy,
		dir:     dir,
	}
}

func (f *fixture) write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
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

func TestDeduplicatesAndPromotesVisibility(t *testing.T) {
	f := newFixture(t)
	content := "identical bytes"

	first, err := f.service.Ingest(context.Background(), f.write(t, "a.txt", content), Options{
		OriginalName: "a.txt", Visibility: store.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Visibility != store.VisibilityPrivate {
		t.Fatalf("first visibility = %s", first.Visibility)
	}
	second, err := f.service.Ingest(context.Background(), f.write(t, "b.txt", content), Options{
		OriginalName: "b.txt", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Visibility != store.VisibilityPublic {
		t.Fatalf("second = %+v", second)
	}
	third, err := f.service.Ingest(context.Background(), f.write(t, "c.txt", content), Options{
		OriginalName: "c.txt", Visibility: store.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if third.Visibility != store.VisibilityPublic {
		t.Fatalf("third visibility = %s", third.Visibility)
	}
}

func TestRevivesSoftDeletedMedia(t *testing.T) {
	f := newFixture(t)
	content := "revive me"
	first, err := f.service.Ingest(context.Background(), f.write(t, "a.txt", content), Options{
		OriginalName: "a.txt", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.SoftDelete(first.ID); err != nil {
		t.Fatal(err)
	}
	revived, err := f.service.Ingest(context.Background(), f.write(t, "b.txt", content), Options{
		OriginalName: "b.txt", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if revived.ID != first.ID || revived.DeletedAt != nil {
		t.Fatalf("revived = %+v", revived)
	}
}

func TestQuota(t *testing.T) {
	f := newFixture(t)
	if _, err := f.db.InsertMedia(store.NewMedia{
		ID: "d" + repeat("0", 63), OriginalName: "huge.bin", Mime: "application/pdf",
		Ext: "pdf", Size: 21 * 1024 * 1024 * 1024, Kind: store.KindDocument, Visibility: store.VisibilityPublic,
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
