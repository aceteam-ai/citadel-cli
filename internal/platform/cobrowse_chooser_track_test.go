// Fake-CDP tests for the chooser watcher of a tracking (local-mode)
// session (citadel-cli#1738 S3): the watcher attaches to the active target,
// keys the pending chooser by target id with a generation counter, records
// the frame URL, loaderId and cross-origin flag, and clears on a target
// switch or close, on a main-frame or own-subframe navigation, and on stop.
package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// trackCDP is a fake browser with several page targets: /json lists the
// pages, /json/version reports the browser id, and each page socket pushes
// the events queued for it once the watcher has sent its two setup calls and
// answers Page.getFrameTree with that page's tree.
type trackCDP struct {
	mu       sync.Mutex
	srv      *httptest.Server
	port     int
	browser  string
	pages    [][2]string // id, url, in first-seen order
	pushes   map[string]chan map[string]any
	trees    map[string]map[string]any // page id -> frameTree result
	treeMode map[string]string         // page id -> "silent" or "error"
	conns    map[string][]*websocket.Conn
}

// consolePush is added to a page id to reach its console connection.
const consolePush = "/console"

func startTrackCDP(t *testing.T, browserID string, pages ...[2]string) *trackCDP {
	t.Helper()
	f := &trackCDP{browser: browserID, pages: pages, pushes: map[string]chan map[string]any{}, trees: map[string]map[string]any{}, treeMode: map[string]string{}, conns: map[string][]*websocket.Conn{}}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	var port int
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(targetListLocked(f, port))
	})
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://127.0.0.1:%d/devtools/browser/%s"}`, port, f.browser)
	})
	mux.HandleFunc("/devtools/page/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/devtools/page/")
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var wmu sync.Mutex
		write := func(v any) {
			wmu.Lock()
			defer wmu.Unlock()
			_ = conn.WriteJSON(v)
		}
		// The watcher's two setup calls come first.
		for i := 0; i < 2; i++ {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			// The console capture has its own connection and its own events.
			if i == 1 && strings.Contains(string(raw), `"Page.getFrameTree"`) {
				f.mu.Lock()
				address := ""
				for _, p := range f.pages {
					if p[0] == id {
						address = p[1]
					}
				}
				f.mu.Unlock()
				write(map[string]any{"id": 2, "result": map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": id, "url": address}}}})
				id += consolePush
			}
		}
		f.mu.Lock()
		f.conns[id] = append(f.conns[id], conn)
		f.mu.Unlock()
		// Queued events go out as the test pushes them.
		go func() {
			for ev := range f.pushChan(id) {
				write(ev)
			}
		}()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg.Method == "Page.getFrameTree" {
				f.mu.Lock()
				tree := f.trees[id]
				mode := f.treeMode[id]
				f.mu.Unlock()
				switch mode {
				case "silent":
					continue
				case "error":
					write(map[string]any{"id": msg.ID, "error": map[string]any{"message": "frame tree unavailable"}})
					continue
				}
				write(map[string]any{"id": msg.ID, "result": map[string]any{"frameTree": tree}})
			}
		}
	})
	f.srv = httptest.NewServer(mux)
	port = f.srv.Listener.Addr().(*net.TCPAddr).Port
	f.port = port
	t.Cleanup(func() { f.srv.Close() })
	return f
}

func targetListLocked(f *trackCDP, port int) []map[string]any {
	var out []map[string]any
	for _, p := range f.pages {
		out = append(out, map[string]any{
			"id": p[0], "type": "page", "url": p[1],
			"webSocketDebuggerUrl": fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/%s", port, p[0]),
		})
	}
	return out
}

func (f *trackCDP) setPages(pages ...[2]string) {
	f.mu.Lock()
	f.pages = pages
	f.mu.Unlock()
}

func (f *trackCDP) pushChan(id string) chan map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.pushes[id]
	if !ok {
		ch = make(chan map[string]any, 32)
		f.pushes[id] = ch
	}
	return ch
}

// push queues one CDP event for the page's watcher connection.
func (f *trackCDP) push(id string, ev map[string]any) {
	f.pushChan(id) <- ev
}

func (f *trackCDP) setTree(id string, tree map[string]any) {
	f.mu.Lock()
	f.trees[id] = tree
	f.mu.Unlock()
}

func (f *trackCDP) connCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns[id])
}

// closeConns closes the watcher's open connection(s) to a page, as if the
// page itself dropped its websocket.
func (f *trackCDP) closeConns(id string) {
	f.mu.Lock()
	conns := f.conns[id]
	f.conns[id] = nil
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// setTreeMode changes how the fake answers Page.getFrameTree for a page:
// "silent" sends no reply at all, "error" sends an error reply, and the
// default sends the configured tree.
func (f *trackCDP) setTreeMode(id, mode string) {
	f.mu.Lock()
	f.treeMode[id] = mode
	f.mu.Unlock()
}

func openedOn(node int, frameID string) map[string]any {
	return map[string]any{
		"method": "Page.fileChooserOpened",
		"params": map[string]any{"backendNodeId": float64(node), "mode": "selectSingle", "frameId": frameID},
	}
}

func frameNavigated(frame map[string]any) map[string]any {
	return map[string]any{"method": "Page.frameNavigated", "params": map[string]any{"frame": frame}}
}

// trackedWatcherEnv starts a tracking session whose chooser watcher follows
// the fake browser's active page.
type trackedWatcherEnv struct {
	f *trackCDP
	s *cobrowseSession
}

func startTrackedWatcher(t *testing.T, pages ...[2]string) *trackedWatcherEnv {
	t.Helper()
	if len(pages) == 0 {
		pages = [][2]string{{"a", "http://app.test/"}}
	}
	f := startTrackCDP(t, "B1", pages...)
	s := &cobrowseSession{
		id:       "tw",
		state:    SessionRunning,
		tracking: true,
		proc:     &cobrowseProc{debugPort: f.port, browserID: "B1", exited: make(chan struct{})},
	}
	dropTargetSet(f.port)
	targetSetFor(f.port).configure(s.id, nil, nil)
	chooserReconnectDelay.Store(int64(25 * time.Millisecond))
	t.Cleanup(func() {
		s.stopChooserWatch()
		chooserReconnectDelay.Store(int64(time.Second))
		dropTargetSet(f.port)
	})
	// Popups or new tabs in these tests are never opened by the active page,
	// so the opener map stays empty.
	withOpeners(t, map[string]string{})
	s.startChooserWatch(f.port)
	return &trackedWatcherEnv{f: f, s: s}
}

// waitChooser waits until a chooser matching check is pending.
func (e *trackedWatcherEnv) waitChooser(t *testing.T, check func(*FileChooserPending) bool) FileChooserPending {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := e.s.statusBase()
		if st.FileChooser != nil && check(st.FileChooser) {
			return *st.FileChooser
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, _ := e.s.statusBase()
	t.Fatalf("no chooser matching the check; last pending = %+v", st.FileChooser)
	return FileChooserPending{}
}

// waitCleared waits until no chooser is pending.
func (e *trackedWatcherEnv) waitCleared(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := e.s.statusBase()
		if st.FileChooser == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the chooser was never cleared")
}

// waitConnCount waits until the watcher has connected to a page that many
// times.
func (e *trackedWatcherEnv) waitConnCount(t *testing.T, id string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e.f.connCount(id) >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("watcher connections to %s = %d, want %d", id, e.f.connCount(id), n)
}

// The watcher runs for a tracking session (the s.tracking early return is
// lifted): a chooser opened on the active page is recorded, keyed by the
// target id, with the generation counter as its chooser id.
func TestTrackedChooserWatcherRecordsActivePageChooser(t *testing.T) {
	e := startTrackedWatcher(t)
	e.f.push("a", openedOn(5, "F1"))
	c := e.waitChooser(t, func(c *FileChooserPending) bool { return true })
	if c.BackendNodeID != 5 || c.TargetID != "a" || c.ChooserID != 1 || c.Multiple {
		t.Fatalf("pending chooser = %+v", c)
	}
	e.waitConnCount(t, "a", 1)
}

// Every recorded chooser takes the next generation value, so a stale id can
// never match a newer chooser.
func TestTrackedChooserWatcherChooserIDIsAGeneration(t *testing.T) {
	e := startTrackedWatcher(t)
	e.f.push("a", openedOn(5, "F1"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return c.ChooserID == 1 })
	e.f.push("a", openedOn(6, "F1"))
	c := e.waitChooser(t, func(c *FileChooserPending) bool { return c.ChooserID == 2 })
	if c.BackendNodeID != 6 {
		t.Fatalf("the newer chooser should replace: %+v", c)
	}
}

// A tab switch clears the pending chooser and redials the new active target;
// a chooser opened there afterwards is recorded on that target.
func TestTrackedChooserWatcherClearsOnTargetSwitch(t *testing.T) {
	e := startTrackedWatcher(t, [2]string{"a", "http://app.test/"})
	e.f.push("a", openedOn(5, "F1"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return c.TargetID == "a" })
	// A second tab appears, then becomes the active one.
	e.f.setPages([2]string{"a", "http://app.test/"}, [2]string{"b", "http://other.test/"})
	set := targetSetFor(e.f.port)
	ctx, cancel := context.WithTimeout(context.Background(), targetSyncTimeout)
	if _, err := set.sync(ctx, e.f.port); err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := set.setActive("b"); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	e.waitCleared(t)
	// The watcher redials the new active page, and its chooser is recorded.
	e.waitConnCount(t, "b", 1)
	e.f.push("b", openedOn(7, "F9"))
	c := e.waitChooser(t, func(c *FileChooserPending) bool { return c.TargetID == "b" })
	if c.BackendNodeID != 7 || c.ChooserID != 2 {
		t.Fatalf("pending chooser = %+v", c)
	}
}

// Closing the watched target clears its chooser too: the active page falls
// back to the remaining one and the watcher redials it.
func TestTrackedChooserWatcherClearsOnTargetClose(t *testing.T) {
	e := startTrackedWatcher(t, [2]string{"a", "http://app.test/"}, [2]string{"b", "http://other.test/"})
	e.f.push("a", openedOn(5, "F1"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return c.TargetID == "a" })
	// The watched page closes; the remaining page becomes active.
	e.f.setPages([2]string{"b", "http://other.test/"})
	e.waitCleared(t)
	e.waitConnCount(t, "b", 1)
}

// A main-frame navigation clears the pending chooser (a reload included: the
// frame id stays, but the chooser is gone).
func TestTrackedChooserWatcherClearsOnMainFrameNavigation(t *testing.T) {
	e := startTrackedWatcher(t)
	e.f.push("a", openedOn(5, "F1"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return true })
	e.f.push("a", frameNavigated(map[string]any{"id": "F1"}))
	e.waitCleared(t)
}

// A navigation of the chooser's own subframe clears it; a navigation of any
// other frame leaves it pending.
func TestTrackedChooserWatcherClearsOnOwnSubframeNavigation(t *testing.T) {
	e := startTrackedWatcher(t)
	e.f.push("a", openedOn(5, "F2"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return c.FrameID == "F2" })
	// Another frame navigates: the chooser stays.
	e.f.push("a", frameNavigated(map[string]any{"id": "F3", "parentId": "F1"}))
	time.Sleep(200 * time.Millisecond)
	st, _ := e.s.statusBase()
	if st.FileChooser == nil || st.FileChooser.FrameID != "F2" {
		t.Fatalf("an unrelated frame navigation must not clear: %+v", st.FileChooser)
	}
	// The chooser's own frame navigates: it is cleared.
	e.f.push("a", frameNavigated(map[string]any{"id": "F2", "parentId": "F1"}))
	e.waitCleared(t)
}

// The watcher records the chooser frame's URL and loaderId from
// Page.getFrameTree, and marks a subframe chooser whose origin differs from
// the top page's with cross_site.
func TestTrackedChooserWatcherRecordsFrameURLLoaderAndCrossOrigin(t *testing.T) {
	e := startTrackedWatcher(t)
	e.f.setTree("a", map[string]any{
		"frame": map[string]any{"id": "F1", "url": "http://app.test/", "loaderId": "L1"},
		"childFrames": []any{map[string]any{
			"frame": map[string]any{"id": "F2", "url": "http://other.test/page", "loaderId": "L2", "parentId": "F1"},
		}},
	})
	e.f.push("a", openedOn(5, "F2"))
	c := e.waitChooser(t, func(c *FileChooserPending) bool { return c.FrameURL != "" })
	if c.FrameURL != "http://other.test/page" || c.LoaderID != "L2" || !c.CrossSite {
		t.Fatalf("pending chooser = %+v (frame URL %q, loader %q, cross %v)", c, c.FrameURL, c.LoaderID, c.CrossSite)
	}
}

// A subframe on the top page's own origin is not cross-origin.
func TestTrackedChooserWatcherSameOriginSubframeIsNotCrossOrigin(t *testing.T) {
	e := startTrackedWatcher(t)
	e.f.setTree("a", map[string]any{
		"frame": map[string]any{"id": "F1", "url": "http://app.test/", "loaderId": "L1"},
		"childFrames": []any{map[string]any{
			"frame": map[string]any{"id": "F2", "url": "http://app.test/embed", "loaderId": "L2", "parentId": "F1"},
		}},
	})
	e.f.push("a", openedOn(5, "F2"))
	c := e.waitChooser(t, func(c *FileChooserPending) bool { return c.FrameURL != "" })
	if c.CrossSite || c.FrameURL != "http://app.test/embed" || c.LoaderID != "L2" {
		t.Fatalf("pending chooser = %+v", c)
	}
}

// A subframe chooser is cross-origin unless both origins are known and
// equal: a data:, srcdoc or blob: frame, a missing frame, or a missing root
// all fail closed.
func TestChooserFrameInfoFailsClosedForSubframeChooser(t *testing.T) {
	root := map[string]any{"id": "R", "url": "http://app.test/", "loaderId": "L1"}
	for _, c := range []struct {
		name  string
		child string
		omit  bool
		cross bool
	}{
		{"data child", "data:text/html,x", false, true},
		{"srcdoc child", "about:srcdoc", false, true},
		{"blob child", "blob:http://app.test/uuid", false, true},
		{"tree omits the chooser frame", "", true, true},
		{"same-origin http child", "http://app.test/embed", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree := map[string]any{"frame": root}
			if !c.omit {
				tree["childFrames"] = []any{map[string]any{"frame": map[string]any{
					"id": "F2", "url": c.child, "loaderId": "L2", "parentId": "R",
				}}}
			}
			s := &cobrowseSession{}
			p := s.handleChooserEvent("Page.fileChooserOpened", map[string]any{"backendNodeId": float64(5), "frameId": "F2"}, "a")
			info, rt, path := frameInfoFromTree(map[string]any{"frameTree": tree}, p.FrameID)
			s.setChooserFrameInfo(p, info, rt, path)
			if p.CrossSite != c.cross {
				t.Fatalf("cross-origin = %v, want %v (frame %+v, root %+v)", p.CrossSite, c.cross, info, rt)
			}
		})
	}
	// A chooser the top page itself opens is never cross-origin.
	s := &cobrowseSession{}
	p := s.handleChooserEvent("Page.fileChooserOpened", map[string]any{"backendNodeId": float64(5), "frameId": "R"}, "a")
	info, rt, path := frameInfoFromTree(map[string]any{"frameTree": map[string]any{"frame": root}}, p.FrameID)
	s.setChooserFrameInfo(p, info, rt, path)
	if p.CrossSite || p.FrameURL != "http://app.test/" || p.LoaderID != "L1" {
		t.Fatalf("main-frame chooser = %+v", p)
	}
}

// A cross-origin ancestor makes the chooser cross-site even when the
// chooser's own frame shares the root's origin: the whole path from the root
// down to the chooser frame must be same-origin (fail closed).
func TestChooserFrameInfoFailsClosedForCrossOriginAncestor(t *testing.T) {
	tree := map[string]any{
		"frame": map[string]any{"id": "R", "url": "http://app.test/", "loaderId": "L1"},
		"childFrames": []any{map[string]any{
			"frame": map[string]any{"id": "C", "url": "http://other.test/", "loaderId": "L2", "parentId": "R"},
			"childFrames": []any{map[string]any{
				"frame": map[string]any{"id": "G", "url": "http://app.test/x", "loaderId": "L3", "parentId": "C"},
			}},
		}},
	}
	s := &cobrowseSession{}
	p := s.handleChooserEvent("Page.fileChooserOpened", map[string]any{"backendNodeId": float64(5), "frameId": "G"}, "a")
	info, rt, path := frameInfoFromTree(map[string]any{"frameTree": tree}, p.FrameID)
	s.setChooserFrameInfo(p, info, rt, path)
	if !p.CrossSite {
		t.Fatalf("a chooser behind a cross-origin ancestor must be cross-site (path %+v, info %+v, root %+v)", path, info, rt)
	}
}

// A chooser opened on the old page around a target switch must not survive
// the redial: events pushed on the old page before the switch is applied and
// again right after it are both gone once the watcher has attached to the
// new active page.
func TestTrackedChooserWatcherDropsOldTargetChooserOnSwitch(t *testing.T) {
	e := startTrackedWatcher(t, [2]string{"a", "http://app.test/"})
	e.f.push("a", openedOn(5, "F1"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return c.TargetID == "a" })
	// A second tab appears; the old page opens another chooser before the
	// switch is applied, and another one right after it, while the old
	// connection may still be open.
	e.f.setPages([2]string{"a", "http://app.test/"}, [2]string{"b", "http://other.test/"})
	set := targetSetFor(e.f.port)
	ctx, cancel := context.WithTimeout(context.Background(), targetSyncTimeout)
	if _, err := set.sync(ctx, e.f.port); err != nil {
		cancel()
		t.Fatal(err)
	}
	e.f.push("a", openedOn(6, "F1"))
	if err := set.setActive("b"); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	e.f.push("a", openedOn(7, "F1"))
	// After the redial settles, nothing keyed to the old target may be pending.
	e.waitConnCount(t, "b", 1)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := e.s.statusBase()
		if st.FileChooser == nil || st.FileChooser.TargetID != "a" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, _ := e.s.statusBase()
	t.Fatalf("a chooser on the old target survived the redial: %+v", st.FileChooser)
}

// When the watched page closes its websocket and no page remains, the
// watcher still clears the pending chooser: the reader stops, the watch
// target is released, and the clear runs even with no replacement page to
// redial.
func TestTrackedChooserWatcherClearsWhenWatchedPageClosesWithNoReplacement(t *testing.T) {
	e := startTrackedWatcher(t, [2]string{"a", "http://app.test/"})
	e.f.push("a", openedOn(5, "F1"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return c.TargetID == "a" })
	// No pages remain (so no redial can record or clear), then the watched
	// page's websocket closes.
	e.f.setPages()
	e.f.closeConns("a")
	e.waitCleared(t)
}

// A subframe chooser whose frame-tree read gets no reply, or an error reply,
// stays cross-site: the fail-closed flag set at record time is never lifted
// without proof from the tree, and no frame data is recorded.
func TestTrackedChooserSubframeStaysCrossSiteWithoutTreeProof(t *testing.T) {
	for _, mode := range []string{"silent", "error"} {
		t.Run(mode, func(t *testing.T) {
			e := startTrackedWatcher(t)
			e.f.setTreeMode("a", mode)
			e.f.push("a", openedOn(5, "F2"))
			c := e.waitChooser(t, func(c *FileChooserPending) bool { return c.FrameID == "F2" })
			if !c.CrossSite {
				t.Fatalf("subframe chooser with a %s frame-tree reply must stay cross-site: %+v", mode, c)
			}
			if c.FrameURL != "" || c.LoaderID != "" {
				t.Fatalf("no frame data may be recorded from a failed read: %+v", c)
			}
		})
	}
}

// A subframe chooser fails closed at record time: before any frame-tree
// reply arrives it is already marked cross-site; a top-page chooser (no
// frame id) is not.
func TestChooserCrossSiteFailClosedAtRecordTime(t *testing.T) {
	s := &cobrowseSession{}
	p := s.handleChooserEvent("Page.fileChooserOpened", map[string]any{"backendNodeId": float64(5), "frameId": "F2"}, "a")
	if p == nil || !p.CrossSite {
		t.Fatalf("a subframe chooser must be cross-site at record time: %+v", p)
	}
	s2 := &cobrowseSession{}
	q := s2.handleChooserEvent("Page.fileChooserOpened", map[string]any{"backendNodeId": float64(5)}, "a")
	if q == nil || q.CrossSite {
		t.Fatalf("a top-page chooser must not be cross-site: %+v", q)
	}
}

// The state machine drops an event that arrived on a target the tracked
// watcher no longer watches, deterministically: with watchTarget "b", an
// event from "a" records nothing and leaves no chooser pending, while the
// same event from "b" records it.
func TestChooserEventDroppedForStaleWatchTarget(t *testing.T) {
	s := &cobrowseSession{watchTarget: "b"}
	if p := s.handleChooserEvent("Page.fileChooserOpened", map[string]any{"backendNodeId": float64(5), "frameId": "F1"}, "a"); p != nil {
		t.Fatalf("an event from the old target must be dropped: %+v", p)
	}
	s.mu.Lock()
	stale := s.chooser
	s.mu.Unlock()
	if stale != nil {
		t.Fatalf("no chooser may be pending after a dropped event: %+v", stale)
	}
	p := s.handleChooserEvent("Page.fileChooserOpened", map[string]any{"backendNodeId": float64(6), "frameId": "F1"}, "b")
	if p == nil || p.TargetID != "b" {
		t.Fatalf("an event from the watched target must record: %+v", p)
	}
	s.mu.Lock()
	cur := s.chooser
	s.mu.Unlock()
	if cur != p {
		t.Fatalf("the recorded chooser is not pending: %+v", cur)
	}
}

// Stopping the session clears the pending chooser.
func TestTrackedChooserWatcherClearsOnStop(t *testing.T) {
	e := startTrackedWatcher(t)
	e.f.push("a", openedOn(5, "F1"))
	e.waitChooser(t, func(c *FileChooserPending) bool { return true })
	e.s.stopChooserWatch()
	e.waitCleared(t)
}
