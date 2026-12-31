package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/store"
)

func (e *env) insertVideoFixture(t *testing.T, assetID, blobID string, visibility store.Visibility) {
	t.Helper()
	width, height := 1280, 720
	duration := int64(5000)
	posterWidth, posterHeight := 640, 360
	posterSize := int64(10)
	plans := derivatives.VideoPlans(true)
	rows := make([]store.NewDerivative, 0, len(plans)+3)
	for _, plan := range plans {
		rows = append(rows, store.NewDerivative{
			Variant: plan.Variant, Format: plan.Format, Role: string(plan.Role),
			Status: string(plan.Status), Mime: plan.Mime,
			VideoCodec: plan.VideoCodec, AudioCodec: plan.AudioCodec,
		})
	}
	posterFiles := map[string]string{}
	for _, format := range derivatives.ImageFormats {
		size := posterSize
		_, published, err := e.server.storage.DerivativeTokenPaths(
			blobID, "poster", string(format), fmt.Sprintf("postertoken%s", format),
		)
		if err != nil {
			t.Fatal(err)
		}
		posterFiles[string(format)] = published
		rows = append(rows, store.NewDerivative{
			Variant: "poster", Format: string(format), Role: "poster", Status: "ready",
			Mime: derivatives.ImageMIME(format), Width: &posterWidth, Height: &posterHeight,
			DurationMs: &duration, Size: &size, PublishedPath: &published,
		})
	}
	originalRel, err := e.server.storage.OriginalTokenPath(blobID, "mp4", "originaltoken1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.server.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: blobID, Mime: "video/mp4", Ext: "mp4", Size: 1000, Kind: store.KindVideo,
			Width: &width, Height: &height, DurationMs: &duration, OriginalPath: originalRel,
		},
		Asset: store.NewAsset{
			ID: assetID, BlobID: blobID, OriginalName: "clip.mp4", Visibility: visibility,
		},
		Transcodes: rows[:2],
		Posters:    rows[2:],
	}); err != nil {
		t.Fatal(err)
	}
	original, err := e.server.storage.AbsDataPath(originalRel)
	if err != nil {
		t.Fatal(err)
	}
	e.writeStored(t, original, []byte("video-source"))
	for format, rel := range posterFiles {
		path, err := e.server.storage.AbsDataPath(rel)
		if err != nil {
			t.Fatal(err)
		}
		e.writeStored(t, path, []byte("poster-"+format))
	}
}

func (e *env) publishReady(t *testing.T, blobID, variant, format, mime string) store.DerivativeRow {
	t.Helper()
	ctx := context.Background()
	claimed, err := e.server.db.ClaimDerivativeForOwner(
		ctx, "video", 3, "httpapi-test", time.Minute,
		func(blobID, claimToken, v, f string) (string, string, error) {
			return e.server.storage.DerivativeTokenPaths(blobID, v, f, claimToken)
		},
	)
	if err != nil || claimed == nil {
		t.Fatalf("claim %s/%s = %+v, %v", variant, format, claimed, err)
	}
	if claimed.Variant != variant || claimed.Format != format {
		t.Fatalf("claimed %s/%s, want %s/%s", claimed.Variant, claimed.Format, variant, format)
	}
	if claimed.StagedPath == nil || claimed.PublishedPath == nil || claimed.ClaimToken == nil {
		t.Fatalf("claimed paths missing: %+v", claimed)
	}
	stagedAbs, err := e.server.storage.AbsDataPath(*claimed.StagedPath)
	if err != nil {
		t.Fatal(err)
	}
	publishedAbs, err := e.server.storage.AbsDataPath(*claimed.PublishedPath)
	if err != nil {
		t.Fatal(err)
	}
	e.writeStored(t, stagedAbs, []byte("encoded-"+variant))
	if err := e.server.storage.PublishStaged(stagedAbs, publishedAbs); err != nil {
		t.Fatal(err)
	}
	width, height := 1280, 720
	duration := int64(5000)
	size := int64(1234)
	if err := e.server.db.MarkDerivativeReady(ctx, store.MarkDerivativeReadyRequest{
		ID: claimed.ID, BlobID: blobID, ClaimToken: *claimed.ClaimToken,
		Mime: mime, Width: &width, Height: &height, DurationMs: &duration, Size: size,
	}); err != nil {
		t.Fatal(err)
	}
	row, err := e.server.db.GetDerivative(ctx, blobID, variant, format)
	if err != nil || row == nil || row.Status != "ready" {
		t.Fatalf("published row = %+v, %v", row, err)
	}
	return *row
}

func TestManifestSingleAndDerivativeReads(t *testing.T) {
	e := newEnv(t)
	assetID := strings.Repeat("a1", 32)
	blobID := strings.Repeat("b2", 32)
	e.insertVideoFixture(t, assetID, blobID, store.VisibilityPrivate)
	e.referenceAsset(t, assetID)

	// A public asset sharing the same blob exercises public derivative reads.
	publicAssetID := strings.Repeat("c3", 32)
	if _, err := e.server.db.AdmitIngest(context.Background(), store.IngestRequest{
		Blob: store.NewBlob{
			ID: blobID, Mime: "video/mp4", Ext: "mp4", Size: 1000, Kind: store.KindVideo,
		},
		Asset: store.NewAsset{
			ID: publicAssetID, BlobID: blobID, OriginalName: "public.mp4", Visibility: store.VisibilityPublic,
		},
	}); err != nil {
		t.Fatal(err)
	}
	e.referenceAs(t, "public", publicAssetID)

	// Pending and failed derivatives are not readable and never cache.
	response, _ := e.request(t, http.MethodGet, "/media/public/"+publicAssetID+"/h264.mp4", nil, nil)
	if response.StatusCode != http.StatusNotFound || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("pending public derivative = %d cache=%q", response.StatusCode, response.Header.Get("Cache-Control"))
	}
	response, payload := e.request(t, http.MethodGet, privatePath(assetID, "av1.webm", e.readAssetToken(assetID, "")), nil, nil)
	if response.StatusCode != http.StatusNotFound || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("pending private derivative = %d %s", response.StatusCode, payload)
	}

	// Publish h264 ready with a stored MIME authority.
	e.publishReady(t, blobID, "h264", "mp4", "video/mp4")
	response, payload = e.request(t, http.MethodGet, privatePath(assetID, "h264.mp4", e.readAssetToken(assetID, "")), nil, nil)
	if response.StatusCode != http.StatusOK || string(payload) != "encoded-h264" {
		t.Fatalf("ready private derivative = %d %q", response.StatusCode, payload)
	}
	if response.Header.Get("Content-Type") != "video/mp4" || response.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("derivative headers = %v", response.Header)
	}
	response, payload = e.request(t, http.MethodGet, "/media/public/"+publicAssetID+"/h264.mp4",
		map[string]string{"Range": "bytes=0-6"}, nil)
	if response.StatusCode != http.StatusPartialContent || string(payload) != "encoded" ||
		response.Header.Get("Content-Type") != "video/mp4" ||
		response.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("ready public derivative = %d %q headers=%v", response.StatusCode, payload, response.Header)
	}
	response, _ = e.request(t, http.MethodGet, "/media/public/"+publicAssetID+"/h264.mp4",
		map[string]string{"Range": "bytes=100-200"}, nil)
	if response.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("unsatisfiable range = %d", response.StatusCode)
	}
	// One asset capability without a file claim covers every file.
	if response, _ := e.request(t, http.MethodGet, privatePath(assetID, "poster.webp", e.readAssetToken(assetID, "")), nil, nil); response.StatusCode != http.StatusOK {
		t.Fatalf("poster with asset capability = %d", response.StatusCode)
	}
	if response, _ := e.request(t, http.MethodGet, "/media/public/"+assetID+"/h264.mp4", nil, nil); response.StatusCode != http.StatusNotFound {
		t.Fatalf("private derivative public read = %d", response.StatusCode)
	}
	// Missing/wrong file claims fail scope before the 404.
	response, payload = e.request(t, http.MethodGet,
		privatePath(assetID, "h264.mp4", e.readAssetToken(assetID, "poster.webp")), nil, nil)
	if response.StatusCode != http.StatusForbidden || decode(t, payload)["error"] != "capability_scope" {
		t.Fatalf("mismatched file claim = %d %s", response.StatusCode, payload)
	}
	// Invalid and non-planned derivative names are 404 no-store.
	for _, file := range []string{"sm.webp", "poster.gif", "original.txt", "..%2Fevil.mp4", "av1.mp4"} {
		response, _ := e.request(t, http.MethodGet, privatePath(assetID, file, e.readAssetToken(assetID, "")), nil, nil)
		if response.StatusCode != http.StatusNotFound || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("invalid file %q = %d cache=%q", file, response.StatusCode, response.Header.Get("Cache-Control"))
		}
	}

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/manifests/"+assetID, nil)
	if response.StatusCode != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("manifest = %d cache=%q %s", response.StatusCode, response.Header.Get("Cache-Control"), payload)
	}
	manifest := decode(t, payload)
	if manifest["assetId"] != assetID || manifest["blobId"] != blobID || manifest["kind"] != "video" {
		t.Fatalf("manifest common = %v", manifest)
	}
	poster := manifest["poster"].(map[string]any)
	posterFormats := poster["formats"].([]any)
	if len(posterFormats) != 3 {
		t.Fatalf("poster formats = %v", posterFormats)
	}
	for index, expected := range []string{"avif", "webp", "jpg"} {
		formatSet := posterFormats[index].(map[string]any)
		if formatSet["format"] != expected ||
			formatSet["mime"] != derivatives.ImageMIME(derivatives.ImageFormat(expected)) {
			t.Fatalf("poster format[%d] = %v", index, formatSet)
		}
		entry := formatSet["files"].([]any)[0].(map[string]any)
		if entry["file"] != "poster."+expected || entry["width"] != float64(640) || entry["height"] != float64(360) || entry["size"] == nil {
			t.Fatalf("poster entry[%d] = %v", index, entry)
		}
	}
	video := manifest["video"].([]any)
	if len(video) != 2 {
		t.Fatalf("video entries = %v", video)
	}
	av1 := video[0].(map[string]any)
	h264 := video[1].(map[string]any)
	if av1["variant"] != "av1" || av1["file"] != "av1.webm" || av1["mime"] != "video/webm" ||
		av1["status"] != "pending" || av1["size"] != nil || av1["audioCodec"] != "opus" {
		t.Fatalf("av1 manifest = %v", av1)
	}
	if h264["variant"] != "h264" || h264["file"] != "h264.mp4" || h264["mime"] != "video/mp4" ||
		h264["status"] != "ready" || h264["size"] != float64(1234) ||
		h264["width"] != float64(1280) || h264["height"] != float64(720) ||
		h264["durationMs"] != float64(5000) || h264["audioCodec"] != "aac" {
		t.Fatalf("h264 manifest = %v", h264)
	}

	// Missing / malformed manifest asset ids are no-store 404s.
	for _, path := range []string{
		"/media/api/v1/manifests/" + strings.Repeat("0", 64),
		"/media/api/v1/manifests/not-a-hash",
	} {
		response, _ := e.api(t, http.MethodGet, path, nil)
		if response.StatusCode != http.StatusNotFound || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s = %d cache=%q", path, response.StatusCode, response.Header.Get("Cache-Control"))
		}
	}
}

func TestManifestImagePlanAndLazySizes(t *testing.T) {
	e := newEnv(t)
	response, payload := e.upload(t, testPNG(t), "image/png", "dot.png", "public", "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", response.StatusCode, payload)
	}
	assetID := decode(t, payload)["id"].(string)
	e.referenceAsset(t, assetID)

	response, payload = e.api(t, http.MethodGet, "/media/api/v1/manifests/"+assetID, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("manifest = %d %s", response.StatusCode, payload)
	}
	manifest := decode(t, payload)
	image := manifest["image"].(map[string]any)
	formats := image["formats"].([]any)
	if len(formats) != 3 {
		t.Fatalf("formats = %v", formats)
	}
	// A 1x1 source caps every configured width to 1, keeping the first configured target.
	for index, expected := range []string{"avif", "webp", "jpg"} {
		formatSet := formats[index].(map[string]any)
		files := formatSet["files"].([]any)
		if len(files) != 1 {
			t.Fatalf("%s files = %v", expected, files)
		}
		entry := files[0].(map[string]any)
		if entry["file"] != "thumb."+expected || entry["width"] != float64(1) || entry["height"] != float64(1) || entry["size"] != nil {
			t.Fatalf("planned entry = %v", entry)
		}
	}

	// Reading one image derivative lazily materializes only that format's size.
	response, body := e.request(t, http.MethodGet, "/media/public/"+assetID+"/thumb.jpg", nil, nil)
	if response.StatusCode != http.StatusOK || len(body) == 0 {
		t.Fatalf("lazy jpg = %d len=%d", response.StatusCode, len(body))
	}
	if response.Header.Get("Content-Type") != "image/jpeg" ||
		response.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("lazy headers = %v", response.Header)
	}
	response, payload = e.api(t, http.MethodGet, "/media/api/v1/manifests/"+assetID, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("manifest after lazy = %d", response.StatusCode)
	}
	formats = decode(t, payload)["image"].(map[string]any)["formats"].([]any)
	avifSize := formats[0].(map[string]any)["files"].([]any)[0].(map[string]any)["size"]
	webpSize := formats[1].(map[string]any)["files"].([]any)[0].(map[string]any)["size"]
	jpgSize := formats[2].(map[string]any)["files"].([]any)[0].(map[string]any)["size"]
	if avifSize != nil || webpSize != nil || jpgSize == nil || jpgSize.(float64) <= 0 {
		t.Fatalf("sizes after lazy = avif %v webp %v jpg %v", avifSize, webpSize, jpgSize)
	}

	// Width-dropped variants and poster names are not permitted for images.
	for _, file := range []string{"sm.jpg", "poster.webp", "thumb.gif"} {
		response, _ := e.request(t, http.MethodGet, "/media/public/"+assetID+"/"+file, nil, nil)
		if response.StatusCode != http.StatusNotFound || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("dropped image file %q = %d cache=%q", file, response.StatusCode, response.Header.Get("Cache-Control"))
		}
	}
}

func TestManifestBatchValidationDedupeAndOrder(t *testing.T) {
	e := newEnv(t)
	firstID := strings.Repeat("11", 32)
	secondID := strings.Repeat("22", 32)
	docResponse, docPayload := e.upload(t, samplePDF, "application/pdf", "doc.pdf", "public", "")
	if docResponse.StatusCode != http.StatusOK {
		t.Fatalf("doc upload = %d %s", docResponse.StatusCode, docPayload)
	}
	docID := decode(t, docPayload)["id"].(string)
	e.insertVideoFixture(t, firstID, strings.Repeat("33", 32), store.VisibilityPublic)
	e.insertVideoFixture(t, secondID, strings.Repeat("44", 32), store.VisibilityPublic)

	post := func(body string) (*http.Response, []byte) {
		return e.api(t, http.MethodPost, "/media/api/v1/manifests", []byte(body))
	}
	missingID := strings.Repeat("55", 32)
	response, payload := post(`{"assetIds":["` + secondID + `","` + missingID + `","` + docID + `","` + secondID + `"]}`)
	if response.StatusCode != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("batch = %d cache=%q %s", response.StatusCode, response.Header.Get("Cache-Control"), payload)
	}
	items := decode(t, payload)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v", items)
	}
	if items[0].(map[string]any)["assetId"] != secondID || items[1].(map[string]any)["assetId"] != docID {
		t.Fatalf("batch order = %v", items)
	}
	doc := items[1].(map[string]any)
	if doc["kind"] != "document" || doc["image"] != nil || doc["video"] != nil || doc["audio"] != nil || doc["poster"] != nil {
		t.Fatalf("document manifest = %v", doc)
	}

	tooMany := make([]string, 257)
	for i := range tooMany {
		tooMany[i] = `"` + strings.Repeat("a", 64) + `"`
	}
	invalidBodies := []string{
		``,
		`{}`,
		`{"assetIds":[]}`,
		`{"assetIds":"` + docID + `"}`,
		`{"assetIds":["bad"]}`,
		`{"assetIds":["` + docID + `", 5]}`,
		`{"assetIds":["` + docID + `"]} trailing`,
		`{"assetIds":[` + strings.Join(tooMany, ",") + `]}`,
	}
	for _, body := range invalidBodies {
		response, payload := post(body)
		if response.StatusCode != http.StatusBadRequest || decode(t, payload)["error"] != "invalid_request_body" {
			t.Fatalf("invalid batch body %.40q = %d %s", body, response.StatusCode, payload)
		}
	}

	// One valid id is allowed.
	response, payload = post(`{"assetIds":["` + docID + `"]}`)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("single batch = %d %s", response.StatusCode, payload)
	}
	encoded, _ := json.Marshal(decode(t, payload))
	if !strings.Contains(string(encoded), docID) {
		t.Fatalf("single batch payload = %s", payload)
	}
}
