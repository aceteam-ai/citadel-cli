package cobrowsestream

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestReadSelectionBoundsAndFixedErrors(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	withFakeCDP(t, f)
	c, err := dialCDP(9222, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	value := any(map[string]any{"text": "café 🌏"})
	f.evaluateValue = func(string) any { return value }
	if text, reason := c.readSelection(); text != "café 🌏" || reason != "" {
		t.Fatalf("selection = %q, %q", text, reason)
	}
	f.mu.Lock()
	params := f.evaluateParams[len(f.evaluateParams)-1]
	f.mu.Unlock()
	if params["contextId"] != float64(7) {
		t.Fatalf("selection did not use isolated world: %#v", params)
	}
	value = map[string]any{"error": "hidden"}
	if text, reason := c.readSelection(); text != "" || reason != "hidden" {
		t.Fatalf("hidden selection = %q, %q", text, reason)
	}
	value = map[string]any{"text": strings.Repeat("🌏", 1025)}
	if text, reason := c.readSelection(); text != "" || reason != "too_large" {
		t.Fatalf("oversized UTF-8 selection = %q, %q", text, reason)
	}
	c.unsafeCapture.Store(true)
	if text, reason := c.readSelection(); text != "" || reason != "unavailable" {
		t.Fatalf("unsafe capture selection = %q, %q", text, reason)
	}
	c.unsafeCapture.Store(false)
	c.captureUnavailable.Store(true)
	if text, reason := c.readSelection(); text != "" || reason != "unavailable" {
		t.Fatalf("unavailable capture selection = %q, %q", text, reason)
	}
}

func TestReadSelectionVisibilityInRealBrowser(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("real browser test")
	}
	c, done := maskBrowserSession(t, `<!doctype html><style>body{margin:0}</style>
		<p id="first">Visible first</p>
		<p id="second">Visible second</p>
		<div style="width:40px;height:20px;overflow:hidden;white-space:nowrap"><span id="clipped">Clipped secret</span></div>
		<p id="clip-path" style="clip-path:inset(100%)">Clip path secret</p>
		<p id="transparent" style="color:transparent">Transparent secret</p>
		<p id="masked" style="-webkit-text-security:disc">Masked secret</p>
		<p id="offscreen" style="margin-top:3000px">Offscreen secret</p>`, nil)
	defer done()
	selectText := func(start, end string) {
		t.Helper()
		expr := `(function(){const first=document.getElementById(` + string(mustJSON(t, start)) + `).firstChild;
			const last=document.getElementById(` + string(mustJSON(t, end)) + `).firstChild;
			const range=document.createRange();range.setStart(first,0);range.setEnd(last,last.length);
			const sel=window.getSelection();sel.removeAllRanges();sel.addRange(range);
			return true})()`
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := c.command(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ start, end, wantText, wantReason string }{
		{"first", "first", "Visible first", ""},
		{"first", "second", "Visible first", ""},
		{"clipped", "clipped", "", "hidden"},
		{"clip-path", "clip-path", "", "hidden"},
		{"transparent", "transparent", "", "hidden"},
		{"masked", "masked", "", "hidden"},
		{"offscreen", "offscreen", "", "hidden"},
	} {
		selectText(tc.start, tc.end)
		text, reason := c.readSelection()
		if reason != tc.wantReason || (tc.wantText != "" && !strings.Contains(text, tc.wantText)) ||
			(tc.start != tc.end && !strings.Contains(text, "Visible second")) {
			t.Errorf("selection %s to %s = %q, %q; want text %q, reason %q", tc.start, tc.end, text, reason, tc.wantText, tc.wantReason)
		}
	}
	selectText("first", "first")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := c.command(ctx, "Runtime.evaluate", map[string]any{
		"expression": `window.getSelection = () => ({rangeCount:1,isCollapsed:false,toString:()=>"forged text"});
			Selection.prototype.toString = () => "forged text";
			Range.prototype.getClientRects = () => [{left:0,top:0,right:100,bottom:20,width:100,height:20}];
			getComputedStyle = () => ({display:"block",visibility:"visible",opacity:1}); true`,
		"returnByValue": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if text, reason := c.readSelection(); text != "Visible first" || reason != "" {
		t.Fatalf("main-world overrides affected selection = %q, %q", text, reason)
	}
}

func mustJSON(t *testing.T, value string) []byte {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSelectionReadRequiresLiveControl(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	var reads atomic.Int32
	f.evaluateValue = func(expr string) any {
		if strings.Contains(expr, "window.getSelection()") {
			reads.Add(1)
			return map[string]any{"text": "café 🌏"}
		}
		return 12.5
	}
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-selection")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := 0; i < 2; i++ { // init and first frame
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Fatal(err)
		}
	}
	request := []byte(`{"type":"selection_read","request_id":"copy_1"}`)
	if err := conn.WriteMessage(websocket.TextMessage, request); err != nil {
		t.Fatal(err)
	}
	sess.waitInputChecks(t, 1)
	if reads.Load() != 0 {
		t.Fatal("observer triggered a selection read")
	}
	sess.setHumanControl(true)
	if err := conn.WriteMessage(websocket.TextMessage, request); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if kind != websocket.TextMessage {
			continue
		}
		var reply map[string]any
		if json.Unmarshal(raw, &reply) != nil || reply["type"] != SelectionResultType {
			continue
		}
		if reply["request_id"] != "copy_1" || reply["text"] != "café 🌏" || reply["ok"] != true {
			t.Fatalf("selection reply = %#v", reply)
		}
		break
	}
	if reads.Load() != 1 {
		t.Fatalf("selection reads = %d, want 1", reads.Load())
	}
	sess.setHumanControl(false)
	if err := conn.WriteMessage(websocket.TextMessage, request); err != nil {
		t.Fatal(err)
	}
	sess.waitInputChecks(t, 5)
	if reads.Load() != 1 {
		t.Fatal("handback triggered a selection read")
	}
}

func TestSelectionReadDropsResultOnHandback(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true, humanControl: true}
	f.evaluateValue = func(expr string) any {
		if strings.Contains(expr, "window.getSelection()") {
			sess.setHumanControl(false)
			return map[string]any{"text": "must stay private"}
		}
		return 12.5
	}
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-selection")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := 0; i < 2; i++ {
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"selection_read","request_id":"copy_2"}`)); err != nil {
		t.Fatal(err)
	}
	sess.waitInputChecks(t, 3)
	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	for {
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if kind == websocket.TextMessage && strings.Contains(string(raw), "selection_result") {
			t.Fatal("selection escaped after handback")
		}
	}
}
