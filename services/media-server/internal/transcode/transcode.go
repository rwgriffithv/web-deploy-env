// Package transcode is the media service's single ffmpeg/ffprobe adapter. It
// owns probing, stream selection, bounded decode validation, poster frame
// extraction, and the fixed modern video/audio output profiles.
package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/rwgriffithv/web-deploy-env/services/media-server/internal/derivatives"
)

var (
	ErrUnavailable    = errors.New("media transcoder unavailable")
	ErrDecode         = errors.New("media decode failed")
	ErrHDRUnsupported = errors.New("hdr transcoding unavailable")
)

const (
	probeTimeout      = 15 * time.Second
	posterTimeout     = 15 * time.Second
	validationTimeout = 30 * time.Second
	audioJobTimeout   = 5 * time.Minute
	videoJobTimeout   = 30 * time.Minute
	maxStderr         = 8 << 10
)

type Stream struct {
	Index          int
	CodecType      string
	CodecName      string
	Width          int
	Height         int
	PixFmt         string
	AttachedPic    bool
	Rotation       int
	SAR            float64
	FrameRate      float64
	ColorTransfer  string
	ColorPrimaries string
	FieldOrder     string
	Channels       int
	SampleRate     int
	Duration       time.Duration
}

type MediaInfo struct {
	FormatName string
	Duration   time.Duration
	Video      *Stream
	Audio      *Stream
	Streams    []Stream
}

func (m MediaInfo) HasAudio() bool { return m.Audio != nil }

func (m MediaInfo) HDR() bool {
	if m.Video == nil {
		return false
	}
	transfer := strings.ToLower(strings.TrimSpace(m.Video.ColorTransfer))
	// ffprobe reports HLG as "arib-std-b67"; normalize underscores so that
	// spelling and the snake_case spelling in hand-written fixtures both work.
	transfer = strings.ReplaceAll(transfer, "_", "-")
	switch transfer {
	case "smpte2084", "arib-std-b67":
		return true
	default:
		return false
	}
}

func (m MediaInfo) Interlaced() bool {
	if m.Video == nil {
		return false
	}
	switch strings.ToLower(m.Video.FieldOrder) {
	case "tt", "bb", "tb", "bt":
		return true
	default:
		return false
	}
}

// DisplayDimensions returns the post-rotation, square-pixel display size.
func DisplayDimensions(stream *Stream) (int, int) {
	if stream == nil || stream.Width <= 0 || stream.Height <= 0 {
		return 0, 0
	}
	sar := stream.SAR
	if sar <= 0 || math.IsNaN(sar) || math.IsInf(sar, 0) {
		sar = 1
	}
	width := float64(stream.Width) * sar
	height := float64(stream.Height)
	if stream.Rotation == 90 || stream.Rotation == 270 {
		width, height = height, width
	}
	return int(math.Round(width)), int(math.Round(height))
}

// OutputDimensions fits display dimensions inside an orientation-aware
// 1920x1080 box (long edge <=1920, short edge <=1080), never upscales, and
// rounds both axes down to even values for yuv420p encoding.
func OutputDimensions(displayWidth, displayHeight int) (int, int) {
	if displayWidth <= 0 || displayHeight <= 0 {
		return 0, 0
	}
	maxWidth, maxHeight := 1920, 1080
	if displayHeight > displayWidth {
		maxWidth, maxHeight = 1080, 1920
	}
	width, height := float64(displayWidth), float64(displayHeight)
	scale := 1.0
	if width > float64(maxWidth) {
		scale = math.Min(scale, float64(maxWidth)/width)
	}
	if height > float64(maxHeight) {
		scale = math.Min(scale, float64(maxHeight)/height)
	}
	targetWidth := int(math.Floor(width * scale))
	targetHeight := int(math.Floor(height * scale))
	targetWidth -= targetWidth % 2
	targetHeight -= targetHeight % 2
	if targetWidth < 2 {
		targetWidth = 2
	}
	if targetHeight < 2 {
		targetHeight = 2
	}
	return targetWidth, targetHeight
}

// ExceedsThirtyFPS reports whether the source frame rate exceeds 30 fps and
// therefore needs the bounded fps filter.
func ExceedsThirtyFPS(stream *Stream) bool {
	return stream != nil && stream.FrameRate > 30.0+1e-6
}

// DurationMillis converts a probed duration to rounded whole milliseconds with
// a minimum of 1 for any positive duration.
func DurationMillis(duration time.Duration) int64 {
	if duration <= 0 {
		return 0
	}
	millis := int64(math.Round(float64(duration) / float64(time.Millisecond)))
	if millis < 1 {
		return 1
	}
	return millis
}

type Capabilities struct {
	Video  bool
	Audio  bool
	HDR    bool
	Errors []string
}

func (c Capabilities) VideoError() string {
	return "video pipeline unavailable: " + strings.Join(c.Errors, "; ")
}

type Engine struct {
	ffmpeg  string
	ffprobe string
	caps    Capabilities
}

func NewEngine() *Engine {
	e := &Engine{ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
	e.caps = e.detectCapabilities()
	return e
}

func (e *Engine) Capabilities() Capabilities { return e.caps }
func (e *Engine) VideoAvailable() bool       { return e.caps.Video }
func (e *Engine) AudioAvailable() bool       { return e.caps.Audio }
func (e *Engine) HDRReady() bool             { return e.caps.HDR }

func (e *Engine) resolve() error {
	if _, err := exec.LookPath(e.ffmpeg); err != nil {
		return ErrUnavailable
	}
	if _, err := exec.LookPath(e.ffprobe); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (e *Engine) detectCapabilities() Capabilities {
	caps := Capabilities{}
	if err := e.resolve(); err != nil {
		caps.Errors = append(caps.Errors, "ffmpeg/ffprobe not found")
		return caps
	}
	encoders, err := e.listOutput(context.Background(), "-encoders")
	if err != nil {
		caps.Errors = append(caps.Errors, "ffmpeg encoders unavailable")
		return caps
	}
	muxers, err := e.listOutput(context.Background(), "-muxers")
	if err != nil {
		caps.Errors = append(caps.Errors, "ffmpeg muxers unavailable")
		return caps
	}
	filters, err := e.listOutput(context.Background(), "-filters")
	if err != nil {
		caps.Errors = append(caps.Errors, "ffmpeg filters unavailable")
		return caps
	}
	has := func(output, name string) bool {
		return strings.Contains(output, " "+name+" ") || strings.Contains(output, "\t"+name+" ")
	}
	videoRequired := []string{"libsvtav1", "libx264", "aac", "libopus"}
	for _, name := range videoRequired {
		if !has(encoders, name) {
			caps.Errors = append(caps.Errors, "missing encoder "+name)
		}
	}
	for _, name := range []string{"mp4", "webm"} {
		if !has(muxers, name) {
			caps.Errors = append(caps.Errors, "missing muxer "+name)
		}
	}
	for _, name := range []string{"scale", "fps", "yadif"} {
		if !has(filters, name) {
			caps.Errors = append(caps.Errors, "missing filter "+name)
		}
	}
	caps.Video = len(caps.Errors) == 0
	audioErrs := []string{}
	for _, name := range []string{"aac", "libopus"} {
		if !has(encoders, name) {
			audioErrs = append(audioErrs, "missing encoder "+name)
		}
	}
	for _, name := range []string{"ipod", "ogg"} {
		if !has(muxers, name) {
			audioErrs = append(audioErrs, "missing muxer "+name)
		}
	}
	caps.Audio = len(audioErrs) == 0
	caps.HDR = has(filters, "zscale") && has(filters, "tonemap")
	if !caps.Audio {
		caps.Errors = append(caps.Errors, audioErrs...)
	}
	return caps
}

func (e *Engine) listOutput(ctx context.Context, flag string) (string, error) {
	stdout, stderr, err := e.run(ctx, 5*time.Second, e.ffmpeg, "-hide_banner", flag)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrUnavailable, commandError(err, stderr))
	}
	return string(stdout), nil
}

// Probe reads stream/container facts from a local file. A missing tool is an
// operator error; a malformed or unsupported input is a decode error.
func (e *Engine) Probe(ctx context.Context, path string) (MediaInfo, error) {
	if err := e.resolve(); err != nil {
		return MediaInfo{}, err
	}
	stdout, stderr, err := e.run(ctx, probeTimeout, e.ffprobe,
		"-v", "error", "-of", "json", "-show_format", "-show_streams",
		"-protocol_whitelist", "file", path,
	)
	if err != nil {
		return MediaInfo{}, classifyRunError(ctx, err, stderr)
	}
	var payload ffprobePayload
	if err := json.Unmarshal(stdout, &payload); err != nil {
		return MediaInfo{}, fmt.Errorf("%w: invalid ffprobe output", ErrDecode)
	}
	info := MediaInfo{FormatName: payload.Format.FormatName}
	info.Duration = parseDuration(payload.Format.Duration)
	if info.Duration <= 0 {
		for _, stream := range payload.Streams {
			if duration := parseDuration(stream.Duration); duration > info.Duration {
				info.Duration = duration
			}
		}
	}
	for _, raw := range payload.Streams {
		stream := convertStream(raw)
		info.Streams = append(info.Streams, stream)
		switch {
		case stream.CodecType == "video" && !stream.AttachedPic && info.Video == nil:
			info.Video = &stream
		case stream.CodecType == "audio" && info.Audio == nil:
			info.Audio = &stream
		}
	}
	if info.Video == nil && info.Audio == nil {
		return info, fmt.Errorf("%w: no video or audio stream", ErrDecode)
	}
	return info, nil
}

type ffprobePayload struct {
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
	} `json:"format"`
	Streams []ffprobeStream `json:"streams"`
}

type ffprobeStream struct {
	Index             int               `json:"index"`
	CodecType         string            `json:"codec_type"`
	CodecName         string            `json:"codec_name"`
	Width             int               `json:"width"`
	Height            int               `json:"height"`
	PixFmt            string            `json:"pix_fmt"`
	Disposition       map[string]int    `json:"disposition"`
	Tags              map[string]string `json:"tags"`
	SideDataList      []ffprobeSideData `json:"side_data_list"`
	SampleAspectRatio string            `json:"sample_aspect_ratio"`
	AvgFrameRate      string            `json:"avg_frame_rate"`
	RFrameRate        string            `json:"r_frame_rate"`
	ColorTransfer     string            `json:"color_transfer"`
	ColorPrimaries    string            `json:"color_primaries"`
	FieldOrder        string            `json:"field_order"`
	Channels          int               `json:"channels"`
	SampleRate        string            `json:"sample_rate"`
	Duration          string            `json:"duration"`
}

type ffprobeSideData struct {
	SideDataType string  `json:"side_data_type"`
	Rotation     float64 `json:"rotation"`
}

func convertStream(raw ffprobeStream) Stream {
	rotation := 0
	foundDisplayMatrix := false
	for _, sideData := range raw.SideDataList {
		if sideData.SideDataType == "Display Matrix" {
			rotation = int(math.Round(sideData.Rotation))
			foundDisplayMatrix = true
			break
		}
	}
	if !foundDisplayMatrix {
		// Older ffprobe payloads or compact fixtures may omit side_data_type;
		// only a nonzero rotation field can identify the display matrix then.
		for _, sideData := range raw.SideDataList {
			if sideData.Rotation != 0 {
				rotation = int(math.Round(sideData.Rotation))
				break
			}
		}
	}
	if raw.Tags != nil {
		if value, ok := raw.Tags["rotate"]; ok {
			if parsed, err := strconv.Atoi(value); err == nil {
				rotation = parsed
			}
		}
	}
	rotation = ((rotation % 360) + 360) % 360
	sar := 1.0
	if parts := strings.Split(raw.SampleAspectRatio, ":"); len(parts) == 2 {
		if numerator, err := strconv.ParseFloat(parts[0], 64); err == nil {
			if denominator, err := strconv.ParseFloat(parts[1], 64); err == nil && denominator != 0 && numerator > 0 {
				sar = numerator / denominator
			}
		}
	}
	sampleRate, _ := strconv.Atoi(raw.SampleRate)
	return Stream{
		Index: raw.Index, CodecType: raw.CodecType, CodecName: raw.CodecName,
		Width: raw.Width, Height: raw.Height, PixFmt: raw.PixFmt,
		AttachedPic: raw.Disposition["attached_pic"] != 0,
		Rotation:    rotation, SAR: sar,
		FrameRate:     maxFrameRate(raw.AvgFrameRate, raw.RFrameRate),
		ColorTransfer: raw.ColorTransfer, ColorPrimaries: raw.ColorPrimaries,
		FieldOrder: raw.FieldOrder, Channels: raw.Channels, SampleRate: sampleRate,
		Duration: parseDuration(raw.Duration),
	}
}

func parseDuration(raw string) time.Duration {
	seconds, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

func parseRate(raw string) float64 {
	parts := strings.Split(raw, "/")
	if len(parts) != 2 {
		return 0
	}
	numerator, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return 0
	}
	denominator, err := strconv.ParseFloat(parts[1], 64)
	if err != nil || denominator <= 0 || numerator <= 0 {
		return 0
	}
	return numerator / denominator
}

func maxFrameRate(values ...string) float64 {
	max := 0.0
	for _, value := range values {
		if rate := parseRate(value); rate > max {
			max = rate
		}
	}
	return max
}

// ExtractPosterFrame writes one PNG frame from the selected video stream. The
// configured seek is tried first; a missing frame falls back to the first
// decodable frame before the upload is rejected.
func (e *Engine) ExtractPosterFrame(ctx context.Context, input string, videoIndex int, seek time.Duration, output string) error {
	if err := e.resolve(); err != nil {
		return err
	}
	if seek < 0 {
		seek = 0
	}
	attempt := func(offset time.Duration) error {
		args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-threads", "1"}
		if offset > 0 {
			args = append(args, "-ss", fmt.Sprintf("%.3f", offset.Seconds()))
		}
		args = append(args,
			"-protocol_whitelist", "file",
			"-i", input,
			"-map", fmt.Sprintf("0:%d", videoIndex),
			"-frames:v", "1", "-an", "-sn", "-dn",
			"-map_metadata", "-1", "-map_chapters", "-1",
			"-c:v", "png", "-f", "image2", "-y", output,
		)
		_, stderr, err := e.run(ctx, posterTimeout, e.ffmpeg, args...)
		if err != nil {
			return classifyRunError(ctx, err, stderr)
		}
		info, err := os.Stat(output)
		if err != nil || info.Size() == 0 {
			return fmt.Errorf("%w: empty poster frame", ErrDecode)
		}
		return nil
	}
	if err := attempt(seek); err == nil {
		return nil
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else {
		_ = os.Remove(output)
	}
	if seek == 0 {
		return fmt.Errorf("%w: poster frame extraction failed", ErrDecode)
	}
	if err := attempt(0); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: poster frame extraction failed", ErrDecode)
	}
	return nil
}

// ValidateAudio fully decodes the selected stream to null. This catches
// corrupt audio during ingest instead of leaving it to an async job.
func (e *Engine) ValidateAudio(ctx context.Context, input string, audioIndex int) error {
	if err := e.resolve(); err != nil {
		return err
	}
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-threads", "1",
		"-protocol_whitelist", "file", "-i", input,
		"-map", fmt.Sprintf("0:%d", audioIndex),
		"-vn", "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1",
		"-f", "null", "-",
	}
	_, stderr, err := e.run(ctx, validationTimeout, e.ffmpeg, args...)
	if err != nil {
		return classifyRunError(ctx, err, stderr)
	}
	return nil
}

type VideoRequest struct {
	InputPath   string
	OutputPath  string
	VideoIndex  int
	AudioIndex  *int
	Variant     string
	Width       int
	Height      int
	CapFPS      bool
	Deinterlace bool
	HDR         bool
}

func (e *Engine) TranscodeVideo(ctx context.Context, request VideoRequest) error {
	if err := e.resolve(); err != nil {
		return err
	}
	if request.Variant != "h264" && request.Variant != "av1" {
		return fmt.Errorf("%w: unknown video variant", ErrDecode)
	}
	if request.HDR && !e.caps.HDR {
		return ErrHDRUnsupported
	}
	if request.Width <= 0 || request.Height <= 0 {
		return fmt.Errorf("%w: invalid output dimensions", ErrDecode)
	}
	filters := []string{}
	if request.Deinterlace {
		filters = append(filters, "yadif=mode=send_frame:deint=all")
	}
	if request.HDR {
		filters = append(filters,
			"zscale=t=linear:npl=100",
			"format=gbrpf32le",
			"zscale=p=bt709",
			"tonemap=tonemap=hable:desat=0",
			"zscale=t=bt709:m=bt709:r=tv",
		)
	}
	filters = append(filters,
		fmt.Sprintf("scale=%d:%d:flags=lanczos", request.Width, request.Height),
		"setsar=1",
	)
	if request.CapFPS {
		filters = append(filters, "fps=30")
	}
	filters = append(filters, "format=yuv420p")

	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-filter_threads", "1",
		"-protocol_whitelist", "file", "-i", request.InputPath,
		"-map", fmt.Sprintf("0:%d", request.VideoIndex),
	}
	if request.AudioIndex != nil {
		args = append(args, "-map", fmt.Sprintf("0:%d", *request.AudioIndex))
	}
	args = append(args, "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1",
		"-vf", strings.Join(filters, ","),
	)
	switch request.Variant {
	case "h264":
		args = append(args,
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "23",
			"-pix_fmt", "yuv420p", "-threads", "2",
		)
		if request.AudioIndex != nil {
			args = append(args, "-c:a", "aac", "-profile:a", "aac_low",
				"-b:a", "128k", "-ac", "2", "-ar", "48000")
		} else {
			args = append(args, "-an")
		}
		args = append(args, "-movflags", "+faststart", "-f", "mp4", request.OutputPath)
	case "av1":
		args = append(args,
			"-c:v", "libsvtav1", "-preset", "8", "-crf", "32",
			"-pix_fmt", "yuv420p", "-threads", "2",
		)
		if request.AudioIndex != nil {
			args = append(args, "-c:a", "libopus", "-b:a", "96k",
				"-ac", "2", "-ar", "48000")
		} else {
			args = append(args, "-an")
		}
		args = append(args, "-f", "webm", request.OutputPath)
	}
	_, stderr, err := e.run(ctx, videoJobTimeout, e.ffmpeg, args...)
	if err != nil {
		return classifyRunError(ctx, err, stderr)
	}
	return nil
}

type AudioRequest struct {
	InputPath  string
	OutputPath string
	AudioIndex int
	Variant    string
}

func (e *Engine) TranscodeAudio(ctx context.Context, request AudioRequest) error {
	if err := e.resolve(); err != nil {
		return err
	}
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-threads", "1",
		"-protocol_whitelist", "file", "-i", request.InputPath,
		"-map", fmt.Sprintf("0:%d", request.AudioIndex),
		"-vn", "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1",
	}
	switch request.Variant {
	case "opus":
		args = append(args,
			"-c:a", "libopus", "-b:a", "96k", "-ac", "2", "-ar", "48000",
			"-f", "ogg", request.OutputPath,
		)
	case "aac":
		args = append(args,
			"-c:a", "aac", "-profile:a", "aac_low", "-b:a", "128k",
			"-ac", "2", "-ar", "48000", "-movflags", "+faststart",
			"-f", "ipod", request.OutputPath,
		)
	default:
		return fmt.Errorf("%w: unknown audio variant", ErrDecode)
	}
	_, stderr, err := e.run(ctx, audioJobTimeout, e.ffmpeg, args...)
	if err != nil {
		return classifyRunError(ctx, err, stderr)
	}
	return nil
}

func (e *Engine) run(ctx context.Context, timeout time.Duration, command string, args ...string) ([]byte, []byte, error) {
	if err := e.resolve(); err != nil {
		return nil, nil, err
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, command, args...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"LC_ALL=C",
		"HOME=/tmp",
		"TMPDIR=/tmp",
	}
	cmd.WaitDelay = 2 * time.Second
	stdout := &bytes.Buffer{}
	stderr := &cappedBuffer{max: maxStderr}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func classifyRunError(ctx context.Context, err error, stderr []byte) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("%w: %s", ErrDecode, commandError(err, stderr))
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return ErrUnavailable
	}
	return fmt.Errorf("%w: %s", ErrDecode, commandError(err, stderr))
}

func commandError(err error, stderr []byte) string {
	detail := strings.TrimSpace(string(stderr))
	if detail == "" {
		return err.Error()
	}
	return err.Error() + ": " + detail
}

type cappedBuffer struct {
	buffer bytes.Buffer
	max    int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if remaining := c.max - c.buffer.Len(); remaining > 0 {
		if len(p) > remaining {
			_, _ = c.buffer.Write(p[:remaining])
		} else {
			_, _ = c.buffer.Write(p)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte { return c.buffer.Bytes() }

// ExpectedOutput checks a committed derivative output against its logical
// variant. It is used by the async worker before publishing a ready row.
func ExpectedOutput(info MediaInfo, variant string, hasAudio bool) error {
	switch variant {
	case "h264":
		if info.Video == nil || !derivatives.CodecMatches("h264", info.Video.CodecName) {
			return fmt.Errorf("%w: h264 output missing", ErrDecode)
		}
		if hasAudio {
			if info.Audio == nil || !derivatives.CodecMatches("aac", info.Audio.CodecName) {
				return fmt.Errorf("%w: aac output missing", ErrDecode)
			}
		} else if info.Audio != nil {
			return fmt.Errorf("%w: unexpected audio stream", ErrDecode)
		}
		if !strings.Contains(info.FormatName, "mp4") {
			return fmt.Errorf("%w: mp4 container missing", ErrDecode)
		}
	case "av1":
		if info.Video == nil || !derivatives.CodecMatches("av1", info.Video.CodecName) {
			return fmt.Errorf("%w: av1 output missing", ErrDecode)
		}
		if hasAudio {
			if info.Audio == nil || !derivatives.CodecMatches("opus", info.Audio.CodecName) {
				return fmt.Errorf("%w: opus output missing", ErrDecode)
			}
		} else if info.Audio != nil {
			return fmt.Errorf("%w: unexpected audio stream", ErrDecode)
		}
		if !strings.Contains(info.FormatName, "webm") && !strings.Contains(info.FormatName, "matroska") {
			return fmt.Errorf("%w: webm container missing", ErrDecode)
		}
	case "opus":
		if info.Audio == nil || !derivatives.CodecMatches("opus", info.Audio.CodecName) {
			return fmt.Errorf("%w: opus output missing", ErrDecode)
		}
		if info.Video != nil {
			return fmt.Errorf("%w: unexpected video stream", ErrDecode)
		}
		if !strings.Contains(info.FormatName, "ogg") {
			return fmt.Errorf("%w: ogg container missing", ErrDecode)
		}
	case "aac":
		if info.Audio == nil || !derivatives.CodecMatches("aac", info.Audio.CodecName) {
			return fmt.Errorf("%w: aac output missing", ErrDecode)
		}
		if info.Video != nil {
			return fmt.Errorf("%w: unexpected video stream", ErrDecode)
		}
		if !strings.Contains(info.FormatName, "mp4") && !strings.Contains(info.FormatName, "m4a") {
			return fmt.Errorf("%w: m4a container missing", ErrDecode)
		}
	}
	return nil
}

// ValidateOutput probes a freshly encoded output and enforces the format,
// codec, dimension, audio-rate, duration, and non-empty-file guarantees before
// a worker may publish it. expectedWidth/expectedHeight are only used for
// video variants.
func (e *Engine) ValidateOutput(
	ctx context.Context,
	path string,
	variant string,
	expectedWidth int,
	expectedHeight int,
	hasAudio bool,
) (MediaInfo, error) {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 {
		return MediaInfo{}, fmt.Errorf("%w: empty output file", ErrDecode)
	}
	probed, err := e.Probe(ctx, path)
	if err != nil {
		return MediaInfo{}, err
	}
	if err := ExpectedOutput(probed, variant, hasAudio); err != nil {
		return MediaInfo{}, err
	}
	if probed.Duration <= 0 {
		return MediaInfo{}, fmt.Errorf("%w: output has no finite duration", ErrDecode)
	}
	switch variant {
	case "h264", "av1":
		if probed.Video == nil || probed.Video.Width <= 0 || probed.Video.Height <= 0 ||
			probed.Video.Width%2 != 0 || probed.Video.Height%2 != 0 {
			return MediaInfo{}, fmt.Errorf("%w: invalid video dimensions", ErrDecode)
		}
		if expectedWidth > 0 && expectedHeight > 0 &&
			(probed.Video.Width != expectedWidth || probed.Video.Height != expectedHeight) {
			return MediaInfo{}, fmt.Errorf("%w: output dimensions %dx%d, want %dx%d",
				ErrDecode, probed.Video.Width, probed.Video.Height, expectedWidth, expectedHeight)
		}
		if hasAudio {
			if probed.Audio == nil || probed.Audio.Channels != 2 || probed.Audio.SampleRate != 48000 {
				return MediaInfo{}, fmt.Errorf("%w: invalid audio stream", ErrDecode)
			}
		}
	case "opus", "aac":
		if probed.Audio == nil || probed.Audio.Channels != 2 || probed.Audio.SampleRate != 48000 {
			return MediaInfo{}, fmt.Errorf("%w: invalid audio stream", ErrDecode)
		}
	}
	return probed, nil
}
