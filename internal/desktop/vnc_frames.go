package desktop

import (
	"bytes"
	"image"
	"io"
	"sync"
	"time"
)

// bufferCapturer is implemented by capturers that can fill a caller-owned
// pixel buffer instead of allocating one per frame. buf may be nil or too
// small, in which case the capturer allocates. The returned Pix may alias buf.
type bufferCapturer interface {
	CaptureInto(buf []byte) (*CaptureResult, error)
}

// frameSender owns the per-connection frame state of one RFB session: the
// pending FramebufferUpdateRequest, the diff baseline, the reusable buffers
// and the continuous ZRLE stream.
//
// It honors the FPS ticker: a client request is only recorded when it
// arrives, and the screen is captured at most once per tick. An incremental
// request for an unchanged screen is held (RFC 6143 lets the server delay an
// incremental update until something changes) and retried on the next tick,
// instead of answering with an empty update that the client immediately
// re-requests.
type frameSender struct {
	capturer Capturer
	logger   Logger
	conn     io.Writer
	writeMu  *sync.Mutex
	useZRLE  func() bool

	// pending is true while a client request is waiting for an update;
	// pendingFull is true when any of the merged requests was non-incremental.
	pending     bool
	pendingFull bool

	// prev is the last frame sent (native BGRX), the diff baseline. spare is
	// a buffer no longer referenced by anything, handed to the capturer for
	// the next frame.
	prev  []byte
	spare []byte

	out  bytes.Buffer
	zEnc *zrleEncoder

	captureFailing bool
}

// run processes requests and ticks until stop is closed or a write fails.
func (f *frameSender) run(stop <-chan struct{}, requests <-chan bool, ticks <-chan time.Time) {
	for {
		select {
		case <-stop:
			return
		case incremental := <-requests:
			f.request(incremental)
		case <-ticks:
			if err := f.tick(); err != nil {
				return // connection dead
			}
		}
	}
}

// request merges a FramebufferUpdateRequest into the pending one. A full
// request is never downgraded by a later incremental one.
func (f *frameSender) request(incremental bool) {
	f.pending = true
	if !incremental {
		f.pendingFull = true
	}
}

// tick captures and sends at most one update for the pending request. It
// returns an error only when writing to the connection failed.
func (f *frameSender) tick() error {
	if !f.pending {
		return nil
	}
	frame, err := f.capture()
	if err != nil {
		// Keep the request pending and retry on the next tick; log only the
		// first failure of a run so a persistent error does not flood.
		if !f.captureFailing {
			f.logger.Printf("capture error: %v", err)
			f.captureFailing = true
		}
		return nil
	}
	f.captureFailing = false

	frameW, frameH := frame.Width(), frame.Height()
	var rects []image.Rectangle
	if f.pendingFull || f.prev == nil {
		rects = []image.Rectangle{image.Rect(0, 0, frameW, frameH)}
	} else {
		rects = dirtyTiles(f.prev, frame.Pix, frameW, frameH)
	}
	if len(rects) == 0 {
		// Nothing changed: hold the request for the next tick and keep the
		// captured buffer for reuse.
		f.spare = frame.Pix
		return nil
	}

	var enc *zrleEncoder
	if f.useZRLE != nil && f.useZRLE() {
		if f.zEnc == nil {
			f.zEnc = newZRLEEncoder()
		}
		enc = f.zEnc
	}

	f.writeMu.Lock()
	err = writeFramebufferUpdateRectsBuf(f.conn, &f.out, frame.Pix, frameW, rects, enc)
	f.writeMu.Unlock()
	if err != nil {
		return err
	}

	// The new frame becomes the baseline; the old baseline is free to reuse.
	f.spare, f.prev = f.prev, frame.Pix
	f.pending = false
	f.pendingFull = false
	return nil
}

func (f *frameSender) capture() (*CaptureResult, error) {
	if bc, ok := f.capturer.(bufferCapturer); ok {
		// spare is replaced on every successful tick, so it never aliases a
		// buffer still in use as the baseline.
		return bc.CaptureInto(f.spare)
	}
	return f.capturer.Capture()
}

func (f *frameSender) close() {
	if f.zEnc != nil {
		f.zEnc.Close()
		f.zEnc = nil
	}
}
