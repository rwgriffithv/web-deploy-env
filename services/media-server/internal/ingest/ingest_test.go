package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/config"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/semaphore"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/transcode"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/variants"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

var (
	minimalMP4 = []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2")
	minimalWAV = []byte("RIFF0000WAVEfmt ")
)

type fakeEngine struct {
	probeInfo      transcode.MediaInfo
	probeErr       error
	extractErr     error
	validateErr    error
	extractCalls   int
	validateCalls  int
	videoAvailable bool
	audioAvailable bool
	hdrReady       bool
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{videoAvailable: true, audioAvailable: true, hdrReady: true}
}

func (f *fakeEngine) Probe(context.Context, string) (transcode.MediaInfo, error) {
	return f.probeInfo, f.probeErr
}

func (f *fakeEngine) ExtractPosterFrame(_ context.Context, _ string, _ int, _ time.Duration, output string) error {
	f.extractCalls++
	if f.extractErr != nil {
		return f.extractErr
	}
	return os.WriteFile(output, []byte("png-frame"), 0o644)
}

func (f *fakeEngine) ValidateAudio(context.Context, string, int) error {
	f.validateCalls++
	return f.validateErr
}

func (f *fakeEngine) VideoAvailable() bool { return f.videoAvailable }
func (f *fakeEngine) AudioAvailable() bool { return f.audioAvailable }
func (f *fakeEngine) HDRReady() bool       { return f.hdrReady }

type fakeProcessor struct {
	dimensions  variants.Dimensions
	sanitizeErr error
	posterErr   error
	posterDims  variants.Dimensions
	posterSize  int64
}

func (f *fakeProcessor) Dimensions(string, int) (variants.Dimensions, error) {
	return f.dimensions, f.sanitizeErr
}

func (f *fakeProcessor) Sanitize(input, output, mime string, _ int) (variants.SanitizeResult, error) {
	if f.sanitizeErr != nil {
		return variants.SanitizeResult{}, f.sanitizeErr
	}
	data, err := os.ReadFile(input)
	if err != nil {
		return variants.SanitizeResult{}, err
	}
	if err := os.WriteFile(output, data, 0o644); err != nil {
		return variants.SanitizeResult{}, err
	}
	ext := derivatives.ExtensionForMime(mime)
	return variants.SanitizeResult{Dimensions: f.dimensions, Ext: ext}, nil
}

func (f *fakeProcessor) Generate(_ string, output string, width int, format variants.Format, _ int) (variants.GenerateResult, error) {
	if err := os.WriteFile(output, []byte("generated"), 0o644); err != nil {
		return variants.GenerateResult{}, err
	}
	return variants.GenerateResult{Dimensions: f.dimensions, Size: 9}, nil
}

func (f *fakeProcessor) GeneratePoster(_ string, output string, _ int, format variants.Format, _ int) (variants.GenerateResult, error) {
	if f.posterErr != nil {
		return variants.GenerateResult{}, f.posterErr
	}
	data := []byte("poster-" + string(format))
	if err := os.WriteFile(output, data, 0o644); err != nil {
		return variants.GenerateResult{}, err
	}
	size := f.posterSize
	if size <= 0 {
		size = int64(len(data))
	}
	dims := f.posterDims
	if dims.Width <= 0 || dims.Height <= 0 {
		dims = variants.Dimensions{Width: 640, Height: 360}
	}
	return variants.GenerateResult{Dimensions: dims, Size: size}, nil
}

type fixture struct {
	service *Service
	db      *store.Store
	policy  *settings.Store
	dir     string
	storage *storage.FileStorage
	engine  *fakeEngine
	proc    *fakeProcessor
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	fileStorage := storage.New(filepath.Join(dir, "media", "data"), filepath.Join(dir, "media", "tmp"))
	if err := fileStorage.Init(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), store.DBConfig{URL: testdb.DSN(t)})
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
			return filepath.Join(dir, "media", "data")
		case "MEDIA_TMP_DIR":
			return filepath.Join(dir, "media", "tmp")
		case "DATABASE_URL":
			return testdb.DSN(t)
		case "AUTH_SERVICE_URL":
			return "http://auth:8082"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	engine := newFakeEngine()
	service := New(fileStorage, db, cfg, policy, semaphore.New(), engine)
	proc := &fakeProcessor{dimensions: variants.Dimensions{Width: 800, Height: 600}}
	service.proc = proc
	return &fixture{
		service: service,
		db:      db,
		policy:  policy,
		dir:     dir,
		storage: fileStorage,
		engine:  engine,
		proc:    proc,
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

func videoProbe(hasAudio bool) transcode.MediaInfo {
	info := transcode.MediaInfo{
		FormatName: "mov,mp4,m4a,3gp,3g2,mj2",
		Duration:   5 * time.Second,
		Video: &transcode.Stream{
			Index: 0, CodecType: "video", CodecName: "h264",
			Width: 1280, Height: 720, FrameRate: 30, SAR: 1,
		},
	}
	if hasAudio {
		info.Audio = &transcode.Stream{
			Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2, SampleRate: 48000,
		}
	}
	return info
}

func audioProbe() transcode.MediaInfo {
	return transcode.MediaInfo{
		FormatName: "wav",
		Duration:   4 * time.Second,
		Audio: &transcode.Stream{
			Index: 0, CodecType: "audio", CodecName: "pcm_s16le", Channels: 2, SampleRate: 44100,
		},
	}
}

func countStoredFiles(t *testing.T, fileStorage *storage.FileStorage) int {
	t.Helper()
	count := 0
	if err := fileStorage.WalkStoredFiles(context.Background(), func(storage.StoredFile) error {
		count++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return count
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
	if row.OriginalName != "note.txt" || row.Width != nil || row.Height != nil || row.DurationMs != nil {
		t.Fatalf("row metadata = %+v", row)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("source should be consumed")
	}
}

func TestImageIngestStoresSanitizedDimensionsAndNoDerivativeRows(t *testing.T) {
	f := newFixture(t)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x02\x00\x00\x00\x02\x08\x02\x00\x00\x00\xfd\xd4\x9as")
	source := f.writeBytes(t, "photo.png", png)
	row, err := f.service.Ingest(context.Background(), source, Options{
		OriginalName: "photo.png", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != store.KindImage || row.Mime != "image/png" || row.Ext != "png" {
		t.Fatalf("row = %+v", row)
	}
	if row.Width == nil || *row.Width != 800 || row.Height == nil || *row.Height != 600 {
		t.Fatalf("dims = %v x %v", row.Width, row.Height)
	}
	rows, err := f.db.ListDerivatives(context.Background(), row.BlobID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("derivative rows = %+v, %v", rows, err)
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

func TestBlockedImageMimeOverrideStillRejectsSVGAndGIF(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		content string
	}{
		{name: "svg", content: `<svg xmlns="http://www.w3.org/2000/svg"></svg>`},
		{name: "gif", content: "GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			f.service.cfg.AllowedMime = []string{"image/svg+xml", "image/gif"}
			source := f.write(t, "bad."+testCase.name, testCase.content)
			_, err := f.service.Ingest(context.Background(), source, Options{
				OriginalName: "bad", Visibility: store.VisibilityPublic,
			})
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Status != 415 {
				t.Fatalf("error = %v", err)
			}
		})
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

func TestConcurrentIdenticalIngestSharesBlobAndRemovesSupersededOriginals(t *testing.T) {
	f := newFixture(t)
	const workers = 8
	content := "concurrent identical bytes"
	errs := make(chan error, workers)
	rows := make(chan *store.MediaRow, workers)
	var wait sync.WaitGroup
	start := make(chan struct{})
	for index := 0; index < workers; index++ {
		index := index
		source := f.write(t, fmt.Sprintf("dup-%d.txt", index), content)
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			row, err := f.service.Ingest(context.Background(), source, Options{
				OriginalName: fmt.Sprintf("dup-%d.txt", index),
				Visibility:   store.VisibilityPublic,
			})
			if err != nil {
				errs <- err
				return
			}
			rows <- row
		}()
	}
	close(start)
	wait.Wait()
	close(errs)
	close(rows)
	for err := range errs {
		t.Fatalf("concurrent ingest failed: %v", err)
	}
	seenAssets := map[string]bool{}
	var blobID string
	for row := range rows {
		if row == nil || seenAssets[row.ID] {
			t.Fatalf("duplicate or nil asset row: %+v", row)
		}
		seenAssets[row.ID] = true
		if blobID == "" {
			blobID = row.BlobID
		} else if row.BlobID != blobID {
			t.Fatalf("blob id mismatch: %s != %s", row.BlobID, blobID)
		}
	}
	if len(seenAssets) != workers {
		t.Fatalf("asset count = %d, want %d", len(seenAssets), workers)
	}
	if stored := countStoredFiles(t, f.storage); stored != 1 {
		t.Fatalf("stored files = %d, want only the committed original", stored)
	}
	blob, err := f.db.GetBlob(context.Background(), blobID)
	if err != nil || blob == nil {
		t.Fatalf("blob = %+v, %v", blob, err)
	}
	original, err := f.storage.AbsDataPath(blob.OriginalPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(original); err != nil {
		t.Fatalf("committed original file: %v", err)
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

func TestVideoIngestGeneratesPosterTripleAndPendingTranscodes(t *testing.T) {
	f := newFixture(t)
	f.engine.probeInfo = videoProbe(true)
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
	if row.Width == nil || *row.Width != 1280 || row.Height == nil || *row.Height != 720 {
		t.Fatalf("video dims = %v x %v", row.Width, row.Height)
	}
	if row.DurationMs == nil || *row.DurationMs != 5000 {
		t.Fatalf("duration = %v", row.DurationMs)
	}
	if f.engine.extractCalls != 1 {
		t.Fatalf("extract calls = %d, want 1", f.engine.extractCalls)
	}
	rows, err := f.db.ListDerivatives(context.Background(), row.BlobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("derivative rows = %d: %+v", len(rows), rows)
	}
	for _, format := range derivatives.ImageFormats {
		posterRow, err := f.db.GetDerivative(context.Background(), row.BlobID, "poster", string(format))
		if err != nil || posterRow == nil {
			t.Fatalf("poster %s = %+v, %v", format, posterRow, err)
		}
		if posterRow.Role != "poster" || posterRow.Status != "ready" || posterRow.Mime != derivatives.ImageMIME(format) {
			t.Fatalf("poster %s row = %+v", format, posterRow)
		}
		if posterRow.Width == nil || *posterRow.Width != 640 || posterRow.Height == nil || *posterRow.Height != 360 {
			t.Fatalf("poster %s dims = %+v", format, posterRow)
		}
		if posterRow.PublishedPath == nil || *posterRow.PublishedPath == "" {
			t.Fatalf("poster %s has no token published path: %+v", format, posterRow)
		}
		path, err := f.storage.AbsDataPath(*posterRow.PublishedPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("poster %s file: %v", format, err)
		}
	}
	for _, variant := range []struct{ name, format string }{{"av1", "webm"}, {"h264", "mp4"}} {
		row, err := f.db.GetDerivative(context.Background(), row.BlobID, variant.name, variant.format)
		if err != nil || row == nil || row.Role != "video" || row.Status != "pending" {
			t.Fatalf("transcode row %s = %+v, %v", variant.name, row, err)
		}
		if row.VideoCodec == nil || *row.VideoCodec != variant.name || row.AudioCodec == nil {
			t.Fatalf("transcode codecs = %+v", row)
		}
	}
	blob, err := f.db.GetBlob(context.Background(), row.BlobID)
	if err != nil || blob == nil {
		t.Fatalf("blob = %+v, %v", blob, err)
	}
	original, err := f.storage.AbsDataPath(blob.OriginalPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(original); err != nil {
		t.Fatalf("original file: %v", err)
	}
}

func TestDuplicateVideoSharesDerivativesAndPosters(t *testing.T) {
	f := newFixture(t)
	f.engine.probeInfo = videoProbe(false)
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
	rows, err := f.db.ListDerivatives(context.Background(), first.BlobID)
	if err != nil || len(rows) != 5 {
		t.Fatalf("derivatives = %+v, %v", rows, err)
	}
}

func TestVideoPosterFailureRejectsUpload(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
	}{
		{name: "decode", err: transcode.ErrDecode, status: 422},
		{name: "unavailable", err: transcode.ErrUnavailable, status: 503},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			f.engine.probeInfo = videoProbe(false)
			f.engine.extractErr = testCase.err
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
			if countStoredFiles(t, f.storage) != 0 {
				t.Fatal("a rejected video must not store durable files")
			}
		})
	}
}

func TestVideoLimitsAndHDRRejection(t *testing.T) {
	cases := []struct {
		name   string
		modify func(*transcode.MediaInfo)
		code   string
	}{
		{
			name: "too-long",
			modify: func(info *transcode.MediaInfo) {
				info.Duration = 121 * time.Second
			},
			code: "video_too_long",
		},
		{
			name: "too-large",
			modify: func(info *transcode.MediaInfo) {
				info.Video.Width = 3841
				info.Video.Height = 2160
			},
			code: "video_too_large",
		},
		{
			name: "hdr-without-filters",
			modify: func(info *transcode.MediaInfo) {
				info.Video.ColorTransfer = "smpte2084"
			},
			code: "video_hdr_unsupported",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			f.engine.probeInfo = videoProbe(false)
			if testCase.name == "hdr-without-filters" {
				f.engine.hdrReady = false
			}
			testCase.modify(&f.engine.probeInfo)
			_, err := f.service.Ingest(context.Background(), f.writeBytes(t, "clip.mp4", minimalMP4), Options{
				OriginalName: "clip.mp4", Visibility: store.VisibilityPublic,
			})
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Status != 422 || apiErr.Message != testCase.code {
				t.Fatalf("error = %v, want 422 %s", err, testCase.code)
			}
		})
	}
}

func TestAudioIngestValidatesAndPlansAudioTranscodes(t *testing.T) {
	f := newFixture(t)
	f.engine.probeInfo = audioProbe()
	row, err := f.service.Ingest(context.Background(), f.writeBytes(t, "sound.wav", minimalWAV), Options{
		OriginalName: "sound.wav",
		Visibility:   store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != store.KindAudio || row.Mime != "audio/wav" || row.Ext != "wav" {
		t.Fatalf("row = %+v", row)
	}
	if f.engine.extractCalls != 0 || f.engine.validateCalls != 1 {
		t.Fatalf("extract=%d validate=%d", f.engine.extractCalls, f.engine.validateCalls)
	}
	rows, err := f.db.ListDerivatives(context.Background(), row.BlobID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("audio derivatives = %+v, %v", rows, err)
	}
	for _, expected := range []struct{ variant, format, mime string }{
		{"opus", "opus", "audio/ogg"},
		{"aac", "m4a", "audio/mp4"},
	} {
		derivative, err := f.db.GetDerivative(context.Background(), row.BlobID, expected.variant, expected.format)
		if err != nil || derivative == nil || derivative.Role != "audio" ||
			derivative.Status != "pending" || derivative.Mime != expected.mime {
			t.Fatalf("audio row %s = %+v, %v", expected.variant, derivative, err)
		}
	}
}

func TestAudioDecodeFailureRejects(t *testing.T) {
	f := newFixture(t)
	f.engine.probeInfo = audioProbe()
	f.engine.validateErr = transcode.ErrDecode
	_, err := f.service.Ingest(context.Background(), f.writeBytes(t, "bad.wav", minimalWAV), Options{
		OriginalName: "bad.wav", Visibility: store.VisibilityPublic,
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 422 || apiErr.Message != "audio_decode_failed" {
		t.Fatalf("error = %v", err)
	}
}

func TestAudioOnlyQuickTimeIsRejected(t *testing.T) {
	f := newFixture(t)
	f.engine.probeInfo = transcode.MediaInfo{
		FormatName: "mov,mp4,m4a,3gp,3g2,mj2",
		Duration:   4 * time.Second,
		Audio:      &transcode.Stream{Index: 0, CodecType: "audio", CodecName: "aac"},
	}
	_, err := f.service.Ingest(context.Background(), f.writeBytes(t, "audio.mov", []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x02\x00qt  ")), Options{
		OriginalName: "audio.mov", Visibility: store.VisibilityPublic,
	})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 415 {
		t.Fatalf("error = %v", err)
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

func TestAudioOnlyMP4IsCanonicalizedAsAudio(t *testing.T) {
	f := newFixture(t)
	info := audioProbe()
	info.FormatName = "mov,mp4,m4a,3gp,3g2,mj2"
	f.engine.probeInfo = info
	row, err := f.service.Ingest(context.Background(), f.writeBytes(t, "sound.mp4", minimalMP4), Options{
		OriginalName: "sound.mp4",
		Visibility:   store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if row.Kind != store.KindAudio || row.Mime != "audio/mp4" || row.Ext != "m4a" {
		t.Fatalf("row = %+v", row)
	}
}

func TestQueueFullRejectsBeforePublishingFiles(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		kind    string
		first   []byte
		second  []byte
		code    string
		probe   transcode.MediaInfo
		name1   string
		name2   string
		setting string
	}{
		{
			name: "video", kind: "video", first: minimalMP4, second: append(append([]byte{}, minimalMP4...), 'x', 'y'),
			code: "video_transcode_queue_full", probe: videoProbe(false),
			name1: "one.mp4", name2: "two.mp4", setting: "video_transcode_queue",
		},
		{
			name: "audio", kind: "audio", first: minimalWAV, second: append(append([]byte{}, minimalWAV...), 'x', 'y'),
			code: "audio_transcode_queue_full", probe: audioProbe(),
			name1: "one.wav", name2: "two.wav", setting: "audio_transcode_queue",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			f.engine.probeInfo = testCase.probe
			update := settings.Patch{testCase.setting: []byte("2")}
			if _, err := f.policy.Update(context.Background(), update); err != nil {
				t.Fatal(err)
			}
			first, err := f.service.Ingest(context.Background(), f.writeBytes(t, testCase.name1, testCase.first), Options{
				OriginalName: testCase.name1, Visibility: store.VisibilityPublic,
			})
			if err != nil {
				t.Fatalf("first ingest: %v", err)
			}
			storedBefore := countStoredFiles(t, f.storage)
			source := f.writeBytes(t, testCase.name2, testCase.second)
			hash, err := storage.HashFile(source)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.service.Ingest(context.Background(), source, Options{
				OriginalName: testCase.name2, Visibility: store.VisibilityPublic,
			})
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.Message != testCase.code || apiErr.RetryAfter != 1 {
				t.Fatalf("queue full error = %v", err)
			}
			if blob, _ := f.db.GetBlob(context.Background(), hash); blob != nil {
				t.Fatal("rejected upload must not record blob metadata")
			}
			if countStoredFiles(t, f.storage) != storedBefore {
				t.Fatal("rejected upload must not publish durable files")
			}
			rows, _ := f.db.ListDerivatives(context.Background(), first.BlobID)
			transcodes := 0
			for _, row := range rows {
				if row.Role == testCase.kind {
					transcodes++
				}
			}
			if transcodes != 2 {
				t.Fatalf("first upload transcode rows = %d: %+v", transcodes, rows)
			}
		})
	}
}

func TestDuplicateUploadResetsFailedTranscodes(t *testing.T) {
	f := newFixture(t)
	f.engine.probeInfo = videoProbe(false)
	first, err := f.service.Ingest(context.Background(), f.writeBytes(t, "a.mp4", minimalMP4), Options{
		OriginalName: "a.mp4", Visibility: store.VisibilityPublic,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		claimed, err := f.db.ClaimDerivativeForOwner(
			context.Background(), "video", 1, "ingest-test", time.Minute,
			func(blobID, claimToken, variant, format string) (string, string, error) {
				return f.storage.DerivativeTokenPaths(blobID, variant, format, claimToken)
			},
		)
		if err != nil || claimed == nil {
			t.Fatalf("claim = %+v, %v", claimed, err)
		}
		if _, err := f.db.FailDerivativeClaim(context.Background(), claimed.ID, *claimed.ClaimToken, "failed", 1); err != nil {
			t.Fatal(err)
		}
	}
	second, err := f.service.Ingest(context.Background(), f.writeBytes(t, "b.mp4", minimalMP4), Options{
		OriginalName: "b.mp4", Visibility: store.VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID || second.BlobID != first.BlobID {
		t.Fatalf("assets = %+v / %+v", first, second)
	}
	rows, err := f.db.ListDerivatives(context.Background(), first.BlobID)
	if err != nil {
		t.Fatal(err)
	}
	videoCount := 0
	for _, row := range rows {
		if row.Role == "video" {
			videoCount++
			if row.Status != "pending" || row.Attempts != 0 || row.LastError != nil {
				t.Fatalf("reset row = %+v", row)
			}
		}
	}
	if videoCount != 2 {
		t.Fatalf("video rows = %d: %+v", videoCount, rows)
	}
}
