package cobrowsestream

import (
	"encoding/json"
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
	value = map[string]any{"error": "hidden"}
	if text, reason := c.readSelection(); text != "" || reason != "hidden" {
		t.Fatalf("hidden selection = %q, %q", text, reason)
	}
	value = map[string]any{"text": strings.Repeat("🌏", 1025)}
	if text, reason := c.readSelection(); text != "" || reason != "too_large" {
		t.Fatalf("oversized UTF-8 selection = %q, %q", text, reason)
	}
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
