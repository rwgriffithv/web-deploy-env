package transcode

import (
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDisplayDimensionsRotationAndSAR(t *testing.T) {
	if w, h := DisplayDimensions(&Stream{Width: 1920, Height: 1080, SAR: 1}); w != 1920 || h != 1080 {
		t.Fatalf("plain dims = %dx%d", w, h)
	}
	if w, h := DisplayDimensions(&Stream{Width: 1920, Height: 1080, Rotation: 90}); w != 1080 || h != 1920 {
		t.Fatalf("rotated dims = %dx%d", w, h)
	}
	if w, h := DisplayDimensions(&Stream{Width: 720, Height: 480, SAR: 4.0 / 3.0}); w != 960 || h != 480 {
		t.Fatalf("SAR dims = %dx%d", w, h)
	}
	if w, h := DisplayDimensions(&Stream{Width: 0, Height: 480}); w != 0 || h != 0 {
		t.Fatalf("invalid dims = %dx%d", w, h)
	}
}

func TestOutputDimensionsOrientationBox(t *testing.T) {
	cases := []struct {
		inW, inH, wantW, wantH int
	}{
		{3840, 2160, 1920, 1080},
		{2160, 3840, 1080, 1920},
		{1280, 720, 1280, 720},
		{1921, 1081, 1918, 1080},
		{3840, 1600, 1920, 800},
		{1001, 501, 1000, 500},
		{2000, 2000, 1080, 1080},
		{3, 3, 2, 2},
		{0, 0, 0, 0},
	}
	for _, tc := range cases {
		w, h := OutputDimensions(tc.inW, tc.inH)
		if w != tc.wantW || h != tc.wantH {
			t.Fatalf("OutputDimensions(%d,%d) = %dx%d, want %dx%d", tc.inW, tc.inH, w, h, tc.wantW, tc.wantH)
		}
		if w%2 != 0 || h%2 != 0 {
			t.Fatalf("OutputDimensions(%d,%d) not even: %dx%d", tc.inW, tc.inH, w, h)
		}
	}
}

func TestStreamHelpers(t *testing.T) {
	if ExceedsThirtyFPS(&Stream{FrameRate: 29.97}) {
		t.Fatal("29.97 fps must not trigger cap")
	}
	if ExceedsThirtyFPS(&Stream{FrameRate: 30}) || !ExceedsThirtyFPS(&Stream{FrameRate: 60}) {
		t.Fatal("fps cap threshold mismatch")
	}
	if !(&MediaInfo{Video: &Stream{ColorTransfer: "smpte2084"}}).HDR() {
		t.Fatal("PQ must be HDR")
	}
	if !(&MediaInfo{Video: &Stream{ColorTransfer: "arib-std-b67"}}).HDR() {
		t.Fatal("HLG (ffprobe arib-std-b67) must be HDR")
	}
	if !(&MediaInfo{Video: &Stream{ColorTransfer: "arib_std_b67"}}).HDR() {
		t.Fatal("HLG (compatibility spelling) must be HDR")
	}
	if (&MediaInfo{Video: &Stream{ColorTransfer: "bt709", ColorPrimaries: "bt2020"}}).HDR() {
		t.Fatal("SDR BT.2020 must not be HDR")
	}
	if !(&MediaInfo{Video: &Stream{FieldOrder: "tt"}}).Interlaced() || (&MediaInfo{Video: &Stream{FieldOrder: "progressive"}}).Interlaced() {
		t.Fatal("interlace detection mismatch")
	}
}

func TestExpectedOutput(t *testing.T) {
	mp4 := MediaInfo{FormatName: "mov,mp4,m4a,3gp,3g2,mj2", Video: &Stream{CodecName: "h264"}, Audio: &Stream{CodecName: "aac"}}
	if err := ExpectedOutput(mp4, "h264", true); err != nil {
		t.Fatalf("valid h264: %v", err)
	}
	noAudio := MediaInfo{FormatName: "mp4", Video: &Stream{CodecName: "h264"}}
	if err := ExpectedOutput(noAudio, "h264", false); err != nil {
		t.Fatalf("valid silent h264: %v", err)
	}
	if err := ExpectedOutput(noAudio, "h264", true); !errors.Is(err, ErrDecode) {
		t.Fatalf("missing audio error = %v", err)
	}
	if err := ExpectedOutput(mp4, "av1", true); !errors.Is(err, ErrDecode) {
		t.Fatalf("codec mismatch error = %v", err)
	}
	webm := MediaInfo{FormatName: "matroska,webm", Video: &Stream{CodecName: "av1"}, Audio: &Stream{CodecName: "opus"}}
	if err := ExpectedOutput(webm, "av1", true); err != nil {
		t.Fatalf("valid av1: %v", err)
	}
	ogg := MediaInfo{FormatName: "ogg", Audio: &Stream{CodecName: "opus"}}
	if err := ExpectedOutput(ogg, "opus", false); err != nil {
		t.Fatalf("valid opus: %v", err)
	}
	m4a := MediaInfo{FormatName: "mov,mp4,m4a,3gp,3g2,mj2", Audio: &Stream{CodecName: "aac"}}
	if err := ExpectedOutput(m4a, "aac", false); err != nil {
		t.Fatalf("valid aac: %v", err)
	}
}

func TestParseHelpers(t *testing.T) {
	if got := parseDuration("1.5"); got != 1500*time.Millisecond {
		t.Fatalf("duration = %v", got)
	}
	for _, raw := range []string{"", "0", "-1", "NaN", "Inf", "bad"} {
		if got := parseDuration(raw); got != 0 {
			t.Fatalf("parseDuration(%q) = %v, want 0", raw, got)
		}
	}
	if got := parseRate("30000/1001"); got < 29.97 || got > 29.98 {
		t.Fatalf("rate = %v", got)
	}
	if got := maxFrameRate("0/0", "24/1", "60/1"); got != 60 {
		t.Fatalf("max rate = %v", got)
	}
	for _, tc := range []struct {
		duration time.Duration
		want     int64
	}{
		{0, 0},
		{-time.Second, 0},
		{500 * time.Microsecond, 1},
		{1499 * time.Microsecond, 1},
		{1500 * time.Microsecond, 2},
		{5 * time.Second, 5000},
	} {
		if got := DurationMillis(tc.duration); got != tc.want {
			t.Fatalf("DurationMillis(%v) = %d, want %d", tc.duration, got, tc.want)
		}
	}
	stream := convertStream(ffprobeStream{
		Index: 2, CodecType: "video", CodecName: "h264", Width: 100, Height: 200,
		Disposition: map[string]int{"attached_pic": 1},
		// ffprobe can emit other side-data records (for example DOVI
		// configuration) before the Display Matrix; rotation must be read
		// from the Display Matrix entry, not blindly from index 0.
		SideDataList: []ffprobeSideData{
			{SideDataType: "DOVI configuration record"},
			{SideDataType: "Display Matrix", Rotation: -90},
		},
		SampleAspectRatio: "2:1",
		AvgFrameRate:      "30/1",
		RFrameRate:        "60/1",
		Channels:          2,
		SampleRate:        "48000",
		Duration:          "2.5",
	})
	if !stream.AttachedPic || stream.Rotation != 270 || stream.SAR != 2 ||
		stream.FrameRate != 60 || stream.SampleRate != 48000 || stream.Duration != 2500*time.Millisecond {
		t.Fatalf("converted stream = %+v", stream)
	}
	fixtureOnly := convertStream(ffprobeStream{
		CodecType: "video",
		SideDataList: []ffprobeSideData{
			{Rotation: -90},
		},
	})
	if fixtureOnly.Rotation != 270 {
		t.Fatalf("rotation without side_data_type = %d, want 270", fixtureOnly.Rotation)
	}
}

func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
}

func runFFmpeg(t *testing.T, args ...string) {
	t.Helper()
	command := exec.Command("ffmpeg", append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v\n%s", args, err, output)
	}
}

func TestEngineRotatedVideoPipeline(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	engine := NewEngine()
	if !engine.VideoAvailable() {
		t.Fatalf("capabilities = %+v", engine.Capabilities())
	}

	base := filepath.Join(dir, "base.mp4")
	rotated := filepath.Join(dir, "rotated.mp4")
	runFFmpeg(t,
		"-f", "lavfi", "-i", "testsrc=size=96x64:rate=24:duration=0.5",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", base,
	)
	runFFmpeg(t, "-display_rotation", "90", "-i", base, "-c", "copy", rotated)

	info, err := engine.Probe(context.Background(), rotated)
	if err != nil {
		t.Fatal(err)
	}
	if info.Video == nil || info.Video.Width != 96 || info.Video.Height != 64 ||
		info.Video.Rotation != 90 {
		t.Fatalf("rotated probe = %+v", info.Video)
	}
	width, height := OutputDimensions(DisplayDimensions(info.Video))
	if width != 64 || height != 96 {
		t.Fatalf("rotated output dims = %dx%d, want 64x96", width, height)
	}

	output := filepath.Join(dir, "out.mp4")
	if err := engine.TranscodeVideo(context.Background(), VideoRequest{
		InputPath: rotated, OutputPath: output,
		VideoIndex: info.Video.Index,
		Variant:    "h264", Width: width, Height: height,
		CapFPS: false, Deinterlace: false, HDR: false,
	}); err != nil {
		t.Fatalf("transcode rotated: %v", err)
	}
	probed, err := engine.ValidateOutput(context.Background(), output, "h264", width, height, false)
	if err != nil {
		t.Fatalf("validate rotated: %v", err)
	}
	if probed.Video == nil || probed.Video.Width != 64 || probed.Video.Height != 96 ||
		probed.Video.Rotation != 0 {
		t.Fatalf("rotated output = %+v", probed.Video)
	}

	poster := filepath.Join(dir, "poster.png")
	if err := engine.ExtractPosterFrame(context.Background(), rotated, info.Video.Index, 100*time.Millisecond, poster); err != nil {
		t.Fatalf("poster extract: %v", err)
	}
	file, err := os.Open(poster)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	config, _, err := image.DecodeConfig(file)
	if err != nil {
		t.Fatalf("decode poster config: %v", err)
	}
	if config.Width != 64 || config.Height != 96 {
		t.Fatalf("poster dims = %dx%d, want 64x96", config.Width, config.Height)
	}
}

func TestEngineHLGDetectionAndToneMap(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	engine := NewEngine()
	if !engine.VideoAvailable() {
		t.Fatalf("capabilities = %+v", engine.Capabilities())
	}

	input := filepath.Join(dir, "hlg.mp4")
	runFFmpeg(t,
		"-f", "lavfi", "-i", "testsrc=size=64x48:rate=24:duration=0.5",
		"-vf", "format=yuv420p,setparams=color_primaries=bt2020:color_trc=arib-std-b67:colorspace=bt2020nc",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", input,
	)
	info, err := engine.Probe(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if info.Video == nil || !info.HDR() {
		t.Fatalf("HLG probe = %+v", info.Video)
	}
	width, height := OutputDimensions(DisplayDimensions(info.Video))
	output := filepath.Join(dir, "out.mp4")
	err = engine.TranscodeVideo(context.Background(), VideoRequest{
		InputPath: input, OutputPath: output,
		VideoIndex: info.Video.Index,
		Variant:    "h264", Width: width, Height: height,
		CapFPS: false, Deinterlace: false, HDR: true,
	})
	if !engine.HDRReady() {
		if !errors.Is(err, ErrHDRUnsupported) {
			t.Fatalf("HDR transcode without support = %v, want ErrHDRUnsupported", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("HDR transcode: %v", err)
	}
	probed, err := engine.ValidateOutput(context.Background(), output, "h264", width, height, false)
	if err != nil {
		t.Fatalf("validate HDR output: %v", err)
	}
	if probed.Video == nil || probed.Video.ColorTransfer != "bt709" ||
		probed.Video.ColorPrimaries != "bt709" {
		t.Fatalf("HDR output not tone-mapped to SDR: %+v", probed.Video)
	}
}

func TestEngineRealTranscodePipeline(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	engine := NewEngine()
	if !engine.VideoAvailable() || !engine.AudioAvailable() {
		t.Fatalf("capabilities = %+v", engine.Capabilities())
	}

	videoInput := filepath.Join(dir, "input.mp4")
	runFFmpeg(t,
		"-f", "lavfi", "-i", "testsrc=size=96x64:rate=60:duration=1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", videoInput,
	)
	info, err := engine.Probe(context.Background(), videoInput)
	if err != nil {
		t.Fatal(err)
	}
	if info.Video == nil || info.Audio == nil || info.Duration <= 0 ||
		info.Video.Index == info.Audio.Index || !ExceedsThirtyFPS(info.Video) {
		t.Fatalf("video probe = %+v", info)
	}
	audioIndex := info.Audio.Index
	width, height := OutputDimensions(DisplayDimensions(info.Video))
	posterPath := filepath.Join(dir, "poster.png")
	if err := engine.ExtractPosterFrame(context.Background(), videoInput, info.Video.Index, 500*time.Millisecond, posterPath); err != nil {
		t.Fatal(err)
	}
	if stat, err := os.Stat(posterPath); err != nil || stat.Size() == 0 {
		t.Fatalf("poster = %v, %v", stat, err)
	}
	for _, variant := range []string{"h264", "av1"} {
		output := filepath.Join(dir, variant+"."+map[string]string{"h264": "mp4", "av1": "webm"}[variant])
		if err := engine.TranscodeVideo(context.Background(), VideoRequest{
			InputPath: videoInput, OutputPath: output,
			VideoIndex: info.Video.Index, AudioIndex: &audioIndex,
			Variant: variant, Width: width, Height: height,
			CapFPS: true, Deinterlace: info.Interlaced(), HDR: info.HDR(),
		}); err != nil {
			t.Fatalf("transcode %s: %v", variant, err)
		}
		probed, err := engine.ValidateOutput(context.Background(), output, variant, width, height, true)
		if err != nil {
			t.Fatalf("validate %s: %v", variant, err)
		}
		if probed.Video == nil || probed.Video.Width != width || probed.Video.Height != height ||
			probed.Video.FrameRate > 30.001 || probed.Audio == nil ||
			probed.Audio.Channels != 2 || probed.Audio.SampleRate != 48000 {
			t.Fatalf("%s probed = %+v video=%+v audio=%+v", variant, probed, probed.Video, probed.Audio)
		}
	}

	// Silent video path.
	silentInput := filepath.Join(dir, "silent.mp4")
	runFFmpeg(t,
		"-f", "lavfi", "-i", "testsrc=size=64x48:rate=24:duration=0.5",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", silentInput,
	)
	silentInfo, err := engine.Probe(context.Background(), silentInput)
	if err != nil || silentInfo.Audio != nil {
		t.Fatalf("silent probe = %+v, %v", silentInfo, err)
	}

	audioInput := filepath.Join(dir, "input.wav")
	runFFmpeg(t, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=1", audioInput)
	audioInfo, err := engine.Probe(context.Background(), audioInput)
	if err != nil || audioInfo.Audio == nil {
		t.Fatalf("audio probe = %+v, %v", audioInfo, err)
	}
	if err := engine.ValidateAudio(context.Background(), audioInput, audioInfo.Audio.Index); err != nil {
		t.Fatalf("audio validation: %v", err)
	}
	for _, tc := range []struct{ variant, ext string }{{"opus", "opus"}, {"aac", "m4a"}} {
		output := filepath.Join(dir, tc.variant+"."+tc.ext)
		if err := engine.TranscodeAudio(context.Background(), AudioRequest{
			InputPath: audioInput, OutputPath: output,
			AudioIndex: audioInfo.Audio.Index, Variant: tc.variant,
		}); err != nil {
			t.Fatalf("audio transcode %s: %v", tc.variant, err)
		}
		probed, err := engine.ValidateOutput(context.Background(), output, tc.variant, 0, 0, false)
		if err != nil {
			t.Fatalf("validate audio %s: %v", tc.variant, err)
		}
		if probed.Audio == nil || probed.Audio.Channels != 2 || probed.Audio.SampleRate != 48000 ||
			probed.Duration <= 0 {
			t.Fatalf("audio output %s = %+v", tc.variant, probed)
		}
	}
}

func TestEngineRejectsCorruptMedia(t *testing.T) {
	requireFFmpeg(t)
	engine := NewEngine()
	path := filepath.Join(t.TempDir(), "broken.mp4")
	if err := os.WriteFile(path, []byte("not a video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Probe(context.Background(), path); !errors.Is(err, ErrDecode) {
		t.Fatalf("probe error = %v", err)
	}
	if err := engine.ValidateAudio(context.Background(), path, 0); !errors.Is(err, ErrDecode) {
		t.Fatalf("audio validation error = %v", err)
	}
}

func TestRunHonorsCanceledContextWithFakeCommand(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "slow-ffmpeg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	engine := &Engine{ffmpeg: script, ffprobe: script}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := engine.run(ctx, time.Minute, script, "-version")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancellation took too long: %v", elapsed)
	}
	if !strings.Contains(fmt.Sprint(err), "signal: killed") && !errors.Is(err, context.DeadlineExceeded) {
		// exec.CommandContext returns an ExitError or wait error on kill.
		if !strings.Contains(err.Error(), "killed") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}
