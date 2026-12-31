package cobrowsestream

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const maxRecordingDuration = 15 * time.Minute
const maxRecordingBytes int64 = 48 << 20

// FrameRecorder joins the hold-back queue, bounded encoder and private files.
// A later CDP worker supplies verified frames and calls Flush on a timer. This
// type is internal and grants no node recording action or feature by itself.
type FrameRecorder struct {
	mu           sync.Mutex
	pausePending atomic.Int32
	hold         frameHoldback
	artifacts    *RecordingArtifacts
	ctx          context.Context
	start        time.Time
	duration     time.Duration
	byteCap      int64
	written      int64
	encoder      *SegmentEncoder
	file         *os.File
	openedAt     time.Time
}

// RequestPause synchronously prevents any further held frame from reaching
// the encoder. The capture worker completes the segment and timeline pause.
func (r *FrameRecorder) RequestPause() {
	if r != nil {
		r.hold.pauseRequested.Store(true)
	}
}

func NewFrameRecorder(ctx context.Context, artifacts *RecordingArtifacts, start time.Time, duration time.Duration, byteCap int64) (*FrameRecorder, error) {
	if ctx == nil || artifacts == nil || start.IsZero() || duration < time.Second || duration > maxRecordingDuration || byteCap <= 0 || byteCap > maxRecordingBytes {
		return nil, fmt.Errorf("invalid recorder budget")
	}
	return &FrameRecorder{artifacts: artifacts, ctx: ctx, start: start, duration: duration, byteCap: byteCap}, nil
}

// Push copies one verified JPEG into memory. Invalid or oversized frames pause
// capture and drop all queued frames before the encoder can receive them.
func (r *FrameRecorder) Push(at time.Time, jpeg []byte) error {
	if r == nil || at.Before(r.start) || at.Sub(r.start) > r.duration || len(jpeg) > maxJPEGBytes {
		if r != nil {
			_ = r.Pause("invalid_frame", pauseTime(at))
		}
		return fmt.Errorf("recording frame is outside its budget")
	}
	if err := r.hold.push(at, jpeg); err != nil {
		if !errors.Is(err, errHoldbackPaused) {
			_ = r.Pause("invalid_frame", pauseTime(at))
		}
		return err
	}
	return nil
}

func pauseTime(at time.Time) time.Time {
	if at.IsZero() {
		return time.Now()
	}
	return at
}

// Flush releases only frames that have spent two seconds in memory. The later
// worker calls this even when the browser stops sending frames.
func (r *FrameRecorder) Flush(now time.Time) error {
	if r == nil || now.IsZero() {
		return fmt.Errorf("invalid recorder clock")
	}
	if now.Sub(r.start) > r.duration {
		_ = r.Pause("time_limit", now)
		return fmt.Errorf("recording time limit reached")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.encoder != nil && now.Sub(r.openedAt) >= 25*time.Second {
		if err := r.finish(false); err != nil {
			_ = r.pauseLocked("capture_error", now)
			return err
		}
	}
	err := r.hold.flush(now, func(jpeg []byte) error {
		return r.encode(jpeg, now)
	})
	if err != nil && !errors.Is(err, errHoldbackPaused) {
		_ = r.pauseLocked("capture_error", now)
	}
	return err
}

func (r *FrameRecorder) encode(jpeg []byte, now time.Time) error {
	if r.encoder != nil && r.encoder.frames >= r.encoder.maxFrames {
		if err := r.finish(false); err != nil {
			return err
		}
	}
	if r.encoder == nil {
		remaining := r.byteCap - r.written
		if remaining <= 0 {
			return fmt.Errorf("recording byte limit reached")
		}
		if remaining > MaxSegmentBytes {
			remaining = MaxSegmentBytes
		}
		f, _, err := r.artifacts.BeginSegment()
		if err != nil {
			return err
		}
		r.file = f
		r.encoder, err = NewSegmentEncoder(r.ctx, f, 30*time.Second, remaining)
		if err != nil {
			_ = r.artifacts.FinishSegment(true)
			r.file = nil
			return err
		}
		r.openedAt = now
	}
	return r.encoder.WriteJPEG(jpeg)
}

// finish runs under mu. A failed encoder leaves no partial WebM, and only a
// verified finalized file counts against the recording's total byte budget.
func (r *FrameRecorder) finish(discard bool) error {
	if r.encoder == nil {
		return nil
	}
	e, f := r.encoder, r.file
	r.encoder, r.file = nil, nil
	r.openedAt = time.Time{}
	if discard || e.closed {
		e.Abort()
		return r.artifacts.FinishSegment(true)
	}
	if err := e.Close(); err != nil {
		return errors.Join(err, r.artifacts.FinishSegment(true))
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, r.artifacts.FinishSegment(true))
	}
	if err := r.artifacts.FinishSegment(false); err != nil {
		return err
	}
	r.written += info.Size()
	return nil
}

// Pause signals the hold-back queue before waiting for an in-flight drain.
// Lifecycle transitions and Flush take mu before the hold-back lock.
func (r *FrameRecorder) Pause(reason string, now time.Time) error {
	if r == nil {
		return fmt.Errorf("recorder is nil")
	}
	r.pausePending.Add(1)
	defer r.pausePending.Add(-1)
	r.hold.pauseRequested.Store(true)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pauseLocked(reason, now)
}

func (r *FrameRecorder) pauseLocked(reason string, now time.Time) error {
	r.hold.pause()
	err := r.finish(false)
	r.artifacts.mu.Lock()
	paused := r.artifacts.state == recordingPaused
	r.artifacts.mu.Unlock()
	if paused {
		return err
	}
	return errors.Join(err, r.artifacts.Pause(reason, now))
}

func (r *FrameRecorder) Resume(now time.Time) error {
	if r == nil {
		return fmt.Errorf("recorder is nil")
	}
	if now.IsZero() || now.Before(r.start) || now.After(r.start.Add(r.duration)) {
		return fmt.Errorf("recording time limit reached")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pausePending.Load() != 0 {
		return fmt.Errorf("recording pause is pending")
	}
	if err := r.artifacts.Resume(now); err != nil {
		return err
	}
	r.hold.resume()
	return nil
}

func (r *FrameRecorder) Stop(now time.Time) error {
	if r == nil {
		return fmt.Errorf("recorder is nil")
	}
	r.pausePending.Add(1)
	defer r.pausePending.Add(-1)
	r.hold.pauseRequested.Store(true)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hold.pause()
	err := r.finish(false)
	return errors.Join(err, r.artifacts.Stop(now))
}
