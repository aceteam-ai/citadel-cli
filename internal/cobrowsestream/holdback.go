package cobrowsestream

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	holdbackDelay    = 2 * time.Second
	maxHoldbackBytes = 24 << 20
)

var (
	errHoldbackPaused   = errors.New("recording is paused")
	errHoldbackInvalid  = errors.New("invalid recording frame")
	errHoldbackOverflow = errors.New("recording hold-back buffer full")
)

type heldFrame struct {
	capturedAt time.Time
	data       []byte
}

// frameHoldback keeps recent frames in memory until they are old enough for
// encoding. Pause discards every pending frame and blocks new frames until an
// explicit resume. Pause signals immediately, including while an encoder
// callback holds mu, so no later queued frame is handed to that callback.
type frameHoldback struct {
	mu             sync.Mutex
	pauseRequested atomic.Bool
	frames         []heldFrame
	bytes          int
	paused         bool
}

func (b *frameHoldback) push(capturedAt time.Time, frame []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.paused || b.pauseRequested.Load() {
		return errHoldbackPaused
	}
	if capturedAt.IsZero() || len(frame) == 0 ||
		(len(b.frames) > 0 && capturedAt.Before(b.frames[len(b.frames)-1].capturedAt)) {
		b.pauseLocked()
		return errHoldbackInvalid
	}
	if len(frame) > maxHoldbackBytes-b.bytes {
		b.pauseLocked()
		return errHoldbackOverflow
	}
	b.frames = append(b.frames, heldFrame{capturedAt: capturedAt, data: bytes.Clone(frame)})
	b.bytes += len(frame)
	return nil
}

// flush gives the encoder only frames at least two seconds old. A callback
// failure drops the rest and leaves recording paused for explicit recovery.
func (b *frameHoldback) flush(now time.Time, encode func([]byte) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.paused || b.pauseRequested.Load() {
		b.pauseLocked()
		return errHoldbackPaused
	}
	for len(b.frames) > 0 && now.Sub(b.frames[0].capturedAt) >= holdbackDelay {
		if b.pauseRequested.Load() {
			b.pauseLocked()
			return errHoldbackPaused
		}
		frame := b.frames[0]
		if err := encode(frame.data); err != nil {
			b.pauseLocked()
			return err
		}
		b.bytes -= len(frame.data)
		b.frames[0] = heldFrame{}
		b.frames = b.frames[1:]
	}
	return nil
}

func (b *frameHoldback) pause() {
	b.pauseRequested.Store(true)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pauseLocked()
}

func (b *frameHoldback) resume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.frames = nil
	b.bytes = 0
	b.paused = false
	b.pauseRequested.Store(false)
}

func (b *frameHoldback) pauseLocked() {
	b.frames = nil
	b.bytes = 0
	b.paused = true
	b.pauseRequested.Store(true)
}
