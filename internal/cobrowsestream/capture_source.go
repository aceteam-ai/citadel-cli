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
	cdp           *cdpClient
	recorder      *FrameRecorder
	allowedOrigin string
	cancel        context.CancelFunc
	done          chan struct{}
	mu            sync.Mutex
	stopped       bool
	err           error
}

// StartFrameCapture attaches a separate screencast to an already resolved page
// target. The existing CDP mask worker verifies frames before the callback.
func StartFrameCapture(ctx context.Context, targetURL, allowedOrigin string, recorder *FrameRecorder) (*FrameCapture, error) {
	if ctx == nil || recorder == nil || !validCaptureTargetURL(targetURL) {
		return nil, fmt.Errorf("capture target and recorder are required")
	}
	allowedOrigin, err := validateRecordingOrigin(allowedOrigin)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, fmt.Errorf("recording driver revoked: %w", err)
	}
	source := &FrameCapture{recorder: recorder, allowedOrigin: allowedOrigin, cancel: cancel, done: make(chan struct{})}
	frameFailure := make(chan error, 1)
	cdp, err := dialCDPURL(targetURL, func(frame screencastFrame) {
		source.onVerifiedFrame(ctx, frame, frameFailure)
	}, maxCDPMessageBytes)
	if err != nil {
		source.detach()
		cancel()
		return nil, fmt.Errorf("attach recorder CDP: %w", err)
	}
	source.cdp = cdp
	if err := ctx.Err(); err != nil {
		source.detach()
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("recording driver revoked: %w", err)
	}
	cdp.setRecorderOriginGuard(source.onNavigation, source.captureAllowed)
	// Subscribe to navigation commits before the first origin read. Otherwise a
	// fast off-origin bounce can complete between the read and Page.enable.
	enableCtx, stopEnable := context.WithTimeout(ctx, 5*time.Second)
	_, err = cdp.command(enableCtx, "Page.enable", nil)
	stopEnable()
	if err != nil {
		source.detach()
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("enable recorder page: %w", err)
	}
	if err := source.checkGate(ctx); err != nil {
		source.detach()
		cancel()
		cdp.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		source.detach()
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("recording driver revoked: %w", err)
	}
	if err := cdp.startScreencast(70, 1280, 720, 1); err != nil {
		source.detach()
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("start recorder screencast: %w", err)
	}
	if err := ctx.Err(); err != nil {
		source.detach()
		cancel()
		cdp.stopScreencast()
		cdp.Close()
		return nil, fmt.Errorf("recording driver revoked: %w", err)
	}
	if err := source.checkGate(ctx); err != nil {
		source.detach()
		cancel()
		cdp.stopScreencast()
		cdp.Close()
		return nil, err
	}
	go source.run(ctx, frameFailure)
	return source, nil
}

// onVerifiedFrame checks the live recording gate before the frame can enter
// holdback. The ticker alone cannot guard frames while Flush is blocked.
func (s *FrameCapture) onVerifiedFrame(ctx context.Context, frame screencastFrame, frameFailure chan<- error) {
	if ctx.Err() != nil {
		return
	}
	if err := s.checkGate(ctx); err != nil {
		select {
		case frameFailure <- err:
		default:
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	s.accept(frame, frameFailure)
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

// onNavigation runs on the CDP read loop. Once an unsafe main-frame commit is
// observed, a later return to the allowed origin cannot release held images.
func (s *FrameCapture) onNavigation(raw string, readable bool) {
	var err error
	if !readable || recordingOrigin(raw) == "" {
		err = errRecordingOriginUnreadable
	} else if recordingOrigin(raw) != s.allowedOrigin {
		err = errRecordingOffOrigin
	}
	if err == nil {
		return
	}
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		pauseErr := s.recorder.Pause(sourceFailureReason(err), time.Now())
		s.err = errors.Join(s.err, err, pauseErr)
	}
	s.mu.Unlock()
}

func (s *FrameCapture) captureAllowed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.stopped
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
			s.fail(err, sourceFailureReason(err))
			return
		case now := <-ticker.C:
			if ctx.Err() != nil {
				s.fail(nil, "capture_stopped")
				return
			}
			if err := s.checkGate(ctx); err != nil {
				s.fail(err, sourceFailureReason(err))
				return
			}
			if !s.captureAllowed() {
				continue
			}
			// Flush may wait for the encoder. Do not hold the source lock while
			// a frame callback checks signals and requests an immediate pause.
			err := s.recorder.Flush(now)
			if err != nil && !errors.Is(err, errHoldbackPaused) {
				s.fail(err, "capture_error")
				return
			}
		}
	}
}

func (s *FrameCapture) checkOrigin(ctx context.Context) error {
	s.mu.Lock()
	if s.stopped || ctx.Err() != nil {
		if ctx.Err() != nil {
			s.stopped = true
		}
		err := s.err
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	err := verifyRecordingOrigin(ctx, s.cdp, s.allowedOrigin)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return s.err
	}
	// A canceled frame-tree read is a clean stop unless it already found an
	// off-origin frame. Close sets stopped before canceling this context.
	if ctx.Err() != nil && !errors.Is(err, errRecordingOffOrigin) {
		s.stopped = true
		return nil
	}
	if err != nil {
		s.stopped = true
		pauseErr := s.recorder.Pause(sourceFailureReason(err), time.Now())
		s.err = errors.Join(err, pauseErr)
	}
	return s.err
}

func (s *FrameCapture) checkGate(ctx context.Context) error {
	if err := s.checkOrigin(ctx); err != nil {
		return err
	}
	if !s.captureAllowed() {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.err
	}
	err := verifyRecordingSignals(s.cdp, s.allowedOrigin)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return s.err
	}
	if ctx.Err() != nil {
		s.stopped = true
		return nil
	}
	if err != nil {
		s.stopped = true
		pauseErr := s.recorder.Pause(sourceFailureReason(err), time.Now())
		s.err = errors.Join(s.err, err, pauseErr)
	}
	return s.err
}

func sourceFailureReason(err error) string {
	if errors.Is(err, errRecordingOffOrigin) {
		return "off_origin"
	}
	if errors.Is(err, errRecordingOriginUnreadable) {
		return "origin_unreadable"
	}
	if errors.Is(err, errRecordingCredentialField) {
		return "credential_field"
	}
	if errors.Is(err, errRecordingSignalUnreadable) {
		return "signal_unreadable"
	}
	return "capture_error"
}

func (s *FrameCapture) fail(err error, reason string) {
	s.detach()
	pauseErr := s.recorder.Pause(reason, time.Now())
	s.mu.Lock()
	s.err = errors.Join(s.err, err, pauseErr)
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
