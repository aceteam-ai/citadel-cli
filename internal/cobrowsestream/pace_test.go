package cobrowsestream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Two-speed frame pacing (citadel-cli#1631): the writer caps sent frames at
// MaxFPS (10 by default) while the stream is ACTIVE and WatchFPS (2 by default)
// while merely watched, never resends a byte-identical frame, and still delivers
// the settled frame once motion stops. CDP acks stay immediate.
//
// Frames are logged by a background reader goroutine that never sets a read
// deadline: gorilla v1.5 sticky read errors make a deadline-poisoned connection
// unusable for later phases, so phase windows are measured by snapshotting the
// log after a sleep instead of reading until a deadline expires.

type loggedFrame struct {
	at   time.Time
	data []byte
}

type frameLog struct {
	mu     sync.Mutex
	frames []loggedFrame
}

// startFrameLog logs every BINARY frame the viewer receives until the
// connection closes.
func startFrameLog(t *testing.T, conn *websocket.Conn) *frameLog {
	t.Helper()
	l := &frameLog{}
	go func() {
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt != websocket.BinaryMessage {
				continue
			}
			l.mu.Lock()
			l.frames = append(l.frames, loggedFrame{at: time.Now(), data: data})
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *frameLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.frames)
}

// since returns the frames logged after the first n frames at snapshot time.
func (l *frameLog) since(n int) []loggedFrame {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n >= len(l.frames) {
		return nil
	}
	out := make([]loggedFrame, len(l.frames)-n)
	copy(out, l.frames[n:])
	return out
}

func dialViewerQuery(t *testing.T, ts *httptest.Server, query string) *websocket.Conn {
	t.Helper()
	u := "ws" + strings.TrimPrefix(ts.URL, "http") + StreamPath + "?" + query
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		t.Fatalf("dial viewer: %v", err)
	}
	return conn
}

func readInitFrame(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	mt, _, err := conn.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("init: type=%d err=%v", mt, err)
	}
	_ = conn.SetReadDeadline(time.Time{})
}

func sendViewerInput(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	in, _ := json.Marshal(InputMessage{Type: InputTypeMouse, Event: "mouseMoved", X: 0.5, Y: 0.5})
	if err := conn.WriteMessage(websocket.TextMessage, in); err != nil {
		t.Fatalf("send input: %v", err)
	}
	// Give the reader goroutine a moment to record the input before we measure.
	time.Sleep(100 * time.Millisecond)
}

func uniqueFrames() func(int) []byte {
	return func(seq int) []byte { return []byte(fmt.Sprintf("frame-%d", seq)) }
}

// TestPacingCapsActiveAndWatchingRates: a ~60 fps fake source is delivered at
// no more than WatchFPS while idle and no more than MaxFPS after viewer input.
func TestPacingCapsActiveAndWatchingRates(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 16 * time.Millisecond // ~60 fps source, ack-independent
	f.frameData = uniqueFrames()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarnessCfg(t, Config{}, sess, f) // defaults: 10 fps active, 2 fps watching

	conn := dialViewerQuery(t, ts, "id=cb-pace")
	defer conn.Close()
	readInitFrame(t, conn)
	log := startFrameLog(t, conn)

	// Watching phase: no viewer input and no agent action -> 2 fps cap.
	time.Sleep(2200 * time.Millisecond)
	watching := log.since(0)
	f.mu.Lock()
	acks := f.acks
	f.mu.Unlock()
	if acks < 60 {
		t.Fatalf("fake source only emitted %d frames in ~2.2s; the pacing test proves nothing", acks)
	}
	if len(watching) < 2 {
		t.Fatalf("watching phase delivered %d frames, want >= 2 (stream must stay alive)", len(watching))
	}
	if len(watching) > 9 {
		t.Fatalf("watching phase delivered %d frames in 2.2s, want <= 9 (2 fps cap)", len(watching))
	}
	for i := 1; i < len(watching); i++ {
		if gap := watching[i].at.Sub(watching[i-1].at); gap < 300*time.Millisecond {
			t.Fatalf("watching frames %d and %d arrived %v apart, want >= ~500ms (2 fps)", i, i+1, gap)
		}
	}

	// Active phase: the viewer just sent input -> 10 fps cap.
	sendViewerInput(t, conn)
	base := log.count()
	time.Sleep(1300 * time.Millisecond)
	active := log.since(base)
	if len(active) < 9 {
		t.Fatalf("active phase delivered %d frames in 1.3s, want >= 9 (10 fps cap)", len(active))
	}
	if len(active) > 20 {
		t.Fatalf("active phase delivered %d frames in 1.3s, want <= 20 (10 fps cap; 60 fps source leaked)", len(active))
	}
}

// TestIdenticalFramesAreNeverResent: a source repainting one constant image
// sends exactly one binary frame to the viewer.
func TestIdenticalFramesAreNeverResent(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 20 * time.Millisecond
	f.emitCount = 20 // constant f.jpeg for every frame
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarnessCfg(t, Config{}, sess, f)

	conn := dialViewerQuery(t, ts, "id=cb-identical")
	defer conn.Close()
	readInitFrame(t, conn)
	log := startFrameLog(t, conn)

	time.Sleep(1500 * time.Millisecond)
	f.mu.Lock()
	acks := f.acks
	f.mu.Unlock()
	if acks < 20 {
		t.Fatalf("source emitted only %d frames, want 20", acks)
	}
	if n := log.count(); n != 1 {
		t.Fatalf("viewer received %d binary frames for 20 identical ones, want exactly 1", n)
	}
}

// TestTrailingFrameArrivesAfterMotionStops: the last distinct frame is still
// delivered once motion stops, even if it arrived mid-interval.
func TestTrailingFrameArrivesAfterMotionStops(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 16 * time.Millisecond
	f.emitCount = 25
	f.frameData = uniqueFrames()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarnessCfg(t, Config{}, sess, f)

	conn := dialViewerQuery(t, ts, "id=cb-trailing")
	defer conn.Close()
	readInitFrame(t, conn)
	log := startFrameLog(t, conn)

	trailing := []byte("frame-25")
	deadline := time.Now().Add(3 * time.Second)
	got := false
	for !got && time.Now().Before(deadline) {
		l := log.since(0)
		for _, fr := range l {
			if bytes.Equal(fr.data, trailing) {
				got = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !got {
		t.Fatal("the settled frame never arrived after motion stopped")
	}
}

// TestCDPAcksStayImmediateWhileWriterPaces: pacing lives only in the writer;
// every screencast frame is acked at once so CDP never pauses the capture.
func TestCDPAcksStayImmediateWhileWriterPaces(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 16 * time.Millisecond
	f.emitCount = 40
	f.frameData = uniqueFrames()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarnessCfg(t, Config{}, sess, f)

	conn := dialViewerQuery(t, ts, "id=cb-ack")
	defer conn.Close()
	readInitFrame(t, conn)
	// Drain so the writer never blocks on a full viewer buffer; the ack count
	// is what this test pins.
	startFrameLog(t, conn)

	time.Sleep(1200 * time.Millisecond)
	f.mu.Lock()
	acks := f.acks
	f.mu.Unlock()
	if acks < 38 {
		t.Fatalf("CDP acked %d of 40 frames in 1.2s; acks must stay immediate while the writer paces", acks)
	}
}

// TestMaxFPSHintCapsActiveRate: a max_fps=5 hint from the stream starter caps
// the active rate at 5 fps even though the server default is 10.
func TestMaxFPSHintCapsActiveRate(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 16 * time.Millisecond
	f.frameData = uniqueFrames()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarnessCfg(t, Config{}, sess, f)

	conn := dialViewerQuery(t, ts, "id=cb-hint&max_fps=5")
	defer conn.Close()
	readInitFrame(t, conn)
	log := startFrameLog(t, conn)

	sendViewerInput(t, conn) // active phase
	base := log.count()
	time.Sleep(1600 * time.Millisecond)
	got := log.since(base)
	// 5 fps delivers ~8 frames in 1.6s; the uncapped 10 fps would deliver ~16.
	if len(got) < 5 {
		t.Fatalf("capped active phase delivered %d frames in 1.6s, want >= 5 (5 fps)", len(got))
	}
	if len(got) > 11 {
		t.Fatalf("capped active phase delivered %d frames in 1.6s, want <= 11 (max_fps=5 leaked past the cap)", len(got))
	}
}

// TestMaxFPSHintClampsWatchingRate: a max_fps=1 hint also caps the idle rate,
// so the watching rate can never exceed the active cap. With no viewer input
// the stream must keep at least ~1s between frames.
func TestMaxFPSHintClampsWatchingRate(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 16 * time.Millisecond
	f.frameData = uniqueFrames()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarnessCfg(t, Config{}, sess, f)

	conn := dialViewerQuery(t, ts, "id=cb-watchcap&max_fps=1")
	defer conn.Close()
	readInitFrame(t, conn)
	log := startFrameLog(t, conn)

	time.Sleep(2300 * time.Millisecond)
	got := log.since(0)
	if len(got) < 2 {
		t.Fatalf("capped watching phase delivered %d frames in 2.3s, want >= 2 (1 fps)", len(got))
	}
	if len(got) > 3 {
		t.Fatalf("capped watching phase delivered %d frames in 2.3s, want <= 3 (max_fps=1 leaked past the watching cap)", len(got))
	}
	for i := 1; i < len(got); i++ {
		if gap := got[i].at.Sub(got[i-1].at); gap < 900*time.Millisecond {
			t.Fatalf("capped watching frames %d and %d arrived %v apart, want >= ~1s (max_fps=1)", i, i+1, gap)
		}
	}
}

// TestBadMaxFPSHintFallsBackToDefault: an unparseable hint is ignored, so the
// default 10 fps active cap stands (older starters send no hint at all).
func TestBadMaxFPSHintFallsBackToDefault(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 16 * time.Millisecond
	f.frameData = uniqueFrames()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarnessCfg(t, Config{}, sess, f)

	conn := dialViewerQuery(t, ts, "id=cb-badhint&max_fps=nope")
	defer conn.Close()
	readInitFrame(t, conn)
	log := startFrameLog(t, conn)

	sendViewerInput(t, conn)
	base := log.count()
	time.Sleep(1300 * time.Millisecond)
	if n := len(log.since(base)); n < 9 {
		t.Fatalf("bad hint dropped the active rate to %d frames in 1.3s, want >= 9 (default 10 fps)", n)
	}
}

// activitySession is a fake Session whose agent last acted at a set time, for
// the agent-action half of the ACTIVE window.
type activitySession struct {
	*fakeSession
	mu         sync.Mutex
	lastAction time.Time
}

func (s *activitySession) LastActionAt(id string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAction, true
}

func (s *activitySession) setLastAction(at time.Time) {
	s.mu.Lock()
	s.lastAction = at
	s.mu.Unlock()
}

// TestAgentActionKeepsActiveRateWithoutViewerInput: an agent action within the
// last 5s marks the stream ACTIVE, so frames pace at MaxFPS with no viewer input,
// and drop to the watching rate once the action ages out of the window.
func TestAgentActionKeepsActiveRateWithoutViewerInput(t *testing.T) {
	f := newFakeChrome()
	f.emitInterval = 16 * time.Millisecond
	f.frameData = uniqueFrames()
	defer f.close()
	sess := &activitySession{fakeSession: &fakeSession{port: 9222, attachable: true}}
	sess.setLastAction(time.Now())
	ts := newHarnessCfg(t, Config{}, sess, f)

	conn := dialViewerQuery(t, ts, "id=cb-agent")
	defer conn.Close()
	readInitFrame(t, conn)
	log := startFrameLog(t, conn)

	time.Sleep(1300 * time.Millisecond)
	if n := log.count(); n < 9 {
		t.Fatalf("agent-active stream delivered %d frames in 1.3s, want >= 9 (10 fps)", n)
	}

	// Once the agent action ages out of the 5s window the stream drops to the
	// watching rate.
	sess.setLastAction(time.Now().Add(-6 * time.Second))
	time.Sleep(600 * time.Millisecond) // let one watching-interval gap pass
	base := log.count()
	time.Sleep(2200 * time.Millisecond)
	if n := len(log.since(base)); n > 9 {
		t.Fatalf("after the action aged out, %d frames arrived in 2.2s, want <= 9 (2 fps watching)", n)
	}
}
