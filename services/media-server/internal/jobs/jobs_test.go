package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/settings"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/storage"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/transcode"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/testdb"
)

type fakeEngine struct {
	mu        sync.Mutex
	calls     []string
	block     bool
	started   chan string
	failVideo error
	panicAV1  bool
}

func (f *fakeEngine) record(value string) {
	f.mu.Lock()
	f.calls = append(f.calls, value)
	f.mu.Unlock()
	if f.started != nil {
		select {
		case f.started <- value:
		default:
		}
	}
}

func (f *fakeEngine) Probe(context.Context, string) (transcode.MediaInfo, error) {
	return transcode.MediaInfo{
		FormatName: "mov,mp4,m4a,3gp,3g2,mj2",
		Duration:   2 * time.Second,
		Video: &transcode.Stream{
			Index: 0, CodecType: "video", CodecName: "h264", Width: 640, Height: 360, FrameRate: 24, SAR: 1,
		},
		Audio: &transcode.Stream{
			Index: 1, CodecType: "audio", CodecName: "aac", Channels: 2, SampleRate: 48000,
		},
	}, nil
}

func (f *fakeEngine) TranscodeVideo(ctx context.Context, request transcode.VideoRequest) error {
	f.record("video:" + request.Variant)
	if f.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if request.Variant == "av1" && f.panicAV1 {
		panic("av1 encoder exploded")
	}
	if f.failVideo != nil && request.Variant == "h264" {
		return f.failVideo
	}
	return os.WriteFile(request.OutputPath, []byte("encoded-"+request.Variant), 0o644)
}

func (f *fakeEngine) TranscodeAudio(ctx context.Context, request transcode.AudioRequest) error {
	f.record("audio:" + request.Variant)
	if f.block {
		<-ctx.Done()
		return ctx.Err()
	}
	return os.WriteFile(request.OutputPath, []byte("encoded-"+request.Variant), 0o644)
}

func (f *fakeEngine) ValidateOutput(_ context.Context, path, variant string, width, height int, hasAudio bool) (transcode.MediaInfo, error) {
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		return transcode.MediaInfo{}, transcode.ErrDecode
	}
	switch variant {
	case "h264", "av1":
		audioCodec := ""
		if hasAudio {
			if variant == "h264" {
				audioCodec = "aac"
			} else {
				audioCodec = "opus"
			}
		}
		format := "mp4"
		codec := "h264"
		if variant == "av1" {
			format = "webm"
			codec = "av1"
		}
		result := transcode.MediaInfo{
			FormatName: format, Duration: 2 * time.Second,
			Video: &transcode.Stream{CodecName: codec, Width: width, Height: height, FrameRate: 24},
		}
		if hasAudio {
			result.Audio = &transcode.Stream{CodecName: audioCodec, Channels: 2, SampleRate: 48000}
		}
		return result, nil
	case "opus", "aac":
		format := "ogg"
		codec := "opus"
		if variant == "aac" {
			format = "mp4"
			codec = "aac"
		}
		return transcode.MediaInfo{
			FormatName: format, Duration: 2 * time.Second,
			Audio: &transcode.Stream{CodecName: codec, Channels: 2, SampleRate: 48000},
		}, nil
	default:
		return transcode.MediaInfo{}, transcode.ErrDecode
	}
}

func (f *fakeEngine) VideoAvailable() bool { return true }
func (f *fakeEngine) AudioAvailable() bool { return true }
func (f *fakeEngine) HDRReady() bool       { return true }

func (f *fakeEngine) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type fixture struct {
	runner  *Runner
	db      *store.Store
	storage *storage.FileStorage
	engine  *fakeEngine
	ctx     context.Context
	cancel  context.CancelFunc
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
	db.SetDeletionPlanner(fileStorage)
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(context.Background(), db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine := &fakeEngine{}
	runner := New(Deps{
		DB: db, Storage: fileStorage, Engine: engine, Settings: policy,
		Locks: storage.NewHashLocks(), PollInterval: 5 * time.Millisecond,
	})
	return &fixture{runner: runner, db: db, storage: fileStorage, engine: engine}
}

func (f *fixture) start(t *testing.T) {
	t.Helper()
	f.ctx, f.cancel = context.WithCancel(context.Background())
	if err := f.runner.Start(f.ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f.cancel != nil {
			f.cancel()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.runner.Shutdown(ctx)
	})
}

func derivativeRows(plans []derivatives.PlanRow) []store.NewDerivative {
	rows := make([]store.NewDerivative, 0, len(plans))
	for _, plan := range plans {
		rows = append(rows, store.NewDerivative{
			Variant: plan.Variant, Format: plan.Format, Role: string(plan.Role),
			Status: string(plan.Status), Mime: plan.Mime,
			VideoCodec: plan.VideoCodec, AudioCodec: plan.AudioCodec,
		})
	}
	return rows
}

const (
	testHash  = "7777777777777777777777777777777777777777777777777777777777777777"
	testAsset = "7878787878787878787878787878787878787878787878787878787878787878"
)

func (f *fixture) insertVideo(t *testing.T, hash, asset string, extras ...store.NewDerivative) {
	t.Helper()
	rows := derivativeRows(derivatives.VideoPlans(true))
	rows = append(rows, extras...)
	if _, err := f.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob:        store.NewBlob{ID: hash, Mime: "video/mp4", Ext: "mp4", Size: 10, Kind: store.KindVideo},
		Asset:       store.NewAsset{ID: asset, BlobID: hash, OriginalName: "clip.mp4", Visibility: store.VisibilityPublic},
		Transcodes:  rows,
		QueueLimits: map[string]int{"video": 100, "audio": 100},
	}); err != nil {
		t.Fatal(err)
	}
	writeOriginal(t, f.storage, hash, "mp4")
}

func (f *fixture) insertAudio(t *testing.T, hash, asset string) {
	t.Helper()
	if _, err := f.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob:        store.NewBlob{ID: hash, Mime: "audio/wav", Ext: "wav", Size: 10, Kind: store.KindAudio},
		Asset:       store.NewAsset{ID: asset, BlobID: hash, OriginalName: "sound.wav", Visibility: store.VisibilityPublic},
		Transcodes:  derivativeRows(derivatives.AudioPlans()),
		QueueLimits: map[string]int{"audio": 100},
	}); err != nil {
		t.Fatal(err)
	}
	writeOriginal(t, f.storage, hash, "wav")
}

func writeOriginal(t *testing.T, fileStorage *storage.FileStorage, hash, ext string) {
	t.Helper()
	path, err := fileStorage.OriginalPath(hash, ext)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func waitForStatuses(t *testing.T, db *store.Store, blobID string, want map[string]string) []store.DerivativeRow {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		rows, err := db.ListDerivatives(context.Background(), blobID)
		if err != nil {
			t.Fatal(err)
		}
		matched := len(rows) == len(want)
		for _, row := range rows {
			if want[row.Variant+"/"+row.Format] != row.Status {
				matched = false
			}
		}
		if matched {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("derivative statuses = %+v, want %v", rows, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunnerProcessesVideoAndAudioWithPriority(t *testing.T) {
	f := newFixture(t)
	videoHash := testHash
	audioHash := "8888888888888888888888888888888888888888888888888888888888888888"
	audioAsset := "8989898989898989898989898989898989898989898989898989898989898989"
	f.insertVideo(t, videoHash, testAsset)
	f.insertAudio(t, audioHash, audioAsset)
	f.start(t)

	waitForStatuses(t, f.db, videoHash, map[string]string{"h264/mp4": "ready", "av1/webm": "ready"})
	waitForStatuses(t, f.db, audioHash, map[string]string{"aac/m4a": "ready", "opus/opus": "ready"})

	calls := f.engine.callList()
	index := func(value string) int {
		for i, call := range calls {
			if call == value {
				return i
			}
		}
		return -1
	}
	if index("video:h264") < 0 || index("video:av1") < 0 || index("video:h264") > index("video:av1") {
		t.Fatalf("video generation priority = %v", calls)
	}
	if index("audio:aac") < 0 || index("audio:opus") < 0 || index("audio:aac") > index("audio:opus") {
		t.Fatalf("audio generation priority = %v", calls)
	}

	for _, expected := range []struct {
		hash, variant, format, role, mime string
	}{
		{videoHash, "h264", "mp4", "video", "video/mp4"},
		{videoHash, "av1", "webm", "video", "video/webm"},
		{audioHash, "aac", "m4a", "audio", "audio/mp4"},
		{audioHash, "opus", "opus", "audio", "audio/ogg"},
	} {
		row, err := f.db.GetDerivative(context.Background(), expected.hash, expected.variant, expected.format)
		if err != nil || row == nil || row.Status != "ready" || row.Role != expected.role ||
			row.Mime != expected.mime || row.Attempts != 1 || row.Size == nil || *row.Size == 0 ||
			row.DurationMs == nil || *row.DurationMs != 2000 {
			t.Fatalf("ready derivative %s/%s = %+v, %v", expected.variant, expected.format, row, err)
		}
		path, err := f.storage.DerivativePath(expected.hash, expected.variant, expected.format)
		if err != nil {
			t.Fatal(err)
		}
		if !f.storage.Exists(path) {
			t.Fatalf("missing published file: %s", path)
		}
	}
	video, _ := f.db.GetDerivative(context.Background(), videoHash, "h264", "mp4")
	if video.Width == nil || *video.Width != 640 || video.Height == nil || *video.Height != 360 ||
		video.AudioCodec == nil || *video.AudioCodec != "aac" {
		t.Fatalf("h264 metadata = %+v", video)
	}
}

func TestRunnerMarksDeterministicFailureAndRecoversPanic(t *testing.T) {
	f := newFixture(t)
	f.engine.failVideo = errors.New("encoder failed")
	f.engine.panicAV1 = true
	f.insertVideo(t, testHash, testAsset)
	f.start(t)

	rows := waitForStatuses(t, f.db, testHash, map[string]string{"h264/mp4": "failed", "av1/webm": "failed"})
	for _, row := range rows {
		if row.Attempts != 1 || row.LastError == nil || row.ClaimToken != nil {
			t.Fatalf("failed row = %+v", row)
		}
		if row.Variant == "h264" && !strings.Contains(*row.LastError, "encoder failed") {
			t.Fatalf("h264 error = %q", *row.LastError)
		}
		if row.Variant == "av1" && !strings.Contains(*row.LastError, "panic") {
			t.Fatalf("av1 panic error = %q", *row.LastError)
		}
		path, _ := f.storage.DerivativePath(testHash, row.Variant, row.Format)
		if f.storage.Exists(path) {
			t.Fatalf("failed derivative must not publish a file: %s", path)
		}
	}
}

func TestRunnerShutdownRequeuesAndRestartCompletes(t *testing.T) {
	f := newFixture(t)
	f.engine.block = true
	f.engine.started = make(chan string, 4)
	// Only one job so the interrupted state is deterministic.
	if _, err := f.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob:        store.NewBlob{ID: testHash, Mime: "video/mp4", Ext: "mp4", Size: 10, Kind: store.KindVideo},
		Asset:       store.NewAsset{ID: testAsset, BlobID: testHash, OriginalName: "clip.mp4", Visibility: store.VisibilityPublic},
		Transcodes:  derivativeRows(derivatives.VideoPlans(false))[1:2],
		QueueLimits: map[string]int{"video": 10},
	}); err != nil {
		t.Fatal(err)
	}
	writeOriginal(t, f.storage, testHash, "mp4")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := f.runner.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.engine.started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not start the transcode")
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	if err := f.runner.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	cancelShutdown()
	row, err := f.db.GetDerivative(context.Background(), testHash, "h264", "mp4")
	if err != nil || row == nil || row.Status != "pending" || row.Attempts != 1 || row.ClaimToken != nil {
		t.Fatalf("interrupted row = %+v, %v", row, err)
	}

	// Restart with the block removed; the recovered pending row completes.
	f.engine.block = false
	restartCtx, cancelRestart := context.WithCancel(context.Background())
	defer cancelRestart()
	if err := f.runner.Start(restartCtx); err != nil {
		t.Fatal(err)
	}
	waitForStatuses(t, f.db, testHash, map[string]string{"h264/mp4": "ready"})
	row, _ = f.db.GetDerivative(context.Background(), testHash, "h264", "mp4")
	if row.Attempts != 2 {
		t.Fatalf("restarted attempts = %d, want 2", row.Attempts)
	}
	ctxFinal, cancelFinal := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFinal()
	if err := f.runner.Shutdown(ctxFinal); err != nil {
		t.Fatal(err)
	}
}
