package cobrowsestream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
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
	err           error
}

// StartFrameCapture attaches a separate screencast to an already resolved page
// target. The existing CDP mask worker verifies frames before the callback.
func StartFrameCapture(ctx context.Context, targetURL, allowedOrigin string, recorder *FrameRecorder) (*FrameCapture, error) {
	if ctx == nil || targetURL == "" || recorder == nil {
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
		if ctx.Err() != nil {
			return
		}
		if err := source.checkOrigin(); err != nil {
			select {
			case frameFailure <- err:
			default:
			}
			return
		}
		if err := recorder.Push(time.Now(), frame.jpeg); err != nil && !errors.Is(err, errHoldbackPaused) {
			select {
			case frameFailure <- err:
			default:
			}
		}
	}, maxCDPMessageBytes)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("attach recorder CDP: %w", err)
	}
	source.cdp = cdp
	if ctx.Err() != nil {
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("recording driver revoked: %w", ctx.Err())
	}
	if err := source.checkGate(); err != nil {
		cancel()
		cdp.Close()
		return nil, err
	}
	if err := cdp.startScreencast(70, 1280, 720, 1); err != nil {
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("start recorder screencast: %w", err)
	}
	if ctx.Err() != nil {
		cancel()
		cdp.Close()
		return nil, fmt.Errorf("recording driver revoked: %w", ctx.Err())
	}
	go source.run(ctx, frameFailure)
	return source, nil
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
			_ = s.recorder.Pause("capture_stopped", time.Now())
			return
		case <-s.cdp.Done():
			if ctx.Err() != nil {
				_ = s.recorder.Pause("capture_stopped", time.Now())
				return
			}
			s.fail(fmt.Errorf("recorder browser connection closed"), "browser_closed")
			return
		case err := <-frameFailure:
			s.fail(err, sourceFailureReason(err))
			return
		case now := <-ticker.C:
			if err := s.checkGate(); err != nil {
				s.fail(err, sourceFailureReason(err))
				return
			}
			if err := s.recorder.Flush(now); err != nil && !errors.Is(err, errHoldbackPaused) {
				s.fail(err, "capture_error")
				return
			}
		}
	}
}

func (s *FrameCapture) checkOrigin() error {
	err := verifyRecordingOrigin(s.cdp, s.allowedOrigin)
	if err != nil {
		// Pause first so a concurrent timer cannot release the held frames.
		_ = s.recorder.Pause(sourceFailureReason(err), time.Now())
	}
	return err
}

func (s *FrameCapture) checkGate() error {
	if err := s.checkOrigin(); err != nil {
		return err
	}
	if err := verifyRecordingSignals(s.cdp, s.allowedOrigin); err != nil {
		_ = s.recorder.Pause(sourceFailureReason(err), time.Now())
		return err
	}
	return nil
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
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	_ = s.recorder.Pause(reason, time.Now())
}

// Close detaches the recorder source, pauses capture and waits for the worker.
// The owner can then finalize with FrameRecorder.Stop or resume using a fresh
// guarded target attachment. It never exposes a partial segment as complete.
func (s *FrameCapture) Close() error {
	if s == nil {
		return nil
	}
	s.cancel()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
