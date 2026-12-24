package cobrowsestream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeSession is an in-memory Session for handler tests.
type fakeSession struct {
	mu           sync.Mutex
	port         int
	attachable   bool
	attached     int
	detached     int
	humanControl bool
	inputChecks  int
}

func (s *fakeSession) AttachTarget(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port, s.attachable
}

func (s *fakeSession) MarkAttached(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attached++
	return true
}

func (s *fakeSession) MarkDetached(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detached++
	return true
}

func (s *fakeSession) ViewerHasControl(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inputChecks++
	return s.humanControl
}

func (s *fakeSession) setHumanControl(enabled bool) {
	s.mu.Lock()
	s.humanControl = enabled
	s.mu.Unlock()
}

func (s *fakeSession) waitInputChecks(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.mu.Lock()
		checks := s.inputChecks
		s.mu.Unlock()
		if checks >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("input gate checked %d times, want %d", checks, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *fakeSession) counts() (attached, detached int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attached, s.detached
}

func newHarness(t *testing.T, sess Session, f *fakeChrome) *httptest.Server {
	t.Helper()
	return newHarnessCfg(t, Config{}, sess, f)
}

func newHarnessCfg(t *testing.T, cfg Config, sess Session, f *fakeChrome) *httptest.Server {
	t.Helper()
	withFakeCDP(t, f) // registers the cdpTargetURL restore cleanup FIRST
	srv := NewServer(cfg, sess)
	srv.SetSilent()
	mux := http.NewServeMux()
	mux.HandleFunc(StreamPath, srv.handleStream)
	ts := httptest.NewServer(mux)

	// Drain in-flight stream handlers BEFORE withFakeCDP's cdpTargetURL restore
	// runs. handleStream reads the cdpTargetURL package var (via dialCDP) from the
	// httptest server's hijacked-connection goroutine, and httptest.Server.Close()
	// does NOT join those goroutines -- nothing else does either -- so without an
	// explicit barrier the restore write races that read (citadel #989). It is a
	// test-only race: in production cdpTargetURL is set once at init, never mutated.
	//
	// t.Cleanup runs LIFO (last registered runs first). Registering this drain
	// AFTER withFakeCDP but BEFORE ts.Close makes the three cleanups execute in
	// this order: ts.Close (drop the listener) -> this drain -> withFakeCDP
	// restore. activeConns is incremented before the dialCDP read and decremented
	// (via an atomic, which carries a happens-before) when the handler returns, so
	// once it reaches 0 every dialCDP read has completed and the restore is safe.
	// Get this ordering wrong -- register before withFakeCDP, or after ts.Close --
	// and the race is NOT actually closed.
	//
	// Note: ts.Close() does NOT close hijacked WebSocket conns (http.Server drops
	// hijacked conns from its tracked set), so it alone does not drive handlers to
	// return. What actually does is each test's own viewer-conn close, which runs
	// as a test-body defer -- i.e. before any t.Cleanup. A server test that leaves
	// its viewer conn open will trip the timeout below.
	t.Cleanup(func() {
		deadline := time.Now().Add(10 * time.Second)
		for srv.ActiveConnections() != 0 {
			if time.Now().After(deadline) {
				t.Errorf("stream handlers did not drain before cleanup: %d still active", srv.ActiveConnections())
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	})
	t.Cleanup(ts.Close)
	return ts
}

func dialViewer(t *testing.T, ts *httptest.Server, id string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	u := "ws" + strings.TrimPrefix(ts.URL, "http") + StreamPath
	if id != "" {
		u += "?id=" + id
	}
	return websocket.DefaultDialer.Dial(u, nil)
}

func waitDetached(t *testing.T, s *fakeSession, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, d := s.counts(); d >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, d := s.counts()
	t.Fatalf("detached = %d, want >= %d", d, want)
}

// TestViewerReceivesInitThenFrameAndMarksAttached is the happy path: a viewer
// gets the TEXT init, then a BINARY JPEG frame; the session flips attached on
// connect and detached on disconnect.
func TestViewerReceivesInitThenFrameAndMarksAttached(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)

	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatalf("dial viewer: %v", err)
	}

	// First frame: TEXT init.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read init: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("first frame type = %d, want TEXT", mt)
	}
	var init InitMessage
	if err := json.Unmarshal(data, &init); err != nil || init.Type != "init" {
		t.Fatalf("init = %q (%v)", data, err)
	}

	// Then a BINARY JPEG frame.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, bin, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	if mt != websocket.BinaryMessage {
		t.Fatalf("frame type = %d, want BINARY", mt)
	}
	if string(bin) != string(f.jpeg) {
		t.Fatalf("frame bytes mismatch")
	}

	if a, _ := sess.counts(); a != 1 {
		t.Errorf("attached = %d, want 1", a)
	}

	_ = conn.Close()
	waitDetached(t, sess, 1)
}

func TestIdleStaticPageGetsFirstFrameWithoutRefresh(t *testing.T) {
	f := newFakeChrome()
	f.totalFrames = 0 // CDP sends no screencast event for this static page.
	f.cssViewportWidth = 400
	f.cssViewportHeight = 300
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-static")
	if err != nil {
		t.Fatalf("dial viewer: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, _, err := conn.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("init: type=%d err=%v", mt, err)
	}
	mt, frame, err := conn.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage {
		t.Fatalf("first frame: type=%d err=%v", mt, err)
	}
	if string(frame) != string(f.jpeg) {
		t.Fatalf("fallback screenshot bytes mismatch")
	}
	input, _ := json.Marshal(InputMessage{
		Type: InputTypeMouse, Event: "mousePressed", X: 0.5, Y: 0.5,
		Button: "left", ClickCount: 1,
	})
	if err := conn.WriteMessage(websocket.TextMessage, input); err != nil {
		t.Fatalf("send observing input: %v", err)
	}
	sess.waitInputChecks(t, 1)
	f.mu.Lock()
	observedMouse := len(f.mouse)
	f.mu.Unlock()
	if observedMouse != 0 {
		t.Fatalf("observing viewer sent %d mouse events to CDP", observedMouse)
	}

	sess.setHumanControl(true)
	if err := conn.WriteMessage(websocket.TextMessage, input); err != nil {
		t.Fatalf("send fallback input after handoff: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		mouse := append([]map[string]any(nil), f.mouse...)
		f.mu.Unlock()
		if len(mouse) > 0 {
			if mouse[0]["x"] != 200.0 || mouse[0]["y"] != 150.0 {
				t.Fatalf("fallback click = (%v, %v), want CSS center (200, 150)", mouse[0]["x"], mouse[0]["y"])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fallback frame did not enable mouse input")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestUnknownSessionRefused: an unattachable session is rejected and never
// touches attach state.
func TestUnknownSessionRefused(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: false}
	ts := newHarness(t, sess, f)

	conn, _, err := dialViewer(t, ts, "cb-missing")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, rerr := conn.ReadMessage()
	if rerr == nil {
		t.Fatal("expected close for unattachable session")
	}
	if a, _ := sess.counts(); a != 0 {
		t.Errorf("attached = %d, want 0 for refused session", a)
	}
}

// TestMissingIDRefused: no id query param is rejected.
func TestMissingIDRefused(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)

	conn, _, err := dialViewer(t, ts, "")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, rerr := conn.ReadMessage(); rerr == nil {
		t.Fatal("expected close for missing id")
	}
	if a, _ := sess.counts(); a != 0 {
		t.Errorf("attached = %d, want 0", a)
	}
}

// TestSecondViewerTakesStream keeps driver state and moves frames to the new
// connection without detaching the session between viewers.
func TestSecondViewerTakesStream(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)

	c1, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatalf("dial viewer1: %v", err)
	}
	defer c1.Close()
	// Drain viewer1's init so we know its handler has claimed the session.
	_ = c1.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := c1.ReadMessage(); err != nil {
		t.Fatalf("viewer1 init: %v", err)
	}
	sess.setHumanControl(true)

	c2, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatalf("dial viewer2: %v", err)
	}
	defer c2.Close()
	_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := c2.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("viewer2 init: type=%d data=%q err=%v", mt, data, err)
	}
	var init InitMessage
	if err := json.Unmarshal(data, &init); err != nil || init.Type != "init" {
		t.Fatalf("viewer2 init = %q (%v)", data, err)
	}
	for {
		_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, _, err = c2.ReadMessage()
		if err != nil {
			t.Fatalf("viewer2 frame: %v", err)
		}
		if mt == websocket.BinaryMessage {
			break
		}
	}

	var superseded bool
	for i := 0; i < 4; i++ {
		_ = c1.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, data, err = c1.ReadMessage()
		if err != nil {
			t.Fatalf("viewer1 closed before superseded frame: %v", err)
		}
		if mt == websocket.TextMessage && string(data) == `{"type":"superseded"}` {
			superseded = true
			break
		}
	}
	if !superseded {
		t.Fatal("viewer1 did not receive superseded frame")
	}
	_ = c1.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := c1.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("viewer1 close = %v, want normal close", err)
	}

	if _, d := sess.counts(); d != 0 {
		t.Errorf("detached = %d during takeover, want 0", d)
	}
	if a, _ := sess.counts(); a != 1 {
		t.Errorf("attached = %d, want 1 without reset", a)
	}
	if !sess.ViewerHasControl("cb-1") {
		t.Fatal("driver control lost during takeover")
	}
	c2.Close()
	waitDetached(t, sess, 1)
}

func TestSupersededViewerCannotApplyInput(t *testing.T) {
	sess := &fakeSession{attachable: true}
	srv := NewServer(Config{}, sess)
	old := srv.claim("cb-1", func() {})
	newViewer := srv.claim("cb-1", func() {})
	var applied atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if srv.withViewer(old, func() { applied.Add(1) }) {
				applied.Add(100)
			}
		}()
	}
	wg.Wait()
	if applied.Load() != 0 {
		t.Fatalf("superseded viewer applied input: %d", applied.Load())
	}
	if !srv.withViewer(newViewer, func() { applied.Add(1) }) || applied.Load() != 1 {
		t.Fatal("new viewer could not apply input")
	}
	srv.release("cb-1", old)
	if _, detached := sess.counts(); detached != 0 {
		t.Fatal("superseded release detached new viewer")
	}
	srv.release("cb-1", newViewer)
}

// A slow action must not block other sessions or the viewer's own reader, and
// neither a takeover nor a teardown may complete while it can still land.
func TestTakeoverWaitsOnlyForTheOldViewersRunningAction(t *testing.T) {
	for _, end := range []string{"takeover", "release"} {
		t.Run(end, func(t *testing.T) {
			sess := &fakeSession{attachable: true}
			srv := NewServer(Config{}, sess)
			ctx, cancel := context.WithCancel(context.Background())
			old := srv.claim("cb-1", cancel)
			started, unblock := make(chan struct{}), make(chan struct{})
			go srv.withViewer(old, func() { close(started); <-unblock })
			<-started

			// Same viewer and another session both proceed during the action.
			free := make(chan bool, 1)
			go func() {
				other := srv.claim("cb-2", func() {})
				free <- srv.withViewer(old, func() {}) && srv.withViewer(other, func() {})
			}()
			select {
			case ok := <-free:
				if !ok {
					t.Fatal("a live viewer was refused")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("one slow action blocked the server")
			}

			done := make(chan *viewerClaim, 1)
			go func() {
				if end == "release" {
					srv.release("cb-1", old)
					done <- nil
					return
				}
				done <- srv.claim("cb-1", func() {})
			}()
			<-ctx.Done() // the running action is told to stop
			select {
			case <-done:
				t.Fatal("completed while the old action was still running")
			case <-time.After(50 * time.Millisecond):
			}
			if _, d := sess.counts(); d != 0 {
				t.Fatal("detached while the old action was still running")
			}
			close(unblock)
			next := <-done
			if srv.withViewer(old, func() {}) {
				t.Fatal("the old viewer applied input afterwards")
			}
			srv.release("cb-1", old)
			if _, d := sess.counts(); (d != 0) != (end == "release") {
				t.Fatalf("detached = %d after %s", d, end)
			}
			if next != nil && !srv.withViewer(next, func() {}) {
				t.Fatal("the new viewer was refused")
			}
		})
	}
}

// TestViewerInputForwardedToCDP verifies observation is read only, explicit
// handoff enables input, and resume revokes input without closing the viewer.
func TestViewerInputForwardedToCDP(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)

	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	// Read init + at least one frame so the CDP attach + screencast are live.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, _ = conn.ReadMessage() // init
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, _ = conn.ReadMessage() // frame

	in, _ := json.Marshal(InputMessage{Type: InputTypeKey, KeyEvent: "keyDown", Key: "a", Text: "a"})
	if err := conn.WriteMessage(websocket.TextMessage, in); err != nil {
		t.Fatalf("write input: %v", err)
	}
	sess.waitInputChecks(t, 1)
	f.mu.Lock()
	observedKeys := len(f.keys)
	f.mu.Unlock()
	if observedKeys != 0 {
		t.Fatalf("observing viewer sent %d keys to CDP", observedKeys)
	}

	sess.setHumanControl(true)
	if err := conn.WriteMessage(websocket.TextMessage, in); err != nil {
		t.Fatalf("write after handoff: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.keys)
		f.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("key input never reached CDP")
		}
		time.Sleep(20 * time.Millisecond)
	}
	sess.setHumanControl(false)
	if err := conn.WriteMessage(websocket.TextMessage, in); err != nil {
		t.Fatalf("write after resume: %v", err)
	}
	sess.waitInputChecks(t, 3)
	f.mu.Lock()
	finalKeys := len(f.keys)
	f.mu.Unlock()
	if finalKeys != 1 {
		t.Fatalf("viewer sent %d keys after resume, want 1 total", finalKeys)
	}
}

func TestViewerPasteRequiresCurrentHumanControl(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-paste")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	sendPaste := func(text string, check int) {
		t.Helper()
		data, _ := json.Marshal(InputMessage{Type: "paste", Text: text})
		if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
			t.Fatal(err)
		}
		sess.waitInputChecks(t, check)
	}
	sendPaste("must not paste while observing", 1)
	sess.setHumanControl(true)
	sendPaste("human text\ncafé 🌏", 2)
	sess.setHumanControl(false)
	sendPaste("must not paste after handback", 3)
	sess.setHumanControl(true)
	// This final accepted message orders all earlier input/CDP writes before the assertion.
	sendPaste("final marker", 4)
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		pastes := append([]string(nil), f.pastes...)
		keyCount := len(f.keys)
		f.mu.Unlock()
		if len(pastes) >= 2 {
			if len(pastes) != 2 || pastes[0] != "human text\ncafé 🌏" || pastes[1] != "final marker" {
				t.Fatal("paste did not preserve text or the current human-control boundary")
			}
			if keyCount != 0 {
				t.Fatal("paste must use Input.insertText, not keyboard shortcuts")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("accepted paste did not reach CDP Input.insertText")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestViewerNativeSelectUsesPageInsteadOfPopupClicks(t *testing.T) {
	f := newFakeChrome()
	probes := 0
	f.evaluateValue = func(expr string) any {
		if strings.Contains(expr, "__citadelCaptureMaskInstalled") {
			return nil
		}
		if strings.Contains(expr, `"probe" === "probe"`) {
			probes++
			if probes == 2 {
				return nil
			}
			if !strings.Contains(expr, `disabled: el.matches(":disabled") || o.disabled`) {
				t.Errorf("probe must report options of an effectively disabled select as disabled: %s", expr)
			}
			return map[string]any{"type": "select_options", "options": []map[string]any{{"value": "VT", "label": "Vermont", "disabled": false}}}
		}
		if !strings.Contains(expr, `if (el.matches(":disabled") || !option`) {
			t.Errorf("selection must reject an effectively disabled select: %s", expr)
		}
		if !strings.Contains(expr, "HTMLSelectElement.prototype") || !strings.Contains(expr, `dispatchEvent(new Event("change"`) {
			t.Errorf("selection did not update page state: %s", expr)
		}
		return map[string]any{"type": "select_result", "value": "VT"}
	}
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(InputMessage{Type: InputTypeSelectProbe, X: 0.5, Y: 0.25, ProbeID: "observing"}); err != nil {
		t.Fatal(err)
	}
	sess.waitInputChecks(t, 1)
	if probes != 0 {
		t.Fatalf("observing viewer probed %d controls", probes)
	}
	sess.setHumanControl(true)
	if err := conn.WriteJSON(InputMessage{Type: InputTypeSelectProbe, X: 0.5, Y: 0.25, ProbeID: "probe-one"}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	for {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got["type"] == "select_options" {
			break
		}
	}
	if len(got["options"].([]any)) != 1 {
		t.Fatalf("options = %#v", got)
	}
	if got["probe_id"] != "probe-one" {
		t.Fatalf("probe correlation = %#v", got)
	}
	if err := conn.WriteJSON(InputMessage{Type: InputTypeSelectProbe, X: 0.75, Y: 0.25, ProbeID: "probe-two"}); err != nil {
		t.Fatal(err)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got["type"] == "select_error" {
			break
		}
	}
	if got["probe_id"] != "probe-two" {
		t.Fatalf("miss correlation = %#v", got)
	}
	if err := conn.WriteJSON(InputMessage{Type: InputTypeSelect, X: 0.5, Y: 0.25, Value: "VT"}); err != nil {
		t.Fatal(err)
	}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got["type"] == "select_result" {
			break
		}
	}
	if got["value"] != "VT" {
		t.Fatalf("selection = %#v", got)
	}
}

// TestTeardownOnBrowserStop: the browser (session) going away tears the viewer
// down and detaches the session -- the "teardown on session stop" acceptance.
func TestTeardownOnBrowserStop(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)

	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil { // init
		t.Fatalf("init: %v", err)
	}
	// Read one BINARY frame so we KNOW the CDP attach + screencast are live
	// before we drop the browser (otherwise killConns can race ahead of the
	// handler's CDP dial and close nothing).
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if mt, _, err := conn.ReadMessage(); err != nil || mt != websocket.BinaryMessage {
		t.Fatalf("frame: mt=%d err=%v", mt, err)
	}

	// Simulate session stop: the browser's CDP socket drops.
	f.killConns()

	// The viewer socket is closed by the handler; its next read errors.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, rerr := conn.ReadMessage(); rerr != nil {
			break
		}
	}
	waitDetached(t, sess, 1)
}

// TestStartStopLifecycle exercises the real localhost listener + graceful stop.
func TestStartStopLifecycle(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	srv := NewServer(Config{Port: 0}, sess) // ephemeral
	srv.SetSilent()
	if err := srv.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !srv.IsRunning() {
		t.Fatal("not running after Start")
	}
	if srv.BoundAddr() == "" {
		t.Fatal("no bound addr")
	}

	// Health endpoint answers.
	resp, err := http.Get("http://" + srv.BoundAddr() + HealthPath)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}

	srv.Stop()
	if srv.IsRunning() {
		t.Fatal("still running after Stop")
	}
	// Double stop is safe.
	srv.Stop()
}
