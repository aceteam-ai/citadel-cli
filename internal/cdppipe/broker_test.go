package cdppipe

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeBrowser answers the browser side of a pipe with flat CDP sessions.
type fakeBrowser struct {
	t    *testing.T
	cmds net.Conn
	out  net.Conn

	mu       sync.Mutex
	sessions int
	detached []string
	seen     []map[string]any

	// holdDiscover, when set, delays the answer to target discovery until it
	// closes; other commands are still answered.
	holdDiscover chan struct{}
}

func startFake(t *testing.T) (*Broker, *fakeBrowser) {
	t.Helper()
	return startFakeHeld(t, nil)
}

func startFakeHeld(t *testing.T, holdDiscover chan struct{}) (*Broker, *fakeBrowser) {
	t.Helper()
	nodeOut, cmds := net.Pipe()
	events, nodeIn := net.Pipe()
	f := &fakeBrowser{t: t, cmds: cmds, out: events, holdDiscover: holdDiscover}
	go f.serve()
	b := New(nodeIn, nodeOut)
	t.Cleanup(b.Close)
	return b, f
}

func (f *fakeBrowser) send(v any) {
	raw, _ := json.Marshal(v)
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = f.out.Write(append(raw, 0))
}

func (f *fakeBrowser) serve() {
	r := bufio.NewReader(f.cmds)
	for {
		raw, err := r.ReadBytes(0)
		if err != nil {
			f.out.Close()
			return
		}
		var m map[string]any
		if err := json.Unmarshal(raw[:len(raw)-1], &m); err != nil {
			f.t.Errorf("broker sent bad JSON %q: %v", raw, err)
			return
		}
		f.mu.Lock()
		f.seen = append(f.seen, m)
		f.mu.Unlock()
		reply := map[string]any{"id": m["id"], "result": map[string]any{}}
		if s, ok := m["sessionId"]; ok {
			reply["sessionId"] = s
			reply["result"] = map[string]any{"echo": m["method"], "session": s}
			f.send(reply)
			continue
		}
		params, _ := m["params"].(map[string]any)
		switch m["method"] {
		case "Target.setDiscoverTargets":
			discover := func() {
				for _, id := range []string{"old", "new"} {
					f.send(map[string]any{"method": "Target.targetCreated", "params": map[string]any{"targetInfo": map[string]any{"targetId": id}}})
				}
				f.send(reply)
			}
			if f.holdDiscover != nil {
				go func() {
					<-f.holdDiscover
					discover()
				}()
			} else {
				discover()
			}
			continue
		case "Target.getTargets":
			page := func(id, typ string) map[string]any {
				return map[string]any{"targetId": id, "type": typ, "title": id, "url": "https://example.test/" + id}
			}
			reply["result"] = map[string]any{"targetInfos": []any{page("old", "page"), page("w", "worker"), page("new", "page")}}
		case "Browser.getVersion":
			reply["result"] = map[string]any{"product": "Chrome/1", "userAgent": "UA"}
		case "Target.attachToTarget", "Target.attachToBrowserTarget":
			if params["targetId"] == "missing" {
				delete(reply, "result")
				reply["error"] = map[string]any{"code": -1, "message": "no target"}
				break
			}
			f.mu.Lock()
			f.sessions++
			reply["result"] = map[string]any{"sessionId": fmt.Sprintf("S%d", f.sessions)}
			f.mu.Unlock()
		case "Target.detachFromTarget":
			f.mu.Lock()
			f.detached = append(f.detached, params["sessionId"].(string))
			f.mu.Unlock()
		}
		f.send(reply)
	}
}

func getJSON(t *testing.T, b *Broker, path string, v any) {
	t.Helper()
	c := &http.Client{Transport: Transport(), Timeout: 5 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d%s", b.Handle(), path))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("%s: %s %s", path, resp.Status, raw)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

func dialWS(t *testing.T, b *Broker, kind, id string) *websocket.Conn {
	t.Helper()
	ws, _, err := Dialer().Dial(b.wsURL(kind, id), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	return ws
}

func roundTrip(t *testing.T, ws *websocket.Conn, req map[string]any) map[string]any {
	t.Helper()
	if err := ws.WriteJSON(req); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := ws.ReadJSON(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestEndpointsMatchADebugPort(t *testing.T) {
	b, _ := startFake(t)
	var version map[string]string
	getJSON(t, b, "/json/version", &version)
	if version["User-Agent"] != "UA" || version["webSocketDebuggerUrl"] != b.wsURL("browser", b.browserID) {
		t.Fatalf("version = %v", version)
	}
	var pages []map[string]string
	getJSON(t, b, "/json", &pages)
	if len(pages) != 2 || pages[0]["id"] != "new" || pages[1]["id"] != "old" {
		t.Fatalf("pages must be newest first, workers left out: %v", pages)
	}
}

// A page list requested before target discovery has finished must wait for it,
// or it comes back in the browser's order instead of newest first.
func TestPagesWaitForTargetDiscovery(t *testing.T) {
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	b, _ := startFakeHeld(t, hold)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	early, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if pages, err := b.pages(early); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pages before discovery = %v, %v, want a wait", pages, err)
	}
	release()
	pages, err := b.pages(ctx)
	if err != nil || len(pages) != 2 || pages[0].ID != "new" || pages[1].ID != "old" {
		t.Fatalf("pages after discovery = %v, %v, want newest first", pages, err)
	}
}

func TestClientsGetSeparateSessions(t *testing.T) {
	b, f := startFake(t)
	one, two := dialWS(t, b, "page", "new"), dialWS(t, b, "browser", b.browserID)
	// Both use id 1, as every short-lived CDP call here does.
	a := roundTrip(t, one, map[string]any{"id": 1, "method": "A"})
	c := roundTrip(t, two, map[string]any{"id": 1, "method": "B"})
	ra, rc := a["result"].(map[string]any), c["result"].(map[string]any)
	if ra["echo"] != "A" || rc["echo"] != "B" || ra["session"] == rc["session"] {
		t.Fatalf("answers crossed: %v / %v", a, c)
	}
	if _, leaked := a["sessionId"]; leaked {
		t.Fatalf("the client's own session id must stay implicit: %v", a)
	}

	// Closing one connection ends its session only.
	one.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		got := strings.Join(f.detached, ",")
		f.mu.Unlock()
		if got == ra["session"] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("detached = %q, want %v", got, ra["session"])
		}
		time.Sleep(5 * time.Millisecond)
	}
	roundTrip(t, two, map[string]any{"id": 2, "method": "C"})
}

func TestChildSessionsBelongToTheirClient(t *testing.T) {
	b, f := startFake(t)
	one, two := dialWS(t, b, "page", "new"), dialWS(t, b, "page", "old")
	s := roundTrip(t, one, map[string]any{"id": 1, "method": "A"})["result"].(map[string]any)["session"]
	f.send(map[string]any{"sessionId": s, "method": "Target.attachedToTarget", "params": map[string]any{"sessionId": "child"}})
	var ev map[string]any
	if err := one.ReadJSON(&ev); err != nil || ev["method"] != "Target.attachedToTarget" {
		t.Fatalf("event = %v, %v", ev, err)
	}
	if got := roundTrip(t, one, map[string]any{"id": 2, "method": "D", "sessionId": "child"}); got["sessionId"] != "child" {
		t.Fatalf("child answer must keep its session id: %v", got)
	}
	// Another connection may not use it, and is cut off for trying.
	_ = two.WriteJSON(map[string]any{"id": 1, "method": "E", "sessionId": "child"})
	if err := two.ReadJSON(&ev); err == nil {
		t.Fatalf("foreign session accepted: %v", ev)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.seen {
		if m["method"] == "E" {
			t.Fatal("foreign command reached the browser")
		}
	}
}

func TestIntegerSessionIDInAnEventIsNotASession(t *testing.T) {
	b, f := startFake(t)
	ws := dialWS(t, b, "page", "new")
	s := roundTrip(t, ws, map[string]any{"id": 1, "method": "A"})["result"].(map[string]any)["session"]
	f.send(map[string]any{"sessionId": s, "method": "Page.screencastFrame", "params": map[string]any{"sessionId": 7, "data": "x"}})
	var ev map[string]any
	if err := ws.ReadJSON(&ev); err != nil || ev["params"].(map[string]any)["sessionId"] != float64(7) {
		t.Fatalf("frame = %v, %v", ev, err)
	}
}

func TestDetachAndCloseEndConnections(t *testing.T) {
	b, f := startFake(t)
	one, two := dialWS(t, b, "page", "new"), dialWS(t, b, "page", "old")
	s := roundTrip(t, one, map[string]any{"id": 1, "method": "A"})["result"].(map[string]any)["session"]
	f.send(map[string]any{"method": "Target.detachedFromTarget", "params": map[string]any{"sessionId": s}})
	if _, _, err := one.ReadMessage(); err == nil {
		t.Fatal("connection to a closed page stayed open")
	}
	roundTrip(t, two, map[string]any{"id": 1, "method": "A"})

	f.out.Close() // the browser is gone
	if _, _, err := two.ReadMessage(); err == nil {
		t.Fatal("connection outlived the browser")
	}
	<-b.done
	// A dead handle is an error, never a TCP dial.
	if _, err := DialContext(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", b.Handle())); !errors.Is(err, ErrClosed) {
		t.Fatalf("dial after close = %v, want ErrClosed", err)
	}
}

func TestUnknownTargetsAndMalformedInputAreRefused(t *testing.T) {
	b, f := startFake(t)
	for _, u := range []string{b.wsURL("page", "missing"), b.wsURL("browser", "someone-else")} {
		if ws, _, err := Dialer().Dial(u, nil); err == nil {
			ws.Close()
			t.Fatalf("%s accepted", u)
		}
	}
	f.mu.Lock()
	_, _ = f.out.Write([]byte("not json\x00"))
	f.mu.Unlock()
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
		t.Fatal("broker kept running after losing the message framing")
	}
}

func TestHandlesAreOutsideThePortRange(t *testing.T) {
	b, _ := startFake(t)
	if b.Handle() <= 65535 || !IsHandle(b.Handle()) || IsHandle(65535) {
		t.Fatalf("handle %d overlaps the TCP port range", b.Handle())
	}
}
