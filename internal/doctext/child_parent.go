package doctext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// extractSem allows one extraction child at a time per process. It is released
// only after the child has exited and been reaped, so abandoned parses cannot
// accumulate however many hostile files a walk meets.
var extractSem = make(chan struct{}, 1)

var childStarts atomic.Uint64

// ChildStarts reports how many extraction children this process has started.
// It is a diagnostic counter (tests use it to prove a remembered failure is not
// re-parsed).
func ChildStarts() uint64 { return childStarts.Load() }

// childCommand builds the extraction child's command. A variable so tests can
// substitute a child that hangs, crashes or floods stdout.
var childCommand = defaultChildCommand

func defaultChildCommand(path string, lim Limits) (*exec.Cmd, error) {
	exe, err := selfExe()
	if err != nil {
		return nil, err
	}
	mode := string(KindPDF)
	if lim.pageStats {
		mode = childModePageStats
	}
	cmd := exec.Command(exe, ChildArg, mode, path, strconv.Itoa(lim.MaxTextBytes), strconv.Itoa(lim.MaxPages),
		strconv.FormatInt(lim.Timeout.Milliseconds(), 10))
	cmd.Env = childEnv()
	return cmd, nil
}

// childEnv is the child's whole environment: no credentials and no inherited
// configuration, just the Go memory knobs (and the few variables Windows needs
// to start a process).
func childEnv() []string {
	env := []string{childEnvMarker + "=1", "GOMEMLIMIT=" + strconv.Itoa(ChildMemoryCeiling*2/3) + "B", "GOGC=50", "GOMAXPROCS=2"}
	if runtime.GOOS == "windows" {
		for _, k := range []string{"SystemRoot", "TEMP", "TMP"} {
			if v := os.Getenv(k); v != "" {
				env = append(env, k+"="+v)
			}
		}
	}
	return env
}

// extractPDFInChild runs the PDF parser in a child process bounded by the
// deadline, an output cap and the child's own memory ceiling.
func extractPDFInChild(parent context.Context, path string, lim Limits) (Result, error) {
	data, err := runPDFChild(parent, path, lim, lim.MaxTextBytes+1) // header byte plus text
	if err != nil {
		return Result{}, err
	}
	return Result{Text: string(data[1:]), Method: MethodPDFTextLayer, Truncated: data[0] == '1'}, nil
}

// runPDFChild starts one extraction child (text or page-stats mode, chosen by
// lim) and returns its validated output: a '0' or '1' header byte followed by
// the payload. outCap bounds what the child may write.
func runPDFChild(parent context.Context, path string, lim Limits, outCap int) ([]byte, error) {
	// Pdeathsig fires when the thread that started the child exits, so keep this
	// goroutine on one thread until the child has been reaped.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	select {
	case extractSem <- struct{}{}:
	case <-parent.Done():
		return nil, parent.Err()
	}
	defer func() { <-extractSem }()

	ctx, cancel := context.WithTimeout(parent, lim.Timeout)
	defer cancel()

	cmd, err := childCommand(path, lim)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	out := newCappedBuffer(outCap)
	errb := newCappedBuffer(256)
	cmd.Stdout, cmd.Stderr = out, errb
	cmd.WaitDelay = 2 * time.Second
	kill, release, err := startChild(cmd)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer release()
	childStarts.Add(1)

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var werr error
	select {
	case werr = <-waitCh:
	case <-ctx.Done():
		kill()
		<-waitCh
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		return nil, ErrTimeout
	case <-out.overflow:
		kill()
		<-waitCh
		return nil, fmt.Errorf("%w: output cap exceeded", ErrExtractorFailed)
	}
	if out.overflowed() {
		return nil, fmt.Errorf("%w: output cap exceeded", ErrExtractorFailed)
	}
	if werr != nil {
		var ee *exec.ExitError
		if errors.As(werr, &ee) {
			switch ee.ExitCode() {
			case exitNoText:
				return nil, ErrNoText
			case exitMalformed:
				return nil, fmt.Errorf("%w: PDF: %s", ErrMalformed, printable(errb.Bytes()))
			case exitMemory:
				return nil, ErrMemoryCeiling
			case exitTimeout:
				return nil, ErrTimeout
			}
			// Signal deaths (exit code -1), a usage error, or any code we do not
			// know: report what the child said, never remember it.
			return nil, fmt.Errorf("%w: extractor %v: %s", ErrExtractorFailed, ee, printable(errb.Bytes()))
		}
		return nil, fmt.Errorf("%w: %v", ErrExtractorFailed, werr)
	}
	data := out.Bytes()
	if len(data) == 0 || (data[0] != '0' && data[0] != '1') {
		return nil, fmt.Errorf("%w: unreadable extractor output", ErrExtractorFailed)
	}
	return data, nil
}

// printable reduces untrusted child stderr to a short, ASCII-only diagnostic.
func printable(b []byte) string {
	var out []byte
	for _, c := range b {
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		}
		if len(out) >= 160 {
			break
		}
	}
	return string(out)
}

// cappedBuffer keeps at most max bytes, discards the rest and closes overflow
// the first time more than max bytes are written.
type cappedBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	max      int
	over     bool
	overflow chan struct{}
}

func newCappedBuffer(max int) *cappedBuffer {
	return &cappedBuffer{max: max, overflow: make(chan struct{})}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.max - c.buf.Len()
	if len(p) > room {
		if room > 0 {
			c.buf.Write(p[:room])
		}
		if !c.over {
			c.over = true
			close(c.overflow)
		}
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

func (c *cappedBuffer) overflowed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.over
}
