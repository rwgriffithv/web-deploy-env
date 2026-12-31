package jobs

import (
	"context"
	"errors"
	"fmt"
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
	policy  *settings.Store
	storage *storage.FileStorage
	engine  *fakeEngine
	ctx     context.Context
	cancel  context.CancelFunc
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := testdb.DSN(t)
	dir := t.TempDir()
	fileStorage := storage.New(filepath.Join(dir, "media", "data"), filepath.Join(dir, "media", "tmp"))
	if err := fileStorage.Init(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), store.DBConfig{URL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy, err := settings.New(context.Background(), db, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(policy.Close)
	engine := &fakeEngine{}
	runner := New(Deps{
		DB: db, Storage: fileStorage, Engine: engine, Settings: policy,
		PollInterval: 5 * time.Millisecond,
	})
	return &fixture{runner: runner, db: db, policy: policy, storage: fileStorage, engine: engine}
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

func derivativeRowsFor(plans []derivatives.PlanRow, variants ...string) []store.NewDerivative {
	all := derivativeRows(plans)
	if len(variants) == 0 {
		return all
	}
	wanted := map[string]bool{}
	for _, variant := range variants {
		wanted[variant] = true
	}
	filtered := make([]store.NewDerivative, 0, len(all))
	for _, row := range all {
		if wanted[row.Variant] {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

const (
	testHash  = "7777777777777777777777777777777777777777777777777777777777777777"
	testAsset = "7878787878787878787878787878787878787878787878787878787878787878"
)

func (f *fixture) insertVideo(t *testing.T, hash, asset string, rows []store.NewDerivative) {
	t.Helper()
	rel, err := f.storage.OriginalTokenPath(hash, "mp4", "original-token-"+hash[:16])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: hash, Mime: "video/mp4", Ext: "mp4", Size: 10,
			Kind: store.KindVideo, OriginalPath: rel,
		},
		Asset:       store.NewAsset{ID: asset, BlobID: hash, OriginalName: "clip.mp4", Visibility: store.VisibilityPublic},
		Transcodes:  rows,
		QueueLimits: map[string]int{"video": 100, "audio": 100},
	}); err != nil {
		t.Fatal(err)
	}
	writeOriginal(t, f.storage, rel)
}

func (f *fixture) insertAudio(t *testing.T, hash, asset string, rows []store.NewDerivative) {
	t.Helper()
	rel, err := f.storage.OriginalTokenPath(hash, "wav", "original-token-"+hash[:16])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: hash, Mime: "audio/wav", Ext: "wav", Size: 10,
			Kind: store.KindAudio, OriginalPath: rel,
		},
		Asset:       store.NewAsset{ID: asset, BlobID: hash, OriginalName: "sound.wav", Visibility: store.VisibilityPublic},
		Transcodes:  rows,
		QueueLimits: map[string]int{"audio": 100},
	}); err != nil {
		t.Fatal(err)
	}
	writeOriginal(t, f.storage, rel)
}

func writeOriginal(t *testing.T, fileStorage *storage.FileStorage, rel string) {
	t.Helper()
	path, err := fileStorage.AbsDataPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("source"), 0o640); err != nil {
		t.Fatal(err)
	}
}

func waitForDerivative(
	t *testing.T,
	db *store.Store,
	blobID, variant, format string,
	timeout time.Duration,
	match func(*store.DerivativeRow) bool,
) *store.DerivativeRow {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last *store.DerivativeRow
	for {
		row, err := db.GetDerivative(context.Background(), blobID, variant, format)
		if err != nil {
			t.Fatal(err)
		}
		last = row
		if row != nil && match(row) {
			return row
		}
		if time.Now().After(deadline) {
			t.Fatalf("derivative %s/%s = %+v, condition not met", variant, format, last)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertPublishedTokenPath(
	t *testing.T,
	fileStorage *storage.FileStorage,
	row *store.DerivativeRow,
	hash, variant, format string,
) string {
	t.Helper()
	if row.PublishedPath == nil || *row.PublishedPath == "" {
		t.Fatalf("ready derivative %s/%s missing published path: %+v", variant, format, row)
	}
	if row.StagedPath != nil {
		t.Fatalf("ready derivative %s/%s retained staged path: %+v", variant, format, row)
	}
	rel := *row.PublishedPath
	prefix := "derivatives/" + hash[:2] + "/" + hash[2:4] + "/" + hash + "/" + variant + "." + format + "."
	if !strings.HasPrefix(rel, prefix) || strings.HasSuffix(rel, ".staged") {
		t.Fatalf("published path %q is not a token-unique derivative path with prefix %q", rel, prefix)
	}
	token := strings.TrimPrefix(rel, prefix)
	if token == "" || strings.Contains(token, "/") {
		t.Fatalf("published path %q has invalid token suffix %q", rel, token)
	}
	absolute, err := fileStorage.AbsDataPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	if !fileStorage.Exists(absolute) {
		t.Fatalf("missing published derivative file: %s", absolute)
	}
	return absolute
}

func assertNoDerivativeFilesForHash(t *testing.T, fileStorage *storage.FileStorage, hash string) {
	t.Helper()
	err := fileStorage.WalkStoredFiles(context.Background(), func(file storage.StoredFile) error {
		if file.Derivative && strings.Contains(file.RelPath, hash) {
			t.Fatalf("unexpected derivative file for %s: %s", hash, file.RelPath)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRunnerProcessesVideoAndAudio(t *testing.T) {
	f := newFixture(t)
	videoHash := testHash
	audioHash := "8888888888888888888888888888888888888888888888888888888888888888"
	audioAsset := "8989898989898989898989898989898989898989898989898989898989898989"
	f.insertVideo(t, videoHash, testAsset, derivativeRowsFor(derivatives.VideoPlans(true), "h264"))
	f.insertAudio(t, audioHash, audioAsset, derivativeRowsFor(derivatives.AudioPlans(), "aac"))
	f.start(t)

	videoRow := waitForDerivative(t, f.db, videoHash, "h264", "mp4", 3*time.Second,
		func(row *store.DerivativeRow) bool { return row.Status == "ready" })
	audioRow := waitForDerivative(t, f.db, audioHash, "aac", "m4a", 3*time.Second,
		func(row *store.DerivativeRow) bool { return row.Status == "ready" })

	calls := f.engine.callList()
	foundVideo := false
	for _, call := range calls {
		if call == "video:h264" {
			foundVideo = true
		}
	}
	foundAudio := false
	for _, call := range calls {
		if call == "audio:aac" {
			foundAudio = true
		}
	}
	if !foundVideo || !foundAudio {
		t.Fatalf("transcode calls = %v", calls)
	}

	for _, expected := range []struct {
		hash, variant, format, role, mime string
		row                               *store.DerivativeRow
	}{
		{videoHash, "h264", "mp4", "video", "video/mp4", videoRow},
		{audioHash, "aac", "m4a", "audio", "audio/mp4", audioRow},
	} {
		row := expected.row
		if row.Status != "ready" || row.Role != expected.role || row.Mime != expected.mime ||
			row.Attempts != 1 || row.Size == nil || *row.Size == 0 ||
			row.DurationMs == nil || *row.DurationMs != 2000 || row.ClaimToken != nil ||
			row.ClaimOwner != nil || row.LeaseExpiresAt != nil {
			t.Fatalf("ready derivative %s/%s = %+v", expected.variant, expected.format, row)
		}
		assertPublishedTokenPath(t, f.storage, row, expected.hash, expected.variant, expected.format)
	}
	if videoRow.Width == nil || *videoRow.Width != 640 || videoRow.Height == nil || *videoRow.Height != 360 ||
		videoRow.AudioCodec == nil || *videoRow.AudioCodec != "aac" {
		t.Fatalf("h264 metadata = %+v", videoRow)
	}
}

func TestRunnerRecordsFailureForRetryWithoutPublishing(t *testing.T) {
	f := newFixture(t)
	f.engine.failVideo = errors.New("encoder failed")
	f.insertVideo(t, testHash, testAsset, derivativeRowsFor(derivatives.VideoPlans(true), "h264"))
	f.start(t)

	row := waitForDerivative(t, f.db, testHash, "h264", "mp4", 3*time.Second,
		func(row *store.DerivativeRow) bool {
			return row.Status == "pending" && row.LastError != nil
		})
	if row.Attempts != 1 || row.LastError == nil || !strings.Contains(*row.LastError, "encoder failed") {
		t.Fatalf("failed row = %+v", row)
	}
	if row.ClaimToken != nil || row.ClaimOwner != nil || row.StagedPath != nil ||
		row.PublishedPath != nil || row.FailedAt != nil {
		t.Fatalf("retryable failed row retained claim state: %+v", row)
	}
	assertNoDerivativeFilesForHash(t, f.storage, testHash)
}

func TestRunnerRecoversPanicAndRecordsFailure(t *testing.T) {
	f := newFixture(t)
	f.engine.panicAV1 = true
	f.insertVideo(t, testHash, testAsset, derivativeRowsFor(derivatives.VideoPlans(true), "av1"))
	f.start(t)

	row := waitForDerivative(t, f.db, testHash, "av1", "webm", 3*time.Second,
		func(row *store.DerivativeRow) bool {
			return row.Status == "pending" && row.LastError != nil
		})
	if row.Attempts != 1 || row.LastError == nil || !strings.Contains(*row.LastError, "panic") {
		t.Fatalf("panicked row = %+v", row)
	}
	if row.ClaimToken != nil || row.FailedAt != nil {
		t.Fatalf("panicked row retained claim state: %+v", row)
	}
	assertNoDerivativeFilesForHash(t, f.storage, testHash)
}

func TestRunnerShutdownLeavesLeaseForExpiryReclaim(t *testing.T) {
	f := newFixture(t)
	f.engine.block = true
	f.engine.started = make(chan string, 4)
	f.insertVideo(t, testHash, testAsset, derivativeRowsFor(derivatives.VideoPlans(true), "h264"))

	ctx, cancel := context.WithCancel(context.Background())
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
	cancel()

	interrupted, err := f.db.GetDerivative(context.Background(), testHash, "h264", "mp4")
	if err != nil || interrupted == nil {
		t.Fatalf("interrupted row = %+v, %v", interrupted, err)
	}
	if interrupted.Status != "running" || interrupted.Attempts != 1 ||
		interrupted.ClaimToken == nil || *interrupted.ClaimToken == "" ||
		interrupted.StagedPath == nil || interrupted.PublishedPath == nil ||
		interrupted.LeaseExpiresAt == nil || interrupted.FailedAt != nil {
		t.Fatalf("interrupted row = %+v", interrupted)
	}
	staleToken := *interrupted.ClaimToken
	stalePublished := *interrupted.PublishedPath
	stagedAbs, err := f.storage.AbsDataPath(*interrupted.StagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if f.storage.Exists(stagedAbs) {
		t.Fatalf("interrupted job left staged file: %s", stagedAbs)
	}

	// Expire the durable lease, simulating elapsed DB time for a restarting owner.
	if _, err := f.db.DB().ExecContext(context.Background(),
		`UPDATE derivatives SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`,
		interrupted.ID,
	); err != nil {
		t.Fatal(err)
	}

	f.engine.block = false
	restartCtx, cancelRestart := context.WithCancel(context.Background())
	if err := f.runner.Start(restartCtx); err != nil {
		t.Fatal(err)
	}
	ready := waitForDerivative(t, f.db, testHash, "h264", "mp4", 3*time.Second,
		func(row *store.DerivativeRow) bool { return row.Status == "ready" })
	if ready.Attempts != 2 {
		t.Fatalf("reclaimed attempts = %d, want 2", ready.Attempts)
	}
	if ready.ClaimToken != nil || ready.StagedPath != nil || ready.PublishedPath == nil {
		t.Fatalf("reclaimed ready row = %+v", ready)
	}
	if *ready.PublishedPath == stalePublished {
		t.Fatalf("reclaimed row reused stale token path %q", stalePublished)
	}
	assertPublishedTokenPath(t, f.storage, ready, testHash, "h264", "mp4")
	if ready.ClaimOwner == nil && staleToken == "" {
		t.Fatal("test setup lost claim tokens")
	}
	cancelRestart()
	shutdownCtx, cancelShutdown = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	if err := f.runner.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
}

func TestClaimDerivativePriorityAndTokenReservations(t *testing.T) {
	f := newFixture(t)
	audioHash := "8989898989898989898989898989898989898989898989898989898989898989"
	audioAsset := "9999999999999999999999999999999999999999999999999999999999999999"
	f.insertVideo(t, testHash, testAsset, derivativeRows(derivatives.VideoPlans(true)))
	f.insertAudio(t, audioHash, audioAsset, derivativeRows(derivatives.AudioPlans()))
	pathFn := func(blobID, claimToken, variant, format string) (string, string, error) {
		return f.storage.DerivativeTokenPaths(blobID, variant, format, claimToken)
	}
	ctx := context.Background()

	first, err := f.db.ClaimDerivativeForOwner(ctx, "video", MaxAttempts, "owner-a", ClaimLeaseTTL, pathFn)
	if err != nil || first == nil {
		t.Fatalf("first video claim = %+v, %v", first, err)
	}
	second, err := f.db.ClaimDerivativeForOwner(ctx, "video", MaxAttempts, "owner-a", ClaimLeaseTTL, pathFn)
	if err != nil || second == nil {
		t.Fatalf("second video claim = %+v, %v", second, err)
	}
	third, err := f.db.ClaimDerivativeForOwner(ctx, "video", MaxAttempts, "owner-a", ClaimLeaseTTL, pathFn)
	if err != nil || third != nil {
		t.Fatalf("third video claim = %+v, %v", third, err)
	}
	if first.Variant != "h264" || second.Variant != "av1" {
		t.Fatalf("video claim priority = %s then %s", first.Variant, second.Variant)
	}
	if first.Status != "running" || first.Attempts != 1 || first.ClaimToken == nil ||
		first.StagedPath == nil || first.PublishedPath == nil ||
		*first.StagedPath == *first.PublishedPath || !strings.HasSuffix(*first.StagedPath, ".staged") {
		t.Fatalf("first video claim = %+v", first)
	}
	if *first.ClaimToken == *second.ClaimToken || *first.PublishedPath == *second.PublishedPath {
		t.Fatal("distinct claims must reserve distinct token paths")
	}

	firstAudio, err := f.db.ClaimDerivativeForOwner(ctx, "audio", MaxAttempts, "owner-a", ClaimLeaseTTL, pathFn)
	if err != nil || firstAudio == nil {
		t.Fatalf("first audio claim = %+v, %v", firstAudio, err)
	}
	secondAudio, err := f.db.ClaimDerivativeForOwner(ctx, "audio", MaxAttempts, "owner-a", ClaimLeaseTTL, pathFn)
	if err != nil || secondAudio == nil {
		t.Fatalf("second audio claim = %+v, %v", secondAudio, err)
	}
	if firstAudio.Variant != "aac" || secondAudio.Variant != "opus" {
		t.Fatalf("audio claim priority = %s then %s", firstAudio.Variant, secondAudio.Variant)
	}
}

func TestDerivativeClaimAttemptsCapAndStalePublish(t *testing.T) {
	f := newFixture(t)
	f.insertVideo(t, testHash, testAsset, derivativeRowsFor(derivatives.VideoPlans(true), "h264"))
	pathFn := func(blobID, claimToken, variant, format string) (string, string, error) {
		return f.storage.DerivativeTokenPaths(blobID, variant, format, claimToken)
	}
	ctx := context.Background()
	const maxAttempts = 3

	first, err := f.db.ClaimDerivativeForOwner(ctx, "video", maxAttempts, "owner-a", ClaimLeaseTTL, pathFn)
	if err != nil || first == nil || first.Status != "running" || first.Attempts != 1 || first.ClaimToken == nil {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	token1 := *first.ClaimToken
	path1 := *first.PublishedPath
	live, err := f.db.ClaimDerivativeForOwner(ctx, "video", maxAttempts, "owner-b", ClaimLeaseTTL, pathFn)
	if err != nil || live != nil {
		t.Fatalf("live-lease claim = %+v, %v", live, err)
	}

	terminal, err := f.db.FailDerivativeClaim(ctx, first.ID, token1, "first failure", maxAttempts)
	if err != nil || terminal {
		t.Fatalf("first failure terminal=%v err=%v", terminal, err)
	}
	failedRow, err := f.db.GetDerivative(ctx, testHash, "h264", "mp4")
	if err != nil || failedRow == nil || failedRow.Status != "pending" || failedRow.Attempts != 1 ||
		failedRow.LastError == nil || *failedRow.LastError != "first failure" ||
		failedRow.FailedAt != nil || failedRow.ClaimToken != nil || failedRow.StagedPath != nil ||
		failedRow.PublishedPath != nil {
		t.Fatalf("retryable failed row = %+v, %v", failedRow, err)
	}

	// Skip the deterministic retry backoff without waiting wall-clock time.
	if _, err := f.db.DB().ExecContext(ctx,
		`UPDATE derivatives SET updated_at = clock_timestamp() - interval '1 hour' WHERE id = $1`,
		first.ID,
	); err != nil {
		t.Fatal(err)
	}
	second, err := f.db.ClaimDerivativeForOwner(ctx, "video", maxAttempts, "owner-a", ClaimLeaseTTL, pathFn)
	if err != nil || second == nil || second.Status != "running" || second.Attempts != 2 || second.ClaimToken == nil {
		t.Fatalf("second claim = %+v, %v", second, err)
	}
	token2 := *second.ClaimToken
	if token2 == token1 || *second.PublishedPath == path1 {
		t.Fatal("second claim reused a prior token path")
	}

	// A stale owner cannot fail, publish, or overwrite the new claim.
	terminal, err = f.db.FailDerivativeClaim(ctx, first.ID, token1, "stale failure", maxAttempts)
	if err != nil || terminal {
		t.Fatalf("stale failure terminal=%v err=%v", terminal, err)
	}
	err = f.db.MarkDerivativeReady(ctx, store.MarkDerivativeReadyRequest{
		ID: first.ID, BlobID: testHash, ClaimToken: token1, Mime: "video/mp4", Size: 1,
	})
	if !errors.Is(err, store.ErrDerivativeClaimLost) {
		t.Fatalf("stale mark ready error = %v", err)
	}
	current, _ := f.db.GetDerivative(ctx, testHash, "h264", "mp4")
	if current == nil || current.Status != "running" || current.ClaimToken == nil || *current.ClaimToken != token2 {
		t.Fatalf("stale owner mutated current row: %+v", current)
	}

	// Expire the live lease and rotate to a third attempt.
	if _, err := f.db.DB().ExecContext(ctx,
		`UPDATE derivatives SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1 AND claim_token = $2`,
		first.ID, token2,
	); err != nil {
		t.Fatal(err)
	}
	third, err := f.db.ClaimDerivativeForOwner(ctx, "video", maxAttempts, "owner-b", ClaimLeaseTTL, pathFn)
	if err != nil || third == nil || third.Status != "running" || third.Attempts != 3 || third.ClaimToken == nil {
		t.Fatalf("third claim = %+v, %v", third, err)
	}
	token3 := *third.ClaimToken
	if token3 == token2 || *third.PublishedPath == *second.PublishedPath {
		t.Fatal("takeover reused expired claim token path")
	}
	err = f.db.MarkDerivativeReady(ctx, store.MarkDerivativeReadyRequest{
		ID: first.ID, BlobID: testHash, ClaimToken: token2, Mime: "video/mp4", Size: 1,
	})
	if !errors.Is(err, store.ErrDerivativeClaimLost) {
		t.Fatalf("takeover stale mark ready error = %v", err)
	}
	terminal, err = f.db.FailDerivativeClaim(ctx, first.ID, token3, "final failure", maxAttempts)
	if err != nil || !terminal {
		t.Fatalf("terminal failure terminal=%v err=%v", terminal, err)
	}
	final, err := f.db.GetDerivative(ctx, testHash, "h264", "mp4")
	if err != nil || final == nil || final.Status != "failed" || final.Attempts != 3 ||
		final.LastError == nil || *final.LastError != "final failure" || final.FailedAt == nil ||
		final.ClaimToken != nil || final.StagedPath != nil || final.PublishedPath != nil {
		t.Fatalf("terminal failed row = %+v, %v", final, err)
	}
	if claimed, err := f.db.ClaimDerivativeForOwner(ctx, "video", maxAttempts, "owner-c", ClaimLeaseTTL, pathFn); err != nil || claimed != nil {
		t.Fatalf("terminal row reclaim = %+v, %v", claimed, err)
	}
	_ = fmt.Sprintf
}
