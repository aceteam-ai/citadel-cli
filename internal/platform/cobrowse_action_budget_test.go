package platform

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// latencyCDP is a fake DevTools endpoint with injectable latency per step, used
// to measure how many discoveries and dials an action makes and how it behaves
// at its deadline.
type latencyCDP struct {
	port      int
	jsonDelay time.Duration // per /json discovery
	dialDelay time.Duration // per WebSocket upgrade
	callDelay time.Duration // per CDP call
	// methodDelay overrides callDelay for one method; evalDelay for an evaluate
	// whose expression contains the key.
	methodDelay map[string]time.Duration
	evalDelay   map[string]time.Duration
	// onCall runs (outside the lock) before a call is answered.
	onCall func(method string, params map[string]any)
	// stallFirstProbe delays only the first effect probe.
	stallFirstProbe time.Duration
	probes          int
	// onJSON runs on every /json discovery.
	onJSON func()
	// dropOn closes the socket without replying to these methods.
	dropOn map[string]bool
	// noScroll keeps an evalDelay'd selector resolution from scrolling.
	noScroll bool
	// evalHook answers an evaluate before the built-in answers; it runs under
	// the fake's lock and must not touch it.
	evalHook func(expr string) (any, bool)
	// callHook answers any method before the default empty result; it runs
	// outside the fake's lock.
	callHook func(method string, params map[string]any) (map[string]any, bool)
	// dialogOn makes one CDP call open a native dialog before its reply.
	dialogOn             string
	dialogType           string
	dialogDismissed      bool
	dialogViewerDecision bool
	dialogResponseFirst  bool
	dialogDismissError   bool

	discoveries atomic.Int64
	dials       atomic.Int64

	mu          sync.Mutex
	scrollEvals int
	methods     []string
	scrollY     float64
	url         string
	focus       string
}

// rawRemote is an evaluate answer given as the CDP RemoteObject itself.
type rawRemote map[string]any

func (f *latencyCDP) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, m := range f.methods {
		if m == method {
			n++
		}
	}
	return n
}

func startLatencyCDP(t *testing.T, mutate func(*latencyCDP)) *latencyCDP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &latencyCDP{port: ln.Addr().(*net.TCPAddr).Port, url: "http://example.test/page"}
	if mutate != nil {
		mutate(f)
	}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		f.discoveries.Add(1)
		f.mu.Lock()
		hook := f.onJSON
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		time.Sleep(f.jsonDelay)
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		u := f.url
		f.mu.Unlock()
		fmt.Fprintf(w, `[{"id":"p1","type":"page","url":%q,"title":"t","webSocketDebuggerUrl":"ws://127.0.0.1:%d/devtools/page/p1"}]`, u, f.port)
	})
	mux.HandleFunc("/devtools/page/p1", func(w http.ResponseWriter, r *http.Request) {
		f.dials.Add(1)
		time.Sleep(f.dialDelay)
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var msg struct {
				ID     int            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if conn.ReadJSON(&msg) != nil {
				return
			}
			f.mu.Lock()
			f.methods = append(f.methods, msg.Method)
			hook := f.onCall
			f.mu.Unlock()
			if hook != nil {
				hook(msg.Method, msg.Params)
			}
			delay := f.callDelay
			if d, ok := f.methodDelay[msg.Method]; ok {
				delay = d
			}
			result := map[string]any{}
			if msg.Method == "Page.getFrameTree" {
				result = map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "synthetic-frame", "loaderId": "synthetic-loader"}}}
			}
			if msg.Method == "Page.addScriptToEvaluateOnNewDocument" {
				result = map[string]any{"identifier": "synthetic"}
			}
			if msg.Method == "Page.createIsolatedWorld" {
				result = map[string]any{"executionContextId": 7}
			}
			if msg.Method == "DOM.getDocument" {
				result = map[string]any{"root": map[string]any{"nodeName": "#document"}}
			}
			if msg.Method == "Runtime.evaluate" {
				expr, _ := msg.Params["expression"].(string)
				for k, d := range f.evalDelay {
					if strings.Contains(expr, k) {
						delay = d
						f.mu.Lock()
						if strings.Contains(k, "scrollIntoView") && !f.noScroll {
							f.scrollY = 480
							f.scrollEvals++
						}
						f.mu.Unlock()
					}
				}
				f.mu.Lock()
				var val any
				hooked := false
				if f.evalHook != nil {
					val, hooked = f.evalHook(expr)
				}
				switch {
				case hooked:
				case strings.Contains(expr, "const chosen ="):
					val = map[string]any{"x": 10.0, "y": 10.0, "top": f.scrollY, "left": 0.0, "scrollable": true}
				case strings.Contains(expr, "window.scrollX"):
					f.probes++
					if f.probes == 1 && f.stallFirstProbe > 0 {
						delay = f.stallFirstProbe
					}
					val = map[string]any{"url": f.url, "x": 0.0, "y": f.scrollY, "tag": f.focus, "sig": f.focus}
				case strings.Contains(expr, "#missing"):
					val = nil
				case strings.Contains(expr, "scrollIntoView"):
					val = map[string]any{"x": 100.0, "y": 100.0}
				case strings.Contains(expr, "readyState"):
					val = map[string]any{"url": f.url, "ready": "complete", "title": "t"}
				}
				f.mu.Unlock()
				result = map[string]any{"result": map[string]any{"type": "object", "value": val}}
				if rr, ok := val.(rawRemote); ok {
					result = map[string]any{"result": map[string]any(rr)}
				}
			}
			f.mu.Lock()
			ch := f.callHook
			f.mu.Unlock()
			if ch != nil {
				if r, ok := ch(msg.Method, msg.Params); ok {
					result = r
				}
			}
			if msg.Method == "Page.captureScreenshot" {
				result = map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("png"))}
			}
			time.Sleep(delay)
			if f.dropOn[msg.Method] {
				return
			}
			f.mu.Lock()
			dialog := msg.Method == f.dialogOn && f.dialogOn != ""
			dialogType := f.dialogType
			if dialogType == "" {
				dialogType = "alert"
			}
			if dialog {
				f.dialogOn = ""
			}
			f.mu.Unlock()
			if dialog {
				f.mu.Lock()
				viewerDecision := f.dialogViewerDecision
				responseFirst := f.dialogResponseFirst
				f.mu.Unlock()
				if responseFirst && !viewerDecision {
					_ = conn.WriteJSON(map[string]any{"id": msg.ID, "result": result})
				}
				if conn.WriteJSON(map[string]any{"method": "Page.javascriptDialogOpening", "params": map[string]any{"type": dialogType, "message": "hidden page content"}}) != nil {
					return
				}
				if viewerDecision {
					_ = conn.WriteJSON(map[string]any{"id": msg.ID, "result": result})
					continue
				}
				var answer struct {
					ID     int            `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				for {
					if conn.ReadJSON(&answer) != nil {
						return
					}
					if answer.Method == "Page.handleJavaScriptDialog" {
						break
					}
					_ = conn.WriteJSON(map[string]any{"id": answer.ID, "result": map[string]any{}})
				}
				f.mu.Lock()
				f.dialogDismissed = answer.Method == "Page.handleJavaScriptDialog" && answer.Params["accept"] == false
				dismissError := f.dialogDismissError
				f.mu.Unlock()
				if dismissError {
					_ = conn.WriteJSON(map[string]any{"id": answer.ID, "error": map[string]any{"message": "dismissal refused"}})
				} else {
					_ = conn.WriteJSON(map[string]any{"id": answer.ID, "result": map[string]any{}})
				}
				if responseFirst {
					continue
				}
			}
			_ = conn.WriteJSON(map[string]any{"id": msg.ID, "result": result})
		}
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func newTrackedBudgetSession(t *testing.T, f *latencyCDP, policy TargetPolicy) (*CobrowseSessionManager, string) {
	t.Helper()
	withOpeners(t, map[string]string{})
	installFixedPortLauncher(t, f.port)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	m.EnableTargetTracking(policy, nil)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })
	return m, st.ID
}

func newBudgetSession(t *testing.T, f *latencyCDP) (*CobrowseSessionManager, string) {
	t.Helper()
	installFixedPortLauncher(t, f.port)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	return m, st.ID
}

func shortBudget(t *testing.T, action, report time.Duration) {
	t.Helper()
	pa, pr := CobrowseActionDeadline, cobrowseReportReserve
	CobrowseActionDeadline, cobrowseReportReserve = action, report
	t.Cleanup(func() { CobrowseActionDeadline, cobrowseReportReserve = pa, pr })
}

func TestScreenshotDiscardsHandoffDuringCapture(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	d0, w0 := f.discoveries.Load(), f.dials.Load()
	f.mu.Lock()
	f.onCall = func(method string, _ map[string]any) {
		if method == "Page.captureScreenshot" {
			forceHandoff(m, id)
		}
	}
	f.mu.Unlock()
	image, _, err := m.ScreenshotStatus(id)
	if !errors.Is(err, ErrHandedOff) || image != "" {
		t.Fatalf("capture after handoff leaked image=%q, err=%v", image, err)
	}
	if f.discoveries.Load()-d0 != 1 || f.dials.Load()-w0 != 1 {
		t.Fatal("legacy screenshot must still use one discovery and connection")
	}
}

// TestActionLatencyProfile prints discoveries, dials and wall time per action
// under fixed fake latencies (40ms discovery, 25ms dial, 5ms per call), and
// pins the new ceilings: at most one discovery and one dial per action.
func TestActionLatencyProfile(t *testing.T) {
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.jsonDelay, f.dialDelay, f.callDelay = 40*time.Millisecond, 25*time.Millisecond, 5*time.Millisecond
	})
	m, id := newBudgetSession(t, f)
	x, y := 10.0, 10.0
	cases := []struct {
		name string
		run  func() error
	}{
		{"status", func() error { _, ok := m.SessionStatus(id); _ = ok; return nil }},
		{"screenshot", func() error { _, err := m.Screenshot(id); return err }},
		{"click(selector)", func() error { _, err := m.Click(id, "#a", nil, nil); return err }},
		{"click(x,y)", func() error { _, err := m.Click(id, "", &x, &y); return err }},
		{"type", func() error { _, err := m.Type(id, "hello"); return err }},
		{"key", func() error { _, err := m.Key(id, "Enter"); return err }},
	}
	for _, c := range cases {
		d0, w0 := f.discoveries.Load(), f.dials.Load()
		start := time.Now()
		if err := c.run(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		el := time.Since(start)
		d, w := f.discoveries.Load()-d0, f.dials.Load()-w0
		t.Logf("%-16s discoveries=%d dials=%d wall=%dms", c.name, d, w, el.Milliseconds())
		if c.name != "status" && (d > 1 || w > 1) {
			t.Errorf("%s made %d discoveries and %d dials, want at most 1 each", c.name, d, w)
		}
	}
}

func TestClickTimeoutAfterScrollReportsPartialEffects(t *testing.T) {
	shortBudget(t, 300*time.Millisecond, time.Second)
	f := startLatencyCDP(t, func(f *latencyCDP) {
		// The selector resolution scrolls the element into view and then
		// stalls past the deadline.
		f.evalDelay = map[string]time.Duration{"scrollIntoView": 2 * time.Second}
	})
	m, id := newBudgetSession(t, f)
	start := time.Now()
	st, err := m.Click(id, "#field", nil, nil)
	if el := time.Since(start); el > 1500*time.Millisecond {
		t.Fatalf("click ran %s, past action deadline plus report reserve", el)
	}
	ae, ok := AsActionIncomplete(err)
	if !ok {
		t.Fatalf("want *ActionIncompleteError, got %v", err)
	}
	if !ae.TimedOut || !ae.Reportable() {
		t.Errorf("timed_out=%v reportable=%v", ae.TimedOut, ae.Reportable())
	}
	e := ae.Effects
	if !e.Scrolled || e.ScrollY != 480 {
		t.Errorf("scrolled=%v scroll_y=%v, want true 480", e.Scrolled, e.ScrollY)
	}
	if e.Clicked || e.Dispatched {
		t.Errorf("clicked=%v dispatched=%v, but no mouse event was sent", e.Clicked, e.Dispatched)
	}
	if st.Done == nil || *st.Done || st.Effects == nil {
		t.Errorf("status done/effects not set: %+v", st)
	}
	if n := f.count("Input.dispatchMouseEvent"); n != 0 {
		t.Errorf("%d mouse events sent after the deadline", n)
	}
	// Never retried: let the stalled call finish, then check it ran once.
	time.Sleep(2200 * time.Millisecond)
	f.mu.Lock()
	n := f.scrollEvals
	f.mu.Unlock()
	if n != 1 {
		t.Errorf("selector resolution ran %d times, want exactly 1 (no retry)", n)
	}
}

func TestTypeTimeoutReportsLengthNotText(t *testing.T) {
	shortBudget(t, 250*time.Millisecond, time.Second)
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.methodDelay = map[string]time.Duration{"Input.insertText": 2 * time.Second}
		f.focus = "textarea"
	})
	m, id := newBudgetSession(t, f)
	_, err := m.Type(id, "héllo")
	ae, ok := AsActionIncomplete(err)
	if !ok {
		t.Fatalf("want incomplete error, got %v", err)
	}
	if ae.Effects.TypedLength != 5 || !ae.Effects.TypedUnconfirmed || !ae.Effects.Dispatched {
		t.Errorf("effects %+v", ae.Effects)
	}
	if strings.Contains(ae.Error(), "héllo") {
		t.Errorf("error leaks typed text: %v", ae)
	}
	if n := f.count("Input.insertText"); n != 1 {
		t.Errorf("insertText sent %d times, want exactly 1", n)
	}
}

func TestPlainFailureWithoutEffectsStaysPlain(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	// A selector that matches nothing resolves to null: nothing changed.
	_, err := m.Click(id, "#missing", nil, nil)
	if err == nil {
		t.Fatal("missing selector must fail")
	}
	if ae, ok := AsActionIncomplete(err); ok && ae.Reportable() {
		t.Errorf("a failure that changed nothing must stay a plain error: %v", err)
	}
}

func TestSuccessfulActionReportsDoneAndEffects(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	x, y := 5.0, 6.0
	st, err := m.Click(id, "", &x, &y)
	if err != nil {
		t.Fatal(err)
	}
	if st.Done == nil || !*st.Done || st.Effects == nil || !st.Effects.Clicked || !st.Effects.Dispatched {
		t.Errorf("status %+v effects %+v", st, st.Effects)
	}
	if st.URL != f.url {
		t.Errorf("url %q", st.URL)
	}
}

func TestUnattendedNativeDialogDismissesAndReportsIncomplete(t *testing.T) {
	for _, kind := range []string{"alert", "confirm", "prompt"} {
		t.Run(kind, func(t *testing.T) {
			f := startLatencyCDP(t, func(f *latencyCDP) {
				f.dialogOn = "Input.insertText"
				f.dialogType = kind
				f.focus = "textarea"
			})
			m, id := newBudgetSession(t, f)
			st, err := m.Type(id, "sample")
			ae, ok := AsActionIncomplete(err)
			if !ok || !errors.Is(err, errNativeDialog) {
				t.Fatalf("want incomplete native dialog result, got status=%+v err=%v", st, err)
			}
			if st.Done == nil || *st.Done || !ae.Effects.Dispatched {
				t.Fatalf("dialog action reported success or no dispatch: status=%+v effects=%+v", st, ae.Effects)
			}
			f.mu.Lock()
			dismissed := f.dialogDismissed
			f.mu.Unlock()
			if !dismissed || f.count("Page.enable") == 0 {
				t.Fatal("action connection did not subscribe and dismiss the native dialog")
			}
		})
	}
}

func TestAttachedViewerKeepsNativeDialogDecision(t *testing.T) {
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.dialogOn = "Input.insertText"
		f.dialogViewerDecision = true
		f.focus = "textarea"
	})
	m, id := newBudgetSession(t, f)
	if !m.MarkAttached(id) {
		t.Fatal("could not attach viewer")
	}
	_, err := m.Type(id, "sample")
	if !errors.Is(err, errNativeDialog) {
		t.Fatalf("want native dialog interruption, got %v", err)
	}
	f.mu.Lock()
	dismissed := f.dialogDismissed
	f.mu.Unlock()
	if dismissed {
		t.Fatal("agent dismissed a viewer-owned dialog")
	}
}

func TestExplicitHandoffKeepsNativeDialogDecisionWithoutViewer(t *testing.T) {
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.dialogOn = "Input.insertText"
		f.dialogViewerDecision = true
		f.focus = "textarea"
	})
	m, id := newBudgetSession(t, f)
	f.mu.Lock()
	f.onCall = func(method string, _ map[string]any) {
		if method == "Input.insertText" {
			forceHandoff(m, id)
		}
	}
	f.mu.Unlock()
	_, err := m.Type(id, "sample")
	if !errors.Is(err, errNativeDialog) && !errors.Is(err, errReadBackNoDriver) {
		t.Fatalf("want interrupted action after handoff, got %v", err)
	}
	if n := f.count("Page.handleJavaScriptDialog"); n != 0 {
		t.Fatalf("agent sent %d dialog dismissals after explicit handoff without an attached viewer", n)
	}
}

func TestNavigateHandoffAfterDialogSubscriptionRefusesDispatch(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	f.mu.Lock()
	f.onCall = func(method string, _ map[string]any) {
		if method == "Page.enable" {
			forceHandoff(m, id)
		}
	}
	f.mu.Unlock()
	_, err := m.Navigate(id, "http://example.test/next")
	if !errors.Is(err, ErrHandedOff) {
		t.Fatalf("navigate after handoff = %v, want ErrHandedOff", err)
	}
	if n := f.count("Page.navigate"); n != 0 {
		t.Fatalf("navigation dispatched %d times after handoff", n)
	}
}

func TestNavigateHandoffAfterDispatchSkipsFrameRead(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	before := f.count("Page.getFrameTree")
	f.mu.Lock()
	f.onCall = func(method string, _ map[string]any) {
		if method == "Page.navigate" {
			forceHandoff(m, id)
		}
	}
	f.mu.Unlock()
	st, err := m.Navigate(id, "http://example.test/next")
	ae, ok := AsActionIncomplete(err)
	if !ok || errors.Is(err, ErrHandedOff) || !errors.Is(err, errNavigationOutcomeUnknown) || !ae.Effects.Dispatched || !ae.Effects.Unknown {
		t.Fatalf("navigate after dispatch = %v, want incomplete effect", err)
	}
	if st.Done == nil || *st.Done || f.count("Page.navigate") != 1 {
		t.Fatalf("navigate status=%+v, calls=%d", st, f.count("Page.navigate"))
	}
	if n := f.count("Page.getFrameTree"); n != before {
		t.Fatalf("read frame tree %d times after handoff", n-before)
	}
}

func TestDialogDuringPreActionProbeDoesNotDispatchInput(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	f.mu.Lock()
	f.dialogOn = "Runtime.evaluate"
	f.mu.Unlock()
	x, y := 4.0, 5.0
	_, err := m.Click(id, "", &x, &y)
	if !errors.Is(err, errNativeDialog) {
		t.Fatalf("want native dialog interruption, got %v", err)
	}
	if f.count("Input.dispatchMouseEvent") != 0 {
		t.Fatal("input was dispatched after a pre-action dialog")
	}
}

func TestUnattendedBeforeUnloadCancelsNavigation(t *testing.T) {
	for _, responseFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(responseFirst), func(t *testing.T) {
			f := startLatencyCDP(t, nil)
			m, id := newBudgetSession(t, f)
			f.mu.Lock()
			f.dialogOn = "Page.navigate"
			f.dialogType = "beforeunload"
			f.dialogResponseFirst = responseFirst
			f.mu.Unlock()
			_, err := m.Navigate(id, "http://example.test/next")
			if !errors.Is(err, errNativeDialog) {
				t.Fatalf("navigation should report the dismissed dialog, got %v", err)
			}
			f.mu.Lock()
			dismissed := f.dialogDismissed
			f.mu.Unlock()
			if !dismissed || f.count("Page.navigate") != 1 {
				t.Fatalf("navigation retried or left dialog open: dismissed=%v", dismissed)
			}
		})
	}
}

func TestUnattendedDialogDismissalErrorIsReported(t *testing.T) {
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.dialogOn = "Page.navigate"
		f.dialogType = "beforeunload"
		f.dialogResponseFirst = true
		f.dialogDismissError = true
	})
	m, id := newBudgetSession(t, f)
	_, err := m.Navigate(id, "http://example.test/next")
	if err == nil || !strings.Contains(err.Error(), "dismiss native browser dialog: CDP error") {
		t.Fatalf("want dismissal error, got %v", err)
	}
}

func TestStatusIsBoundedAndFallsBackToLastURL(t *testing.T) {
	prev := cobrowseStatusProbeTimeout
	cobrowseStatusProbeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { cobrowseStatusProbeTimeout = prev })
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	if st, _ := m.SessionStatus(id); st.URL != f.url {
		t.Fatalf("first status url %q", st.URL)
	}
	f.jsonDelay = 3 * time.Second
	start := time.Now()
	st, _ := m.SessionStatus(id)
	if el := time.Since(start); el > time.Second {
		t.Errorf("status took %s with a stalled /json, want about 200ms", el)
	}
	if st.URL != "http://example.test/page" {
		t.Errorf("fallback url %q", st.URL)
	}
}

// The same ceilings hold for a TRACKED (local mode) manager: one dial per
// action, the pinned page's own socket, and no per-call discovery for the
// CDP calls themselves (the /json reads left are page-list syncs, which apply
// the page policy). Navigate still returns the open pages.
func TestActionLatencyProfileTracked(t *testing.T) {
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.jsonDelay, f.dialDelay, f.callDelay = 40*time.Millisecond, 25*time.Millisecond, 5*time.Millisecond
	})
	m, id := newTrackedBudgetSession(t, f, func(context.Context, string) error { return nil })
	x, y := 10.0, 10.0
	cases := []struct {
		name string
		run  func() error
	}{
		{"screenshot", func() error { _, err := m.Screenshot(id); return err }},
		{"click(selector)", func() error { _, err := m.Click(id, "#a", nil, nil); return err }},
		{"click(x,y)", func() error { _, err := m.Click(id, "", &x, &y); return err }},
		{"type", func() error { _, err := m.Type(id, "hello"); return err }},
		{"key", func() error { _, err := m.Key(id, "Enter"); return err }},
	}
	for _, c := range cases {
		d0, w0 := f.discoveries.Load(), f.dials.Load()
		start := time.Now()
		if err := c.run(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		d, w := f.discoveries.Load()-d0, f.dials.Load()-w0
		t.Logf("tracked %-16s page-list reads=%d dials=%d wall=%dms", c.name, d, w, time.Since(start).Milliseconds())
		if w > 1 {
			t.Errorf("%s dialed %d times, want at most 1", c.name, w)
		}
	}
	st, err := m.Navigate(id, "http://example.test/next")
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveTarget == "" || len(st.Targets) != 1 {
		t.Errorf("tracked Navigate lost the open pages: active=%q targets=%v", st.ActiveTarget, st.Targets)
	}
}

// An action that moves the only page to a refused address and then times out
// must never evaluate script in that page or report its URL.
func TestTimeoutOnRefusedPageNeverEvaluatesOrLeaksURL(t *testing.T) {
	shortBudget(t, 300*time.Millisecond, time.Second)
	f := startLatencyCDP(t, nil)
	presses := 0
	f.onCall = func(method string, params map[string]any) {
		if method == "Input.dispatchMouseEvent" && params["type"] == "mousePressed" {
			presses++
			f.mu.Lock()
			f.url = "http://private.test/secret"
			f.mu.Unlock()
			time.Sleep(700 * time.Millisecond)
		}
	}
	m, id := newTrackedBudgetSession(t, f, func(_ context.Context, raw string) error {
		if strings.Contains(raw, "private.test") {
			return fmt.Errorf("refused")
		}
		return nil
	})
	x, y := 5.0, 5.0
	st, err := m.Click(id, "", &x, &y)
	ae, ok := AsActionIncomplete(err)
	if !ok || !ae.TimedOut || !ae.Effects.Dispatched || !ae.Effects.Unknown {
		t.Fatalf("want a timed-out partial with unknown effects, got %v", err)
	}
	if strings.Contains(st.URL, "private") || strings.Contains(ae.Status.URL, "private") || strings.Contains(ae.Error(), "private") {
		t.Errorf("a refused page's URL leaked: %q", st.URL)
	}
	f.mu.Lock()
	methods := append([]string(nil), f.methods...)
	f.mu.Unlock()
	pressed := false
	for _, mth := range methods {
		if mth == "Input.dispatchMouseEvent" {
			pressed = true
			continue
		}
		if pressed && mth == "Runtime.evaluate" {
			t.Fatalf("script evaluated in a refused page after input was dispatched: %v", methods)
		}
	}
	time.Sleep(800 * time.Millisecond) // let the stalled call finish before cleanup
}

// A click that timed out between press and release gets a best-effort release
// on a fresh connection, so the page is not left with a held button.
func TestTimeoutBetweenPressAndReleaseSendsRelease(t *testing.T) {
	shortBudget(t, 300*time.Millisecond, time.Second)
	f := startLatencyCDP(t, nil)
	f.onCall = func(method string, params map[string]any) {
		if method == "Input.dispatchMouseEvent" && params["type"] == "mousePressed" {
			time.Sleep(600 * time.Millisecond)
		}
	}
	m, id := newBudgetSession(t, f)
	x, y := 5.0, 5.0
	_, err := m.Click(id, "", &x, &y)
	if _, ok := AsActionIncomplete(err); !ok {
		t.Fatalf("want a partial, got %v", err)
	}
	f.mu.Lock()
	n := 0
	for _, mth := range f.methods {
		if mth == "Input.dispatchMouseEvent" {
			n++
		}
	}
	f.mu.Unlock()
	if n != 3 { // moved, pressed, and the readback's release
		t.Errorf("%d mouse events, want moved+pressed+release = 3", n)
	}
	time.Sleep(500 * time.Millisecond)
}

// A failure that observed no change and did not dispatch returns the original
// error: same identity, same text.
func TestNonReportableTimeoutReturnsCauseUnchanged(t *testing.T) {
	shortBudget(t, 300*time.Millisecond, time.Second)
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.noScroll = true
		f.evalDelay = map[string]time.Duration{"scrollIntoView": 2 * time.Second}
	})
	m, id := newBudgetSession(t, f)
	_, err := m.Click(id, "#field", nil, nil)
	if err == nil {
		t.Fatal("want an error")
	}
	if _, ok := AsActionIncomplete(err); ok {
		t.Fatalf("an effect-free timeout must not be wrapped: %v", err)
	}
	if !strings.HasPrefix(err.Error(), "CDP read: ") || strings.Contains(err.Error(), "Not retried") || !isTimeoutErr(err) {
		t.Errorf("cause text or identity changed: %v", err)
	}
	time.Sleep(2 * time.Second)
}

// The before-probe has its own short limit: a stalled first probe does not eat
// the action's budget; the action proceeds with the before-state unknown.
func TestBeforeProbeStallDoesNotConsumeActionBudget(t *testing.T) {
	prev := beforeProbeLimit
	beforeProbeLimit = 150 * time.Millisecond
	t.Cleanup(func() { beforeProbeLimit = prev })
	f := startLatencyCDP(t, func(f *latencyCDP) { f.stallFirstProbe = 2 * time.Second })
	m, id := newBudgetSession(t, f)
	x, y := 5.0, 5.0
	start := time.Now()
	st, err := m.Click(id, "", &x, &y)
	if err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("click took %s: the stalled probe consumed the budget", el)
	}
	if st.Effects == nil || !st.Effects.Clicked {
		t.Errorf("effects %+v", st.Effects)
	}
}

// forceHandoff marks the session human-driven without any CDP traffic, so it
// can run from inside a fake endpoint's handler.
func forceHandoff(m *CobrowseSessionManager, id string) {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	s.mu.Lock()
	s.explicitHandoff = true
	s.mu.Unlock()
}

// handoffDuringProbe hands the session to a human while the pre-action probe is in
// flight (the probe awaits the page, so this is the slow-await window).
func handoffDuringProbe(m *CobrowseSessionManager, id string) func(string, map[string]any) {
	var once sync.Once
	return func(method string, params map[string]any) {
		if method != "Runtime.evaluate" {
			return
		}
		if expr, _ := params["expression"].(string); !strings.Contains(expr, "window.scrollX") {
			return
		}
		once.Do(func() { forceHandoff(m, id) })
	}
}

func inputOrCapture(f *latencyCDP) int {
	return f.count("Input.dispatchMouseEvent") + f.count("Input.dispatchKeyEvent") +
		f.count("Input.insertText") + f.count("Page.captureScreenshot")
}

func TestHandoffDuringBeforeProbeSendsNothing(t *testing.T) {
	x, y := 10.0, 10.0
	actions := map[string]func(m *CobrowseSessionManager, id string) error{
		"type": func(m *CobrowseSessionManager, id string) error { _, err := m.Type(id, "hi"); return err },
		"key":  func(m *CobrowseSessionManager, id string) error { _, err := m.Key(id, "Enter"); return err },
		"scroll": func(m *CobrowseSessionManager, id string) error {
			_, err := m.Scroll(id, "", &x, &y, 0, 100)
			return err
		},
		"click": func(m *CobrowseSessionManager, id string) error { _, err := m.Click(id, "", &x, &y); return err },
	}
	for name, run := range actions {
		t.Run(name, func(t *testing.T) {
			f := startLatencyCDP(t, nil)
			m, id := newBudgetSession(t, f)
			f.mu.Lock()
			f.onCall = handoffDuringProbe(m, id)
			f.mu.Unlock()
			err := run(m, id)
			if !errors.Is(err, ErrHandedOff) {
				t.Fatalf("err = %v, want ErrHandedOff", err)
			}
			if n := inputOrCapture(f); n != 0 {
				t.Fatalf("%d input/capture calls after handoff", n)
			}
		})
	}
}

func TestHandoffBeforeCaptureSendsNothing(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	var once sync.Once
	f.mu.Lock()
	// The capture's connection is the last await; hand off on the dial.
	f.onJSON = func() { once.Do(func() { forceHandoff(m, id) }) }
	f.mu.Unlock()
	if _, _, err := m.ScreenshotStatus(id); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("err = %v, want ErrHandedOff", err)
	}
	if n := inputOrCapture(f); n != 0 {
		t.Fatalf("%d capture calls after handoff", n)
	}
}

func TestHandoffDuringFenceSyncSendsNothing(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newTrackedBudgetSession(t, f, func(context.Context, string) error { return nil })
	x, y := 10.0, 10.0
	var armed, fired atomic.Bool
	f.mu.Lock()
	f.onCall = func(method string, params map[string]any) {
		if expr, _ := params["expression"].(string); strings.Contains(expr, "window.scrollX") {
			armed.Store(true)
		}
	}
	f.onJSON = func() {
		if armed.Load() && fired.CompareAndSwap(false, true) {
			forceHandoff(m, id)
		}
	}
	f.mu.Unlock()
	if _, err := m.Click(id, "", &x, &y); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("err = %v, want ErrHandedOff", err)
	}
	if n := inputOrCapture(f); n != 0 {
		t.Fatalf("%d input calls after handoff", n)
	}
}

func TestPopupActiveDuringProbeSendsNothing(t *testing.T) {
	x, y := 5.0, 5.0
	actions := map[string]func(m *CobrowseSessionManager, id string) error{
		"type": func(m *CobrowseSessionManager, id string) error { _, err := m.Type(id, "hi"); return err },
		"key":  func(m *CobrowseSessionManager, id string) error { _, err := m.Key(id, "Enter"); return err },
		"scroll": func(m *CobrowseSessionManager, id string) error {
			_, err := m.Scroll(id, "", &x, &y, 0, 100)
			return err
		},
		"click": func(m *CobrowseSessionManager, id string) error { _, err := m.Click(id, "", &x, &y); return err },
	}
	for name, run := range actions {
		t.Run(name, func(t *testing.T) {
			f := newFakeDevTools(t)
			withOpeners(t, map[string]string{"p": "a"})
			f.set([2]string{"a", "http://app.test/"})
			var events []string
			m, id := startTracked(t, f, &events)
			var once sync.Once
			f.mu.Lock()
			f.onCall = func(page, method string) {
				if method == "Runtime.evaluate" {
					once.Do(func() { f.set([2]string{"a", "http://app.test/"}, [2]string{"p", "http://login.test/"}) })
				}
			}
			f.mu.Unlock()
			if err := run(m, id); !errors.Is(err, ErrTargetChanged) {
				t.Fatalf("err = %v, want ErrTargetChanged", err)
			}
			for _, pg := range []string{"a", "p"} {
				for _, c := range f.callsOn(pg) {
					if strings.HasPrefix(c, "Input.") || c == "Page.captureScreenshot" {
						t.Fatalf("%s reached page %s: %v", c, pg, f.callsOn(pg))
					}
				}
			}
		})
	}
}

func TestTrackedActionStaysWithinOneBudget(t *testing.T) {
	shortBudget(t, 100*time.Millisecond, 50*time.Millisecond)
	f := startLatencyCDP(t, nil)
	m, id := newTrackedBudgetSession(t, f, func(context.Context, string) error { return nil })
	f.mu.Lock()
	f.jsonDelay = 500 * time.Millisecond
	f.mu.Unlock()
	x, y := 10.0, 10.0
	start := time.Now()
	_, _ = m.Click(id, "", &x, &y)
	if d := time.Since(start); d > 150*time.Millisecond+100*time.Millisecond {
		t.Fatalf("click took %v with a 150ms combined budget", d)
	}
	if n := f.count("Input.dispatchMouseEvent"); n != 0 {
		t.Fatalf("%d mouse events with discovery out of budget", n)
	}
}

func TestDispatchedThenTransportErrorIsReportableAndUnknown(t *testing.T) {
	x, y := 10.0, 10.0
	for name, method := range map[string]string{"key": "Input.dispatchKeyEvent", "scroll": "Input.dispatchMouseEvent"} {
		t.Run(name, func(t *testing.T) {
			f := startLatencyCDP(t, func(f *latencyCDP) { f.dropOn = map[string]bool{method: true} })
			m, id := newBudgetSession(t, f)
			var err error
			if name == "key" {
				_, err = m.Key(id, "Enter")
			} else {
				_, err = m.Scroll(id, "", &x, &y, 0, 100)
			}
			ae, ok := AsActionIncomplete(err)
			if !ok {
				t.Fatalf("err = %v, want *ActionIncompleteError", err)
			}
			if !ae.Reportable() || !ae.Effects.Dispatched || !ae.Effects.Unknown {
				t.Fatalf("effects = %+v reportable=%v", ae.Effects, ae.Reportable())
			}
		})
	}
}

// A handoff while the input call is in flight must stop the read-back: the page
// is not evaluated during human control, and the action reports its outcome as
// unknown rather than as done.
func TestHandoffDuringInputSkipsReadBack(t *testing.T) {
	x, y := 10.0, 10.0
	cases := map[string]struct {
		method string
		run    func(m *CobrowseSessionManager, id string) error
	}{
		"type": {"Input.insertText", func(m *CobrowseSessionManager, id string) error { _, err := m.Type(id, "hi"); return err }},
		"key":  {"Input.dispatchKeyEvent", func(m *CobrowseSessionManager, id string) error { _, err := m.Key(id, "Enter"); return err }},
		"scroll": {"Input.dispatchMouseEvent", func(m *CobrowseSessionManager, id string) error {
			_, err := m.Scroll(id, "", &x, &y, 0, 100)
			return err
		}},
		"click": {"Input.dispatchMouseEvent", func(m *CobrowseSessionManager, id string) error { _, err := m.Click(id, "", &x, &y); return err }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := startLatencyCDP(t, nil)
			m, id := newBudgetSession(t, f)
			var once sync.Once
			f.mu.Lock()
			f.onCall = func(method string, params map[string]any) {
				if method == tc.method {
					once.Do(func() { forceHandoff(m, id) })
				}
			}
			f.mu.Unlock()
			err := tc.run(m, id)
			ae, ok := AsActionIncomplete(err)
			if !ok {
				t.Fatalf("err = %v, want *ActionIncompleteError", err)
			}
			if errors.Is(err, ErrHandedOff) {
				t.Fatalf("err wraps ErrHandedOff, which means nothing was sent")
			}
			if !ae.Reportable() || !ae.Effects.Dispatched || !ae.Effects.Unknown {
				t.Fatalf("effects = %+v reportable=%v", ae.Effects, ae.Reportable())
			}
			if ae.Status.Done == nil || *ae.Status.Done {
				t.Fatalf("status done = %v, want false", ae.Status.Done)
			}
			want := 1
			if name == "scroll" {
				want++
			} // target-container snapshot before the wheel
			if n := f.count("Runtime.evaluate"); n != want {
				t.Fatalf("%d evaluations; want %d pre-input reads and none after handoff", n, want)
			}
		})
	}
}

// A click is three awaited mouse events. A handoff during one of them stops the
// rest: no press or release is sent under human control, and the click reports
// an incomplete, unknown outcome instead of a refusal.
func TestHandoffMidClickStopsRemainingEvents(t *testing.T) {
	x, y := 10.0, 10.0
	for _, tc := range []struct {
		on   string
		want int
	}{{"mouseMoved", 1}, {"mousePressed", 2}} {
		t.Run(tc.on, func(t *testing.T) {
			f := startLatencyCDP(t, nil)
			m, id := newBudgetSession(t, f)
			var once sync.Once
			f.mu.Lock()
			f.onCall = func(method string, params map[string]any) {
				if method == "Input.dispatchMouseEvent" && params["type"] == tc.on {
					once.Do(func() { forceHandoff(m, id) })
				}
			}
			f.mu.Unlock()
			_, err := m.Click(id, "", &x, &y)
			ae, ok := AsActionIncomplete(err)
			if !ok {
				t.Fatalf("err = %v, want *ActionIncompleteError", err)
			}
			if errors.Is(err, ErrHandedOff) {
				t.Fatalf("err wraps ErrHandedOff, which means nothing was sent")
			}
			if !ae.Reportable() || !ae.Effects.Dispatched || !ae.Effects.Unknown {
				t.Fatalf("effects = %+v reportable=%v", ae.Effects, ae.Reportable())
			}
			if n := f.count("Input.dispatchMouseEvent"); n != tc.want {
				t.Fatalf("%d mouse events, want %d (none after the handoff)", n, tc.want)
			}
			if n := f.count("Runtime.evaluate"); n != 1 {
				t.Fatalf("%d evaluations; want only the pre-action probe", n)
			}
		})
	}
}

// Key sends key-down then key-up; a handoff during the key-down stops the key-up.
func TestHandoffMidKeyStopsKeyUp(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	var once sync.Once
	f.mu.Lock()
	f.onCall = func(method string, params map[string]any) {
		if method == "Input.dispatchKeyEvent" {
			once.Do(func() { forceHandoff(m, id) })
		}
	}
	f.mu.Unlock()
	_, err := m.Key(id, "Enter")
	ae, ok := AsActionIncomplete(err)
	if !ok || errors.Is(err, ErrHandedOff) {
		t.Fatalf("err = %v, want *ActionIncompleteError not wrapping ErrHandedOff", err)
	}
	if !ae.Effects.Dispatched || !ae.Effects.Unknown {
		t.Fatalf("effects = %+v", ae.Effects)
	}
	if n := f.count("Input.dispatchKeyEvent"); n != 1 {
		t.Fatalf("%d key events, want 1 (no key-up after the handoff)", n)
	}
}

// The recovery read-back's cleanup release is awaited; a handoff during it must
// stop the probe, so nothing is evaluated during human control.
func TestHandoffDuringCleanupReleaseSkipsProbe(t *testing.T) {
	shortBudget(t, 300*time.Millisecond, time.Second)
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	var once sync.Once
	f.mu.Lock()
	f.onCall = func(method string, params map[string]any) {
		if method != "Input.dispatchMouseEvent" {
			return
		}
		switch params["type"] {
		case "mousePressed":
			time.Sleep(600 * time.Millisecond)
		case "mouseReleased":
			once.Do(func() { forceHandoff(m, id) })
		}
	}
	f.mu.Unlock()
	x, y := 5.0, 5.0
	_, err := m.Click(id, "", &x, &y)
	ae, ok := AsActionIncomplete(err)
	if !ok || errors.Is(err, ErrHandedOff) {
		t.Fatalf("err = %v, want *ActionIncompleteError not wrapping ErrHandedOff", err)
	}
	if !ae.Effects.Dispatched || !ae.Effects.Unknown {
		t.Fatalf("effects = %+v", ae.Effects)
	}
	if n := f.count("Runtime.evaluate"); n != 1 {
		t.Fatalf("%d evaluations; want only the pre-action probe after the handoff", n)
	}
	time.Sleep(500 * time.Millisecond)
}

// A status read whose page sync is slow must not hold an action past its own
// budget: the action waits for the target-set sync only as long as its
// context allows.
func TestConcurrentSlowStatusDoesNotHoldActionPastBudget(t *testing.T) {
	shortBudget(t, 100*time.Millisecond, 50*time.Millisecond)
	f := startLatencyCDP(t, nil)
	m, id := newTrackedBudgetSession(t, f, func(context.Context, string) error { return nil })
	entered := make(chan struct{})
	var once sync.Once
	f.mu.Lock()
	f.jsonDelay = 750 * time.Millisecond
	f.onJSON = func() { once.Do(func() { close(entered) }) }
	f.mu.Unlock()

	go func() { _, _ = m.SessionStatus(id) }()
	<-entered // the status read now holds the sync while its discovery stalls

	x, y := 10.0, 10.0
	start := time.Now()
	_, _ = m.Click(id, "", &x, &y)
	if d := time.Since(start); d > 150*time.Millisecond+100*time.Millisecond {
		t.Fatalf("click took %v behind a slow concurrent status, with a 150ms combined budget", d)
	}
	if n := f.count("Input.dispatchMouseEvent"); n != 0 {
		t.Fatalf("%d mouse events with the sync out of budget", n)
	}
	time.Sleep(time.Second) // let the status read finish before the fake closes
}
