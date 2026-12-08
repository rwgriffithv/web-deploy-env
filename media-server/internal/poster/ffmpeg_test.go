package poster

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTool installs a small shell script under dir. The scripts use only shell
// builtins because the adapter deliberately runs subprocesses with a minimal
// environment.
func writeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func fakeTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTool(t, dir, "ffmpeg", `printf '%s ' "$@" >> "${0%/*}/ffmpeg.args"
printf '\n' >> "${0%/*}/ffmpeg.args"
for arg in "$@"; do out="$arg"; done
printf 'RIFF0000WEBP' > "$out"
`)
	writeTool(t, dir, "ffprobe", `printf '%s ' "$@" >> "${0%/*}/ffprobe.args"
printf '\n' >> "${0%/*}/ffprobe.args"
case "$*" in
  *format=duration*) printf '2.0\n' ;;
  *stream=width,height*) printf '640x360\n' ;;
  *) printf '\n' ;;
esac
`)
	t.Setenv("PATH", dir)
	return dir
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestAvailableRequiresBothTools(t *testing.T) {
	dir := fakeTools(t)
	if !NewFFmpeg().Available() {
		t.Fatal("both fake tools should be available")
	}
	if err := os.Remove(filepath.Join(dir, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	if NewFFmpeg().Available() {
		t.Fatal("missing ffprobe must make the extractor unavailable")
	}
}

func TestExtractMissingTools(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := NewFFmpeg().Extract(context.Background(), Request{
		SourcePath: "source.mp4", OutputPath: "poster.webp", Width: 1280, Quality: 80,
	})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
}

func TestExtractRunsExpectedCommand(t *testing.T) {
	dir := fakeTools(t)
	output := filepath.Join(t.TempDir(), "poster.webp")
	result, err := NewFFmpeg().Extract(context.Background(), Request{
		SourcePath: "clip.mp4", OutputPath: output, Width: 1280, Quality: 80,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Width != 640 || result.Height != 360 || result.Size == 0 {
		t.Fatalf("result = %+v", result)
	}

	args := readLog(t, filepath.Join(dir, "ffmpeg.args"))
	for _, expected := range []string{
		"-nostdin ", "-frames:v 1 ", "-an ", "-map_metadata -1 ",
		"scale='min(1280,iw)':-2", "-c:v libwebp", "-quality 80", "-f webp",
	} {
		if !strings.Contains(args, expected) {
			t.Fatalf("ffmpeg args %q missing %q", args, expected)
		}
	}
	if strings.Contains(args, "-ss ") {
		t.Fatalf("seek 0 must not add -ss: %q", args)
	}
}

func TestExtractClampsSeekPastDurationToMidpoint(t *testing.T) {
	dir := fakeTools(t)
	output := filepath.Join(t.TempDir(), "poster.webp")
	_, err := NewFFmpeg().Extract(context.Background(), Request{
		SourcePath: "clip.mp4", OutputPath: output, Width: 1280, Quality: 80,
		Seek: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The fake probe reports a 2 s video, so 5 s becomes 1 s.
	if args := readLog(t, filepath.Join(dir, "ffmpeg.args")); !strings.Contains(args, "-ss 1.000 ") {
		t.Fatalf("ffmpeg args %q did not clamp the seek to the midpoint", args)
	}
}

func TestExtractDecodeFailure(t *testing.T) {
	dir := t.TempDir()
	writeTool(t, dir, "ffmpeg", `printf 'boom\n' >&2
exit 1
`)
	writeTool(t, dir, "ffprobe", `printf '\n'`)
	t.Setenv("PATH", dir)

	_, err := NewFFmpeg().Extract(context.Background(), Request{
		SourcePath: "broken.mp4", OutputPath: filepath.Join(t.TempDir(), "poster.webp"),
		Width: 1280, Quality: 80,
	})
	if !errors.Is(err, ErrDecode) {
		t.Fatalf("error = %v, want ErrDecode", err)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error %q should keep the decoder tail", err)
	}
}

func TestExtractRealVideo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	encode := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x240:rate=10", "-t", "1",
		"-pix_fmt", "yuv420p", "-c:v", "mpeg4", "-q:v", "5", "-y", source)
	if output, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("create test video: %v: %s", err, output)
	}

	output := filepath.Join(dir, "poster.webp")
	result, err := NewFFmpeg().Extract(context.Background(), Request{
		SourcePath: source, OutputPath: output, Width: 1280, Quality: 80,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Width != 320 || result.Height != 240 {
		t.Fatalf("result = %+v, want the source size without enlargement", result)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		t.Fatalf("output is not a WebP file: %q", data[:min(12, len(data))])
	}

	// A seek past the end is clamped to the midpoint instead of failing.
	clamped := filepath.Join(dir, "clamped.webp")
	if _, err := NewFFmpeg().Extract(context.Background(), Request{
		SourcePath: source, OutputPath: clamped, Width: 1280, Quality: 80,
		Seek: 10 * time.Second,
	}); err != nil {
		t.Fatalf("clamped seek: %v", err)
	}
}
