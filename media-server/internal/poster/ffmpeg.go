package poster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// extractionTimeout bounds one probe/extract/probe sequence. Video decoding is
// CPU-bound native work, so it also gets a slot from the transform semaphore in
// ingest.
const extractionTimeout = 15 * time.Second

const maxStderr = 4 << 10

// FFmpeg is the command-line adapter. Both binaries are required: ffmpeg
// decodes and encodes, ffprobe reads duration and verifies the output.
type FFmpeg struct {
	ffmpeg  string
	ffprobe string
	timeout time.Duration
}

func NewFFmpeg() *FFmpeg {
	return &FFmpeg{ffmpeg: "ffmpeg", ffprobe: "ffprobe", timeout: extractionTimeout}
}

// Available reports whether both tools can be resolved on PATH.
func (f *FFmpeg) Available() bool { return f.resolve() == nil }

func (f *FFmpeg) resolve() error {
	if _, err := exec.LookPath(f.ffmpeg); err != nil {
		return ErrUnavailable
	}
	if _, err := exec.LookPath(f.ffprobe); err != nil {
		return ErrUnavailable
	}
	return nil
}

// Extract writes one WebP frame. A seek at or past the video's duration is
// clamped to the midpoint so a misconfigured offset still yields a usable
// poster instead of failing on an empty tail.
func (f *FFmpeg) Extract(ctx context.Context, request Request) (Result, error) {
	if err := f.resolve(); err != nil {
		return Result{}, err
	}
	if request.Width <= 0 || request.Quality <= 0 {
		return Result{}, errors.New("poster width and quality must be positive")
	}

	runCtx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	seek := request.Seek
	if seek < 0 {
		seek = 0
	}
	if seek > 0 {
		if duration, ok := f.duration(runCtx, request.SourcePath); ok && duration > 0 && seek >= duration {
			seek = duration / 2
		}
	}

	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1",
	}
	if seek > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", seek.Seconds()))
	}
	args = append(args,
		"-i", request.SourcePath,
		"-frames:v", "1",
		"-an", "-sn", "-dn",
		"-map_metadata", "-1",
		"-vf", fmt.Sprintf("scale='min(%d,iw)':-2", request.Width),
		"-c:v", "libwebp",
		"-quality", strconv.Itoa(request.Quality),
		"-f", "webp",
		"-y", request.OutputPath,
	)
	if _, stderr, err := f.run(runCtx, f.ffmpeg, args); err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, fmt.Errorf("%w: %s", ErrDecode, commandError(err, stderr))
	}

	width, height, err := f.imageSize(runCtx, request.OutputPath)
	if err != nil {
		_ = os.Remove(request.OutputPath)
		return Result{}, fmt.Errorf("%w: %s", ErrDecode, err)
	}
	info, err := os.Stat(request.OutputPath)
	if err != nil || info.Size() == 0 {
		_ = os.Remove(request.OutputPath)
		return Result{}, fmt.Errorf("%w: empty poster output", ErrDecode)
	}
	return Result{Width: width, Height: height, Size: info.Size()}, nil
}

// duration reads the container duration. A missing or unparseable value is
// reported as unknown so extraction can continue with the configured offset.
func (f *FFmpeg) duration(ctx context.Context, sourcePath string) (time.Duration, bool) {
	stdout, stderr, err := f.run(ctx, f.ffprobe, []string{
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		sourcePath,
	})
	if err != nil {
		_ = stderr
		return 0, false
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(stdout)), 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0, false
	}
	return time.Duration(seconds * float64(time.Second)), true
}

func (f *FFmpeg) imageSize(ctx context.Context, path string) (int, int, error) {
	stdout, stderr, err := f.run(ctx, f.ffprobe, []string{
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=width,height",
		"-of", "csv=s=x:p=0",
		path,
	})
	if err != nil {
		return 0, 0, errors.New(commandError(err, stderr))
	}
	var width, height int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(stdout)), "%dx%d", &width, &height); err != nil || width <= 0 || height <= 0 {
		return 0, 0, fmt.Errorf("unexpected poster dimensions %q", strings.TrimSpace(string(stdout)))
	}
	return width, height, nil
}

// run executes a tool with a minimal environment so service tokens and signing
// secrets never reach a subprocess.
func (f *FFmpeg) run(ctx context.Context, command string, args []string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"LC_ALL=C",
		"HOME=/tmp",
		"TMPDIR=/tmp",
	}
	stdout := &bytes.Buffer{}
	stderr := &cappedBuffer{max: maxStderr}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// commandError keeps the log useful without echoing an unbounded amount of
// decoder output.
func commandError(err error, stderr []byte) string {
	detail := strings.TrimSpace(string(stderr))
	if detail == "" {
		return err.Error()
	}
	return err.Error() + ": " + detail
}

// cappedBuffer retains at most max bytes, discarding the rest.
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
