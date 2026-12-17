// Package derivatives owns the media delivery plan: format, MIME, codec, and
// file-name facts for images, posters, video, and audio. Both the server and
// the web app consume this shape through the manifest API.
package derivatives

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

type Role string

const (
	RoleImage  Role = "image"
	RolePoster Role = "poster"
	RoleVideo  Role = "video"
	RoleAudio  Role = "audio"
)

type Status string

const (
	StatusPending Status = "pending"
	StatusRunning Status = "running"
	StatusReady   Status = "ready"
	StatusFailed  Status = "failed"
)

type ImageFormat string

const (
	FormatAVIF ImageFormat = "avif"
	FormatWebP ImageFormat = "webp"
	FormatJPEG ImageFormat = "jpg"
)

// ImageFormats is the delivery fallback order. AVIF is primary, WebP is the
// modern compatibility fallback, and JPEG is the final <img> fallback.
var ImageFormats = []ImageFormat{FormatAVIF, FormatWebP, FormatJPEG}

func ValidImageFormat(value string) bool {
	for _, format := range ImageFormats {
		if string(format) == value {
			return true
		}
	}
	return false
}

func ImageMIME(format ImageFormat) string {
	switch format {
	case FormatAVIF:
		return "image/avif"
	case FormatWebP:
		return "image/webp"
	case FormatJPEG:
		return "image/jpeg"
	default:
		return "application/octet-stream"
	}
}

// ImageQuality is the one quality profile table used by sanitize, lazy image
// variants, and poster encoding. Poster AVIF is allowed a small quality bump
// because it is the first visual frame users see.
type ImageQuality struct {
	AVIF       int
	PosterAVIF int
	WebP       int
	JPEG       int
}

var Quality = ImageQuality{AVIF: 55, PosterAVIF: 60, WebP: 80, JPEG: 82}

func QualityFor(format ImageFormat, poster bool) int {
	switch format {
	case FormatAVIF:
		if poster {
			return Quality.PosterAVIF
		}
		return Quality.AVIF
	case FormatWebP:
		return Quality.WebP
	case FormatJPEG:
		return Quality.JPEG
	default:
		return 0
	}
}

// Variant is one configured image width target.
type Variant struct {
	Name  string
	Width int
}

// EffectiveVariant is one planned image file width after source-width capping
// and deduplication. The first configured target for an effective width wins.
type EffectiveVariant struct {
	Name   string
	Width  int
	Height int
}

func plannedHeight(sourceWidth, sourceHeight, width int) int {
	if sourceWidth <= 0 || sourceHeight <= 0 {
		return 0
	}
	height := int(math.Round(float64(sourceHeight) * float64(width) / float64(sourceWidth)))
	if height < 1 {
		height = 1
	}
	return height
}

// EffectiveVariants caps each configured target at the source width, drops
// later targets that collapse to the same effective width (the first
// configured target wins), and returns the result ordered by ascending width
// with planned heights. Images are never enlarged.
func EffectiveVariants(variants []Variant, sourceWidth, sourceHeight int) []EffectiveVariant {
	if sourceWidth <= 0 || sourceHeight <= 0 || len(variants) == 0 {
		return nil
	}
	seen := map[int]bool{}
	out := make([]EffectiveVariant, 0, len(variants))
	for _, variant := range variants {
		if variant.Width <= 0 || variant.Name == "" {
			continue
		}
		width := variant.Width
		if width > sourceWidth {
			width = sourceWidth
		}
		if seen[width] {
			continue
		}
		seen[width] = true
		out = append(out, EffectiveVariant{
			Name:   variant.Name,
			Width:  width,
			Height: plannedHeight(sourceWidth, sourceHeight, width),
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Width < out[j].Width })
	return out
}

// ImageFile is the stable read-path name for an image variant.
func ImageFile(variant string, format ImageFormat) string {
	return variant + "." + string(format)
}

// PosterFile is the stable read-path name for a poster format.
func PosterFile(format ImageFormat) string {
	return "poster." + string(format)
}

func PosterFiles() []string {
	files := make([]string, 0, len(ImageFormats))
	for _, format := range ImageFormats {
		files = append(files, PosterFile(format))
	}
	return files
}

// PlannedImageFiles lists every allowed image file for one asset.
func PlannedImageFiles(variants []Variant, sourceWidth, sourceHeight int) []string {
	effective := EffectiveVariants(variants, sourceWidth, sourceHeight)
	files := make([]string, 0, len(effective)*len(ImageFormats))
	for _, variant := range effective {
		for _, format := range ImageFormats {
			files = append(files, ImageFile(variant.Name, format))
		}
	}
	return files
}

var variantPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

type ParsedFile struct {
	Variant string
	Format  string
	Role    Role
}

// ParseDerivativeFile recognizes the fixed derivative namespace. It does not
// know an asset's configured variants or source width; callers must still
// check the file against that asset's deterministic plan.
func ParseDerivativeFile(file string) (ParsedFile, bool) {
	if strings.HasPrefix(file, "poster.") {
		format := strings.TrimPrefix(file, "poster.")
		if ValidImageFormat(format) {
			return ParsedFile{Variant: "poster", Format: format, Role: RolePoster}, true
		}
		return ParsedFile{}, false
	}
	if file == "av1.webm" {
		return ParsedFile{Variant: "av1", Format: "webm", Role: RoleVideo}, true
	}
	if file == "h264.mp4" {
		return ParsedFile{Variant: "h264", Format: "mp4", Role: RoleVideo}, true
	}
	if file == "opus.opus" {
		return ParsedFile{Variant: "opus", Format: "opus", Role: RoleAudio}, true
	}
	if file == "aac.m4a" {
		return ParsedFile{Variant: "aac", Format: "m4a", Role: RoleAudio}, true
	}
	parts := strings.SplitN(file, ".", 2)
	if len(parts) != 2 || !variantPattern.MatchString(parts[0]) || !ValidImageFormat(parts[1]) {
		return ParsedFile{}, false
	}
	return ParsedFile{Variant: parts[0], Format: parts[1], Role: RoleImage}, true
}

// PlanRow is a new derivative row before it is stored.
type PlanRow struct {
	Variant    string
	Format     string
	Role       Role
	Status     Status
	Mime       string
	VideoCodec *string
	AudioCodec *string
	Width      *int
	Height     *int
	DurationMs *int64
	Size       *int64
}

func strPtr(value string) *string { return &value }

// VideoPlans returns both normalized video outputs in delivery order. The
// store claims h264 before av1 regardless of this order; the manifest and
// client sources always use AV1/WebM first.
func VideoPlans(hasAudio bool) []PlanRow {
	var h264Audio, av1Audio *string
	if hasAudio {
		h264Audio = strPtr("aac")
		av1Audio = strPtr("opus")
	}
	return []PlanRow{
		{
			Variant: "av1", Format: "webm", Role: RoleVideo,
			Status: StatusPending, Mime: "video/webm",
			VideoCodec: strPtr("av1"), AudioCodec: av1Audio,
		},
		{
			Variant: "h264", Format: "mp4", Role: RoleVideo,
			Status: StatusPending, Mime: "video/mp4",
			VideoCodec: strPtr("h264"), AudioCodec: h264Audio,
		},
	}
}

// AudioPlans returns both normalized audio outputs in delivery order. The
// store claims aac before opus; the manifest and client sources use Opus
// first.
func AudioPlans() []PlanRow {
	return []PlanRow{
		{
			Variant: "opus", Format: "opus", Role: RoleAudio,
			Status: StatusPending, Mime: "audio/ogg", AudioCodec: strPtr("opus"),
		},
		{
			Variant: "aac", Format: "m4a", Role: RoleAudio,
			Status: StatusPending, Mime: "audio/mp4", AudioCodec: strPtr("aac"),
		},
	}
}

// VideoFile returns the fixed file name for a video variant.
func VideoFile(variant string) (string, bool) {
	switch variant {
	case "av1":
		return "av1.webm", true
	case "h264":
		return "h264.mp4", true
	default:
		return "", false
	}
}

// AudioFile returns the fixed file name for an audio variant.
func AudioFile(variant string) (string, bool) {
	switch variant {
	case "opus":
		return "opus.opus", true
	case "aac":
		return "aac.m4a", true
	default:
		return "", false
	}
}

func VideoMIME(variant string) string {
	switch variant {
	case "av1":
		return "video/webm"
	case "h264":
		return "video/mp4"
	default:
		return "application/octet-stream"
	}
}

func AudioMIME(variant string) string {
	switch variant {
	case "opus":
		return "audio/ogg"
	case "aac":
		return "audio/mp4"
	default:
		return "application/octet-stream"
	}
}

// ---- Manifest contract ----------------------------------------------------

type Manifest struct {
	AssetID      string        `json:"assetId"`
	BlobID       string        `json:"blobId"`
	OriginalName string        `json:"originalName"`
	Kind         string        `json:"kind"`
	Mime         string        `json:"mime"`
	Ext          string        `json:"ext"`
	Size         int64         `json:"size"`
	Width        *int          `json:"width"`
	Height       *int          `json:"height"`
	DurationMs   *int64        `json:"durationMs"`
	Image        *ImageSet     `json:"image,omitempty"`
	Poster       *ImageSet     `json:"poster,omitempty"`
	Video        []StreamEntry `json:"video,omitempty"`
	Audio        []AudioEntry  `json:"audio,omitempty"`
}

type ImageSet struct {
	Formats []ImageFormatSet `json:"formats"`
}

type ImageFormatSet struct {
	Format string           `json:"format"`
	Mime   string           `json:"mime"`
	Files  []ImageFileEntry `json:"files"`
}

type ImageFileEntry struct {
	File   string `json:"file"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Size   *int64 `json:"size"`
}

type StreamEntry struct {
	Variant    string  `json:"variant"`
	File       string  `json:"file"`
	Format     string  `json:"format"`
	Mime       string  `json:"mime"`
	VideoCodec string  `json:"videoCodec"`
	AudioCodec *string `json:"audioCodec"`
	Width      *int    `json:"width"`
	Height     *int    `json:"height"`
	DurationMs *int64  `json:"durationMs"`
	Size       *int64  `json:"size"`
	Status     string  `json:"status"`
}

type AudioEntry struct {
	Variant    string `json:"variant"`
	File       string `json:"file"`
	Format     string `json:"format"`
	Mime       string `json:"mime"`
	Codec      string `json:"codec"`
	DurationMs *int64 `json:"durationMs"`
	Size       *int64 `json:"size"`
	Status     string `json:"status"`
}

type ManifestAsset struct {
	ID           string
	BlobID       string
	OriginalName string
	Kind         string
	Mime         string
	Ext          string
	Size         int64
	Width        *int
	Height       *int
	DurationMs   *int64
}

type ManifestDerivative struct {
	Variant    string
	Format     string
	Role       string
	Status     string
	Mime       string
	VideoCodec *string
	AudioCodec *string
	Width      *int
	Height     *int
	DurationMs *int64
	Size       *int64
}

type ManifestConfig struct {
	Variants    []Variant
	PosterWidth int
}

// BuildManifest projects the deterministic plan plus committed derivative
// rows. Expected entries are always present, even when rows are missing or a
// lazy image file has not been materialized yet.
func BuildManifest(asset ManifestAsset, rows []ManifestDerivative, cfg ManifestConfig) Manifest {
	manifest := Manifest{
		AssetID: asset.ID, BlobID: asset.BlobID, OriginalName: asset.OriginalName,
		Kind: asset.Kind, Mime: asset.Mime, Ext: asset.Ext, Size: asset.Size,
		Width: asset.Width, Height: asset.Height, DurationMs: asset.DurationMs,
	}
	switch asset.Kind {
	case "image":
		manifest.Image = buildImageSet(asset, rows, cfg, RoleImage)
	case "video":
		manifest.Poster = buildPosterSet(asset, rows, cfg)
		manifest.Video = buildVideoEntries(rows)
	case "audio":
		manifest.Audio = buildAudioEntries(rows)
	}
	return manifest
}

func buildImageSet(asset ManifestAsset, rows []ManifestDerivative, cfg ManifestConfig, role Role) *ImageSet {
	if asset.Width == nil || asset.Height == nil {
		return nil
	}
	effective := EffectiveVariants(cfg.Variants, *asset.Width, *asset.Height)
	if len(effective) == 0 {
		return nil
	}
	set := &ImageSet{Formats: make([]ImageFormatSet, 0, len(ImageFormats))}
	for _, format := range ImageFormats {
		formatSet := ImageFormatSet{Format: string(format), Mime: ImageMIME(format)}
		for _, variant := range effective {
			file := ImageFile(variant.Name, format)
			entry := ImageFileEntry{File: file, Width: variant.Width, Height: variant.Height}
			if row, ok := findRow(rows, variant.Name, string(format), role); ok && row.Status == string(StatusReady) {
				entry.Size = row.Size
			}
			formatSet.Files = append(formatSet.Files, entry)
		}
		set.Formats = append(set.Formats, formatSet)
	}
	return set
}

func buildPosterSet(asset ManifestAsset, rows []ManifestDerivative, cfg ManifestConfig) *ImageSet {
	set := &ImageSet{Formats: make([]ImageFormatSet, 0, len(ImageFormats))}
	width, height := 0, 0
	for _, format := range ImageFormats {
		if row, ok := findRow(rows, "poster", string(format), RolePoster); ok {
			if row.Width != nil && row.Height != nil {
				width, height = *row.Width, *row.Height
			}
			break
		}
	}
	if width == 0 || height == 0 {
		if asset.Width != nil && asset.Height != nil {
			effective := EffectiveVariants(
				[]Variant{{Name: "poster", Width: cfg.PosterWidth}},
				*asset.Width, *asset.Height,
			)
			if len(effective) > 0 {
				width, height = effective[0].Width, effective[0].Height
			}
		}
	}
	for _, format := range ImageFormats {
		entry := ImageFileEntry{File: PosterFile(format), Width: width, Height: height}
		if row, ok := findRow(rows, "poster", string(format), RolePoster); ok {
			if row.Width != nil {
				entry.Width = *row.Width
			}
			if row.Height != nil {
				entry.Height = *row.Height
			}
			if row.Status == string(StatusReady) {
				entry.Size = row.Size
			}
		}
		set.Formats = append(set.Formats, ImageFormatSet{
			Format: string(format), Mime: ImageMIME(format), Files: []ImageFileEntry{entry},
		})
	}
	return set
}

func buildVideoEntries(rows []ManifestDerivative) []StreamEntry {
	entries := make([]StreamEntry, 0, 2)
	for _, variant := range []string{"av1", "h264"} {
		file, _ := VideoFile(variant)
		format := "webm"
		if variant == "h264" {
			format = "mp4"
		}
		entry := StreamEntry{
			Variant: variant, File: file, Format: format, Mime: VideoMIME(variant),
			VideoCodec: variant, Status: string(StatusPending),
		}
		if row, ok := findRow(rows, variant, format, RoleVideo); ok {
			entry.Mime = row.Mime
			if row.VideoCodec != nil {
				entry.VideoCodec = *row.VideoCodec
			}
			entry.AudioCodec = row.AudioCodec
			entry.Status = row.Status
			if row.Status == string(StatusReady) {
				entry.Width, entry.Height = row.Width, row.Height
				entry.DurationMs, entry.Size = row.DurationMs, row.Size
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

func buildAudioEntries(rows []ManifestDerivative) []AudioEntry {
	entries := make([]AudioEntry, 0, 2)
	for _, variant := range []string{"opus", "aac"} {
		file, _ := AudioFile(variant)
		format := "opus"
		if variant == "aac" {
			format = "m4a"
		}
		entry := AudioEntry{
			Variant: variant, File: file, Format: format, Mime: AudioMIME(variant),
			Codec: variant, Status: string(StatusPending),
		}
		if row, ok := findRow(rows, variant, format, RoleAudio); ok {
			entry.Mime = row.Mime
			if row.AudioCodec != nil {
				entry.Codec = *row.AudioCodec
			}
			entry.Status = row.Status
			if row.Status == string(StatusReady) {
				entry.DurationMs, entry.Size = row.DurationMs, row.Size
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

func findRow(rows []ManifestDerivative, variant, format string, role Role) (ManifestDerivative, bool) {
	for _, row := range rows {
		if row.Variant == variant && row.Format == format && row.Role == string(role) {
			return row, true
		}
	}
	return ManifestDerivative{}, false
}
