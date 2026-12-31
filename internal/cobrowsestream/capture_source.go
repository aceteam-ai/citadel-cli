package cobrowsestream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
)

// FrameCapture is a dedicated CDP connection for one recorder. It does not
// attach a viewer or dispatch browser input. The caller must validate the
// active page target, driver and origin before starting it; no node action
// exposes this helper until those guards are wired.
type FrameCapture struct {
	cdp      *cdpClient
	recorder *FrameRecorder
	cancel   context.CancelFunc
	done     chan struct{}
	mu       sync.Mutex
	stopped  bool
	err      error
}

// StartFrameCapture attaches a separate screencast to an already resolved page
// target. The existing CDP mask worker verifies frames before the callback.
func StartFrameCapture(ctx context.Context, targetURL string, recorder *FrameRecorder) (*FrameCapture, error) {
	if ctx == nil || recorder == nil || !validCaptureTargetURL(targetURL) {
		return nil, fmt.Errorf("capture target and recorder are required")
	}
	ctx, cancel := context.WithCancel(ctx)
	source := &FrameCapture{recorder: recorder, cancel: cancel, done: make(chan struct{})}
	frameFailure := make(chan error, 1)
	cdp, err := dialCDPURL(targetURL, func(frame screencastFrame) {
		source.accept(frame, frameFailure)
	}, maxCDPMessageBytes)
	if err != nil {
		source.detach()
		cancel()
		return nil, fmt.Errorf("attach recorder CDP: %w", err)
	}
	source.cdp = cdp
	if err := cdp.startScreencast(70, 1280, 720, 1); err != nil {
		source.detach()
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("start recorder screencast: %w", err)
	}
	go source.run(ctx, frameFailure)
	return source, nil
}

func validCaptureTargetURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ws" || u.User != nil || u.Opaque != "" || strings.Contains(raw, "#") {
		return false
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.IsLoopback() || addr.Zone() != "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && (n <= 65535 || cdppipe.IsHandle(n))
}

func (s *FrameCapture) detach() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

func (s *FrameCapture) accept(frame screencastFrame, frameFailure chan<- error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	if err := s.recorder.Push(time.Now(), frame.jpeg); err != nil && !errors.Is(err, errHoldbackPaused) {
		select {
		case frameFailure <- err:
		default:
		}
	}
}

func (s *FrameCapture) run(ctx context.Context, frameFailure <-chan error) {
	defer close(s.done)
	defer s.cdp.Close()
	defer s.cdp.stopScreencast()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.fail(nil, "capture_stopped")
			return
		case <-s.cdp.Done():
			if ctx.Err() != nil {
				s.fail(nil, "capture_stopped")
				return
			}
			s.fail(fmt.Errorf("recorder browser connection closed"), "browser_closed")
			return
		case err := <-frameFailure:
			s.fail(err, "capture_error")
			return
		case now := <-ticker.C:
			s.mu.Lock()
			var err error
			if !s.stopped {
				err = s.recorder.Flush(now)
			}
			s.mu.Unlock()
			if err != nil && !errors.Is(err, errHoldbackPaused) {
				s.fail(err, "capture_error")
				return
			}
		}
	}
}

func (s *FrameCapture) fail(err error, reason string) {
	s.detach()
	pauseErr := s.recorder.Pause(reason, time.Now())
	s.mu.Lock()
	s.err = errors.Join(err, pauseErr)
	s.mu.Unlock()
}

// Close detaches the recorder source, pauses capture and waits for the worker.
// The owner can then finalize with FrameRecorder.Stop or resume using a fresh
// guarded target attachment. It never exposes a partial segment as complete.
func (s *FrameCapture) Close() error {
	if s == nil {
		return nil
	}
	s.detach()
	s.cancel()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
