package cobrowsestream

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/gorilla/websocket"
)

func TestMountedStreamRevokesBrowserAccess(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	withFakeCDP(t, f)
	var allowed atomic.Bool
	allowed.Store(true)
	sess := &fakeSession{port: 9222, attachable: true}
	h := NewStreamHandler(Config{PermissionSource: func() (*config.Permissions, error) {
		return &config.Permissions{Browser: allowed.Load()}, nil
	}}, sess, func(*http.Request) bool { return true })
	ts := httptest.NewServer(h)
	defer ts.Close()
	u := "ws" + strings.TrimPrefix(ts.URL, "http") + "/?id=cb-1"
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("permitted viewer did not attach: %v", err)
	}
	allowed.Store(false)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatal("active viewer was not closed after Browser revocation")
			}
			break
		}
	}
	if conn2, resp, err := websocket.DefaultDialer.Dial(u, nil); err == nil {
		conn2.Close()
		t.Fatal("new viewer admitted after Browser revocation")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("new viewer status = %v, want 403", resp)
	}
}

func newMountedHarness(t *testing.T, sess Session, f *fakeChrome, allowed string) *httptest.Server {
	t.Helper()
	withFakeCDP(t, f)
	h := NewStreamHandler(Config{}, sess, func(r *http.Request) bool { return r.Header.Get("Origin") == allowed })
	h.SetSilent()
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		deadline := time.Now().Add(10 * time.Second)
		for h.ActiveConnections() != 0 && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
	})
	t.Cleanup(ts.Close)
	return ts
}

func TestMountedStreamRefusesForeignOrigin(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newMountedHarness(t, sess, f, "http://127.0.0.1:1")
	u := "ws" + strings.TrimPrefix(ts.URL, "http") + "/?id=cb-1"
	for _, origin := range []string{"", "http://evil.test", "null"} {
		hdr := http.Header{}
		if origin != "" {
			hdr.Set("Origin", origin)
		}
		conn, resp, err := websocket.DefaultDialer.Dial(u, hdr)
		if err == nil {
			conn.Close()
			t.Fatalf("origin %q: upgrade must be refused", origin)
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q: want 403, got %v", origin, resp)
		}
	}
	if a, _ := sess.counts(); a != 0 {
		t.Fatal("a refused viewer must never attach")
	}
}

// TestMountedStreamForwardsInputOnlyAfterHandoff is the S4 acceptance item
// "input is forwarded only after handoff" through the mountable handler.
func TestMountedStreamForwardsInputOnlyAfterHandoff(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeSession{port: 9222, attachable: true}
	ts := newMountedHarness(t, sess, f, "http://127.0.0.1:1")
	hdr := http.Header{"Origin": []string{"http://127.0.0.1:1"}}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/?id=cb-1", hdr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, _ = conn.ReadMessage()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, _ = conn.ReadMessage()

	in, _ := json.Marshal(InputMessage{Type: InputTypeKey, KeyEvent: "keyDown", Key: "a", Text: "a"})
	_ = conn.WriteMessage(websocket.TextMessage, in)
	sess.waitInputChecks(t, 1)
	f.mu.Lock()
	n := len(f.keys)
	f.mu.Unlock()
	if n != 0 {
		t.Fatalf("input reached the browser before handoff (%d keys)", n)
	}
	sess.setHumanControl(true)
	_ = conn.WriteMessage(websocket.TextMessage, in)
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		n = len(f.keys)
		f.mu.Unlock()
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("input after handoff never reached the browser")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
