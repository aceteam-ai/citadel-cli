package desktop

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"sync"
	"testing"
	"time"
)

// fakeFrameCapturer returns a solid frame whose colour the test controls, and
// records how many captures ran and which buffers it was handed.
type fakeFrameCapturer struct {
	w, h     int
	color    byte
	fail     bool
	captures int
	given    [][]byte
	returned [][]byte
}

func (f *fakeFrameCapturer) Init() error { return nil }
func (f *fakeFrameCapturer) Close()      {}
func (f *fakeFrameCapturer) Capture() (*CaptureResult, error) {
	return f.CaptureInto(nil)
}

func (f *fakeFrameCapturer) CaptureInto(buf []byte) (*CaptureResult, error) {
	f.captures++
	f.given = append(f.given, buf)
	if f.fail {
		return nil, errors.New("capture failed")
	}
	size := f.w * f.h * 4
	if cap(buf) < size {
		buf = make([]byte, size)
	}
	buf = buf[:size]
	for i := range buf {
		buf[i] = f.color
	}
	f.returned = append(f.returned, buf)
	return &CaptureResult{Pix: buf, Rect: image.Rect(0, 0, f.w, f.h)}, nil
}

type countingLogger struct{ n int }

func (c *countingLogger) Printf(string, ...interface{}) { c.n++ }

func newTestSender(c Capturer, out *bytes.Buffer) *frameSender {
	return &frameSender{
		capturer: c,
		logger:   &countingLogger{},
		conn:     out,
		writeMu:  &sync.Mutex{},
	}
}

// updates parses the FramebufferUpdate messages in out and returns the rect
// count of each.
func updates(t *testing.T, out []byte) []int {
	t.Helper()
	var counts []int
	for len(out) > 0 {
		if len(out) < 4 || out[0] != 0 {
			t.Fatalf("malformed update stream")
		}
		n := int(binary.BigEndian.Uint16(out[2:4]))
		out = out[4:]
		for i := 0; i < n; i++ {
			w := int(binary.BigEndian.Uint16(out[4:6]))
			h := int(binary.BigEndian.Uint16(out[6:8]))
			out = out[12+w*h*4:]
		}
		counts = append(counts, n)
	}
	return counts
}

func TestFrameSenderCapturesOnlyOnTicks(t *testing.T) {
	fc := &fakeFrameCapturer{w: 8, h: 8}
	var out bytes.Buffer
	fs := newTestSender(fc, &out)

	// Requests alone never capture: the FPS ticker drives capture.
	fs.request(false)
	fs.request(true)
	fs.request(true)
	if fc.captures != 0 {
		t.Fatalf("captured %d times before any tick", fc.captures)
	}

	// A tick with no pending request does nothing either.
	fs2 := newTestSender(&fakeFrameCapturer{w: 8, h: 8}, &bytes.Buffer{})
	if err := fs2.tick(); err != nil || fs2.capturer.(*fakeFrameCapturer).captures != 0 {
		t.Fatal("tick without a pending request should not capture")
	}

	// The merged request (full wins) is served on the first tick.
	if err := fs.tick(); err != nil {
		t.Fatal(err)
	}
	if got := updates(t, out.Bytes()); len(got) != 1 || got[0] != 1 {
		t.Fatalf("want one full update, got %v", got)
	}
	if fs.pending {
		t.Fatal("request should be cleared after an update is sent")
	}
}

func TestFrameSenderHoldsIncrementalRequestWhenUnchanged(t *testing.T) {
	fc := &fakeFrameCapturer{w: 8, h: 8}
	var out bytes.Buffer
	fs := newTestSender(fc, &out)

	fs.request(false)
	if err := fs.tick(); err != nil {
		t.Fatal(err)
	}
	first := out.Len()

	// Unchanged screen: an incremental request gets no empty reply; it is
	// held and retried once per tick.
	fs.request(true)
	for i := 0; i < 3; i++ {
		if err := fs.tick(); err != nil {
			t.Fatal(err)
		}
	}
	if out.Len() != first {
		t.Fatalf("sent %d bytes for an unchanged screen", out.Len()-first)
	}
	if !fs.pending {
		t.Fatal("incremental request should stay pending while nothing changed")
	}
	if fc.captures != 4 {
		t.Fatalf("captures = %d, want one per tick (4)", fc.captures)
	}

	// Once the screen changes, the next tick answers it.
	fc.color = 0xff
	if err := fs.tick(); err != nil {
		t.Fatal(err)
	}
	got := updates(t, out.Bytes())
	if len(got) != 2 || got[1] == 0 {
		t.Fatalf("want a non-empty second update, got %v", got)
	}
	if fs.pending {
		t.Fatal("request should be cleared after the change was sent")
	}
}

func TestFrameSenderFullRequestAlwaysAnswered(t *testing.T) {
	fc := &fakeFrameCapturer{w: 8, h: 8}
	var out bytes.Buffer
	fs := newTestSender(fc, &out)
	fs.request(false)
	_ = fs.tick()
	// A full request on an unchanged screen still gets the full frame.
	fs.request(true)
	fs.request(false)
	_ = fs.tick()
	if got := updates(t, out.Bytes()); len(got) != 2 || got[1] != 1 {
		t.Fatalf("want two full updates, got %v", got)
	}
}

func TestFrameSenderReusesFrameBuffers(t *testing.T) {
	fc := &fakeFrameCapturer{w: 8, h: 8}
	var out bytes.Buffer
	fs := newTestSender(fc, &out)

	for i := 0; i < 6; i++ {
		fc.color = byte(i) // every tick changes the screen
		fs.request(true)
		if err := fs.tick(); err != nil {
			t.Fatal(err)
		}
	}
	// After the first two frames the sender always hands back a buffer it
	// owns, so captures stop allocating and the two buffers alternate.
	distinct := map[*byte]bool{}
	for i, b := range fc.returned {
		distinct[&b[0]] = true
		if i >= 2 && fc.given[i] == nil {
			t.Fatalf("capture %d got no reusable buffer", i)
		}
	}
	if len(distinct) != 2 {
		t.Fatalf("frames used %d distinct buffers, want 2", len(distinct))
	}
	// The spare buffer must never be the diff baseline.
	if &fs.spare[0] == &fs.prev[0] {
		t.Fatal("spare buffer aliases the baseline")
	}
}

func TestFrameSenderUnchangedFrameDoesNotClobberBaseline(t *testing.T) {
	fc := &fakeFrameCapturer{w: 8, h: 8}
	var out bytes.Buffer
	fs := newTestSender(fc, &out)
	fs.request(false)
	_ = fs.tick() // baseline: colour 0
	fc.color = 1
	fs.request(true)
	_ = fs.tick() // baseline: colour 1, spare: colour-0 buffer
	fs.request(true)
	_ = fs.tick() // unchanged capture lands in the spare buffer
	if fs.prev[0] != 1 {
		t.Fatalf("baseline changed to %d by an unsent capture", fs.prev[0])
	}
}

func TestFrameSenderKeepsRequestOnCaptureError(t *testing.T) {
	fc := &fakeFrameCapturer{w: 8, h: 8, fail: true}
	var out bytes.Buffer
	fs := newTestSender(fc, &out)
	logger := fs.logger.(*countingLogger)
	fs.request(false)
	for i := 0; i < 3; i++ {
		if err := fs.tick(); err != nil {
			t.Fatal(err)
		}
	}
	if !fs.pending || out.Len() != 0 {
		t.Fatal("a failed capture should keep the request pending")
	}
	if logger.n != 1 {
		t.Fatalf("logged %d capture errors, want 1 per failing run", logger.n)
	}
	fc.fail = false
	_ = fs.tick()
	if fs.pending || out.Len() == 0 {
		t.Fatal("request should be answered once capture recovers")
	}
}

func TestFrameSenderRunStopsAndServesOnTicks(t *testing.T) {
	fc := &fakeFrameCapturer{w: 8, h: 8}
	var out bytes.Buffer
	fs := newTestSender(fc, &out)
	stop := make(chan struct{})
	reqs := make(chan bool) // unbuffered: the send returns once run took it
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		fs.run(stop, reqs, ticks)
		close(done)
	}()
	reqs <- false
	ticks <- time.Now()
	ticks <- time.Now() // the loop has handled the previous tick
	close(stop)
	<-done
	if fc.captures != 1 || out.Len() == 0 {
		t.Fatalf("captures = %d, out = %d bytes", fc.captures, out.Len())
	}
}
