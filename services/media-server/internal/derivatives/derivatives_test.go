package derivatives

import (
	"reflect"
	"testing"
)

func TestEffectiveVariantsCapsDedupesAndSorts(t *testing.T) {
	variants := []Variant{{Name: "thumb", Width: 256}, {Name: "sm", Width: 640}, {Name: "md", Width: 1280}, {Name: "lg", Width: 1920}}
	got := EffectiveVariants(variants, 1000, 500)
	want := []EffectiveVariant{
		{Name: "thumb", Width: 256, Height: 128},
		{Name: "sm", Width: 640, Height: 320},
		{Name: "md", Width: 1000, Height: 500},
		// lg caps to 1000 too and is dropped because md already claimed 1000.
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("effective = %+v, want %+v", got, want)
	}

	deduped := EffectiveVariants([]Variant{{Name: "a", Width: 200}, {Name: "b", Width: 200}}, 1000, 1000)
	if len(deduped) != 1 || deduped[0].Name != "a" {
		t.Fatalf("first configured target must win: %+v", deduped)
	}
	if height := EffectiveVariants([]Variant{{Name: "a", Width: 1}}, 1000, 1)[0].Height; height != 1 {
		t.Fatalf("height must round to at least 1: %d", height)
	}
	if got := EffectiveVariants(variants, 0, 100); got != nil {
		t.Fatalf("invalid source dims should return nil: %+v", got)
	}
}

func TestParseDerivativeFileAllowlist(t *testing.T) {
	cases := []struct {
		file string
		ok   bool
		role Role
		v    string
		f    string
	}{
		{"poster.avif", true, RolePoster, "poster", "avif"},
		{"poster.jpg", true, RolePoster, "poster", "jpg"},
		{"av1.webm", true, RoleVideo, "av1", "webm"},
		{"h264.mp4", true, RoleVideo, "h264", "mp4"},
		{"opus.opus", true, RoleAudio, "opus", "opus"},
		{"aac.m4a", true, RoleAudio, "aac", "m4a"},
		{"thumb.webp", true, RoleImage, "thumb", "webp"},
		{"sm.jpg", true, RoleImage, "sm", "jpg"},
		{"poster.gif", false, "", "", ""},
		{"poster", false, "", "", ""},
		{"../evil.avif", false, "", "", ""},
		{"Evil.avif", false, "", "", ""},
		{"av1.mp4", false, "", "", ""},
		{"opus.webm", false, "", "", ""},
		{"thumb.jpeg", false, "", "", ""},
	}
	for _, tc := range cases {
		parsed, ok := ParseDerivativeFile(tc.file)
		if ok != tc.ok {
			t.Fatalf("%s ok = %v, want %v", tc.file, ok, tc.ok)
		}
		if ok && (parsed.Role != tc.role || parsed.Variant != tc.v || parsed.Format != tc.f) {
			t.Fatalf("%s parsed = %+v", tc.file, parsed)
		}
	}
}

func TestFormatTablesAndQuality(t *testing.T) {
	if ImageMIME(FormatAVIF) != "image/avif" || ImageMIME(FormatWebP) != "image/webp" || ImageMIME(FormatJPEG) != "image/jpeg" {
		t.Fatal("unexpected image MIME table")
	}
	if QualityFor(FormatAVIF, false) != 55 || QualityFor(FormatAVIF, true) != 60 ||
		QualityFor(FormatWebP, false) != 80 || QualityFor(FormatJPEG, true) != 82 {
		t.Fatal("unexpected quality profile")
	}
	if !DefaultAllowedMime("audio/x-m4a") || !DefaultAllowedMime("application/ogg") || DefaultAllowedMime("image/gif") {
		t.Fatal("default allowlist mismatch")
	}
	if !BlockedInputMime("image/svg+xml") || !BlockedInputMime("image/gif") || BlockedInputMime("image/png") {
		t.Fatal("blocked mime mismatch")
	}
	if CanonicalMime("audio/x-m4a") != "audio/mp4" || CanonicalMime("application/ogg") != "audio/ogg" ||
		CanonicalMime("audio/x-wav") != "audio/wav" {
		t.Fatal("canonical mime mismatch")
	}
	if mime, ext, ok := AudioContainerMime("video/mp4"); !ok || mime != "audio/mp4" || ext != "m4a" {
		t.Fatal("audio container mp4 mapping mismatch")
	}
	if _, _, ok := AudioContainerMime("video/quicktime"); ok {
		t.Fatal("quicktime must not map to audio")
	}
	if ExtensionForMime("audio/ogg") != "ogg" || ExtensionForMime("audio/mp4") != "m4a" || ExtensionForMime("audio/webm") != "weba" {
		t.Fatal("extension table mismatch")
	}
}

func TestBuildManifestImagePlanAndSizes(t *testing.T) {
	width, height := 1000, 500
	asset := ManifestAsset{ID: "a", BlobID: "b", Kind: "image", Width: &width, Height: &height}
	cfg := ManifestConfig{Variants: []Variant{{Name: "md", Width: 1280}, {Name: "thumb", Width: 256}}}
	manifest := BuildManifest(asset, nil, cfg)
	if manifest.Image == nil || len(manifest.Image.Formats) != 3 {
		t.Fatalf("image formats = %+v", manifest.Image)
	}
	if manifest.Image.Formats[0].Format != "avif" || manifest.Image.Formats[1].Format != "webp" ||
		manifest.Image.Formats[2].Format != "jpg" {
		t.Fatalf("format order = %+v", manifest.Image.Formats)
	}
	for _, format := range manifest.Image.Formats {
		if len(format.Files) != 2 || format.Files[0].File != "thumb."+format.Format ||
			format.Files[0].Width != 256 || format.Files[0].Height != 128 ||
			format.Files[1].Width != 1000 || format.Files[1].Height != 500 ||
			format.Files[0].Size != nil || format.Files[1].Size != nil {
			t.Fatalf("planned files = %+v", format.Files)
		}
	}
	size := int64(123)
	rows := []ManifestDerivative{{
		Variant: "thumb", Format: "webp", Role: string(RoleImage), Status: string(StatusReady),
		Mime: "image/webp", Size: &size,
	}}
	manifest = BuildManifest(asset, rows, cfg)
	webp := manifest.Image.Formats[1].Files[0]
	if webp.Size == nil || *webp.Size != 123 {
		t.Fatalf("materialized size = %+v", webp)
	}
	if avif := manifest.Image.Formats[0].Files[0]; avif.Size != nil {
		t.Fatalf("unmaterialized size = %+v", avif)
	}
}

func TestBuildManifestVideoAudioPosterAndDocument(t *testing.T) {
	width, height := 1280, 720
	duration := int64(5000)
	video := BuildManifest(ManifestAsset{
		ID: "v", BlobID: "b", Kind: "video", Width: &width, Height: &height, DurationMs: &duration,
	}, nil, ManifestConfig{PosterWidth: 640})
	if video.Poster == nil || len(video.Poster.Formats) != 3 {
		t.Fatalf("poster set = %+v", video.Poster)
	}
	posterEntry := video.Poster.Formats[0].Files[0]
	if posterEntry.File != "poster.avif" || posterEntry.Width != 640 || posterEntry.Height != 360 || posterEntry.Size != nil {
		t.Fatalf("planned poster = %+v", posterEntry)
	}
	if len(video.Video) != 2 {
		t.Fatalf("video entries = %+v", video.Video)
	}
	if video.Video[0].Variant != "av1" || video.Video[0].File != "av1.webm" ||
		video.Video[0].Mime != "video/webm" || video.Video[0].Status != "pending" ||
		video.Video[1].Variant != "h264" || video.Video[1].File != "h264.mp4" ||
		video.Video[1].Mime != "video/mp4" {
		t.Fatalf("video order = %+v", video.Video)
	}
	audioCodec := "opus"
	readySize := int64(99)
	videoRows := []ManifestDerivative{
		{
			Variant: "av1", Format: "webm", Role: "video", Status: "ready", Mime: "video/webm",
			VideoCodec: ptr("av1"), AudioCodec: &audioCodec, Width: &width, Height: &height,
			DurationMs: &duration, Size: &readySize,
		},
		{Variant: "poster", Format: "avif", Role: "poster", Status: "ready", Mime: "image/avif",
			Width: ptr(640), Height: ptr(360), Size: ptr(int64(44))},
		{Variant: "poster", Format: "jpg", Role: "poster", Status: "failed", Mime: "image/jpeg",
			Width: ptr(640), Height: ptr(360), Size: ptr(int64(22))},
	}
	video = BuildManifest(ManifestAsset{
		ID: "v", BlobID: "b", Kind: "video", Width: &width, Height: &height, DurationMs: &duration,
	}, videoRows, ManifestConfig{PosterWidth: 640})
	if video.Video[0].Status != "ready" || video.Video[0].Size == nil || *video.Video[0].Size != 99 ||
		video.Video[0].AudioCodec == nil || *video.Video[0].AudioCodec != "opus" {
		t.Fatalf("ready video entry = %+v", video.Video[0])
	}
	if video.Video[1].Status != "pending" || video.Video[1].AudioCodec != nil {
		t.Fatalf("pending video entry = %+v", video.Video[1])
	}
	if got := video.Poster.Formats[0].Files[0].Size; got == nil || *got != 44 {
		t.Fatalf("ready poster size = %v", got)
	}
	if got := video.Poster.Formats[2].Files[0].Size; got != nil {
		t.Fatalf("failed poster must not expose size: %v", *got)
	}

	audioManifest := BuildManifest(ManifestAsset{ID: "a", BlobID: "b", Kind: "audio"}, nil, ManifestConfig{})
	if len(audioManifest.Audio) != 2 || audioManifest.Audio[0].File != "opus.opus" ||
		audioManifest.Audio[0].Mime != "audio/ogg" || audioManifest.Audio[0].Codec != "opus" ||
		audioManifest.Audio[1].File != "aac.m4a" || audioManifest.Audio[1].Mime != "audio/mp4" {
		t.Fatalf("audio entries = %+v", audioManifest.Audio)
	}

	// Metadata from rows that are no longer ready must not leak into the
	// manifest (for example after a ready file disappears and is marked failed).
	staleVideo := BuildManifest(ManifestAsset{
		ID: "v", BlobID: "b", Kind: "video", Width: &width, Height: &height, DurationMs: &duration,
	}, []ManifestDerivative{{
		Variant: "av1", Format: "webm", Role: "video", Status: "failed", Mime: "video/webm",
		VideoCodec: ptr("av1"), AudioCodec: &audioCodec, Width: &width, Height: &height,
		DurationMs: &duration, Size: &readySize,
	}}, ManifestConfig{PosterWidth: 640})
	if entry := staleVideo.Video[0]; entry.Status != "failed" || entry.Width != nil ||
		entry.Height != nil || entry.DurationMs != nil || entry.Size != nil {
		t.Fatalf("failed video entry exposed output metadata: %+v", entry)
	}
	staleAudio := BuildManifest(ManifestAsset{ID: "a", BlobID: "b", Kind: "audio"}, []ManifestDerivative{{
		Variant: "opus", Format: "opus", Role: "audio", Status: "failed", Mime: "audio/ogg",
		AudioCodec: ptr("opus"), DurationMs: &duration, Size: &readySize,
	}}, ManifestConfig{})
	if entry := staleAudio.Audio[0]; entry.Status != "failed" || entry.DurationMs != nil || entry.Size != nil {
		t.Fatalf("failed audio entry exposed output metadata: %+v", entry)
	}

	doc := BuildManifest(ManifestAsset{ID: "d", BlobID: "b", Kind: "document", Mime: "application/pdf", Ext: "pdf"}, nil, ManifestConfig{})
	if doc.Image != nil || doc.Poster != nil || doc.Video != nil || doc.Audio != nil {
		t.Fatalf("document manifest must carry common metadata only: %+v", doc)
	}
}

func ptr[T any](value T) *T { return &value }

func TestPosterWidthFallbackForVideo(t *testing.T) {
	width, height := 1000, 1000
	manifest := BuildManifest(ManifestAsset{
		ID: "v", BlobID: "b", Kind: "video", Width: &width, Height: &height,
	}, nil, ManifestConfig{PosterWidth: 1280})
	entry := manifest.Poster.Formats[1].Files[0]
	if entry.File != "poster.webp" || entry.Width != 1000 || entry.Height != 1000 {
		t.Fatalf("poster plan = %+v", entry)
	}
}
