package cobrowsestream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// MaxSegmentBytes is the per-segment limit before a private Drive export.
const MaxSegmentBytes int64 = 24 << 20

const segmentFPS = 10
const maxJPEGBytes = 8 << 20

// SegmentEncoder converts verified JPEG frames into one bounded VP9 WebM.
// The caller owns the output file and must call Close or Abort. Frame selection,
// the privacy holdback, and session gates belong to the recorder, not here.
type SegmentEncoder struct {
	cmd       *exec.Cmd
	input     io.WriteCloser
	output    *os.File
	limit     *limitedSegmentOutput
	cancel    context.CancelFunc
	stderr    bytes.Buffer
	maxFrames int
	frames    int
	closed    bool
}

type limitedSegmentOutput struct {
	file     *os.File
	limit    int64
	written  int64
	exceeded bool
	cancel   context.CancelFunc
}

func (w *limitedSegmentOutput) Write(p []byte) (int, error) {
	remaining := w.limit - w.written
	if remaining <= 0 {
		w.exceeded = true
		w.cancel()
		return 0, fmt.Errorf("WebM segment exceeds byte limit")
	}
	if int64(len(p)) > remaining {
		p = p[:int(remaining)]
		w.exceeded = true
	}
	n, err := w.file.Write(p)
	w.written += int64(n)
	if err != nil {
		return n, err
	}
	if w.exceeded {
		w.cancel()
		return n, fmt.Errorf("WebM segment exceeds byte limit")
	}
	return n, nil
}

// NewSegmentEncoder starts a finite encoder against an empty, owner-only file.
// maxDuration caps both the playable clip and the time spent feeding frames.
func NewSegmentEncoder(ctx context.Context, output *os.File, maxDuration time.Duration, maxBytes int64) (*SegmentEncoder, error) {
	if ctx == nil || output == nil {
		return nil, fmt.Errorf("encoder context and output are required")
	}
	if maxDuration < time.Second || maxDuration > 30*time.Second || maxBytes <= 0 || maxBytes > MaxSegmentBytes {
		return nil, fmt.Errorf("invalid WebM segment budget")
	}
	info, err := output.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("WebM output must be an empty owner-only regular file")
	}
	ffmpeg, err := platform.FindFFmpeg()
	if err != nil {
		return nil, fmt.Errorf("start WebM encoder: %w", err)
	}
	encoderCtx, cancel := context.WithTimeout(ctx, maxDuration+5*time.Second)
	e := &SegmentEncoder{
		output: output, cancel: cancel,
		limit:     &limitedSegmentOutput{file: output, limit: maxBytes, cancel: cancel},
		maxFrames: int(maxDuration.Seconds() * segmentFPS),
	}
	e.cmd = exec.CommandContext(encoderCtx, ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "mjpeg", "-framerate", strconv.Itoa(segmentFPS), "-i", "pipe:0",
		"-an", "-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8",
		"-b:v", "1M", "-fs", strconv.FormatInt(maxBytes, 10), "-f", "webm", "pipe:1")
	e.cmd.Stdout = e.limit
	e.cmd.Stderr = &e.stderr
	e.input, err = e.cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("open WebM encoder input: %w", err)
	}
	if err := e.cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start WebM encoder: %w", err)
	}
	return e, nil
}

// WriteJPEG adds one frame. The recorder must only call this after its privacy
// gates and holdback release the frame.
func (e *SegmentEncoder) WriteJPEG(jpeg []byte) error {
	if e == nil || e.closed {
		return fmt.Errorf("WebM encoder is closed")
	}
	if len(jpeg) == 0 || len(jpeg) > maxJPEGBytes || e.frames >= e.maxFrames {
		return fmt.Errorf("WebM frame budget exceeded or frame is empty")
	}
	if _, err := e.input.Write(jpeg); err != nil {
		e.Abort()
		return fmt.Errorf("write WebM frame: %w", err)
	}
	e.frames++
	return nil
}

// Close finalizes the clip. A failed or empty encode leaves no partial output.
func (e *SegmentEncoder) Close() error {
	if e == nil || e.closed {
		return fmt.Errorf("WebM encoder is closed")
	}
	if e.frames == 0 {
		e.Abort()
		return fmt.Errorf("WebM segment has no frames")
	}
	e.closed = true
	closeErr := e.input.Close()
	waitErr := e.cmd.Wait()
	e.cancel()
	if closeErr != nil || waitErr != nil || e.limit.exceeded || e.limit.written == 0 {
		_ = e.output.Truncate(0)
		cause := errors.Join(closeErr, waitErr)
		if e.limit.exceeded {
			cause = errors.Join(cause, fmt.Errorf("byte limit exceeded"))
		}
		if e.limit.written == 0 {
			cause = errors.Join(cause, fmt.Errorf("encoder produced no output"))
		}
		return fmt.Errorf("finalize WebM segment: %w; encoder: %s", cause, e.stderr.String())
	}
	return nil
}

// Abort stops ffmpeg and removes partial output without closing the caller's file.
func (e *SegmentEncoder) Abort() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	e.cancel()
	_ = e.input.Close()
	_ = e.cmd.Wait()
	_ = e.output.Truncate(0)
}
