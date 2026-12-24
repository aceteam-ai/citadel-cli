package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// runEffectProbeRealBrowser checks the CDP behavior that an effect guard would
// depend on. It is observe only: every request is continued unchanged.
func runEffectProbeRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	var posts, workerPosts atomic.Int64
	var documentSeen atomic.Bool
	var workerFetchUnavailable atomic.Bool
	var framePaused, popupPaused atomic.Bool
	var frameReached, popupReached atomic.Bool
	var frameEscaped, popupEscaped atomic.Bool
	var framePausedAt, popupPausedAt atomic.Pointer[time.Time]
	var frameDelay, popupDelay atomic.Pointer[time.Duration]
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/frame" {
			frameEscaped.Store(!framePaused.Load())
			if at := framePausedAt.Load(); at != nil {
				delay := time.Since(*at)
				frameDelay.Store(&delay)
			}
			frameReached.Store(true)
			fmt.Fprint(w, `<!doctype html><p>frame loaded</p>`)
			return
		}
		if r.URL.Path == "/popup" {
			popupEscaped.Store(!popupPaused.Load())
			if at := popupPausedAt.Load(); at != nil {
				delay := time.Since(*at)
				popupDelay.Store(&delay)
			}
			popupReached.Store(true)
			fmt.Fprint(w, `<!doctype html><p>popup loaded</p>`)
			return
		}
		if r.URL.Path == "/post" {
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/worker-post" {
			workerPosts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/worker.js" {
			w.Header().Set("Content-Type", "text/javascript")
			fmt.Fprint(w, `self.onmessage=()=>fetch('/worker-post',{method:'POST',body:'probe'})`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><button id="post" onclick="fetch('/post',{method:'POST',body:'probe'})">send</button><button id="worker" onclick="const w=new Worker('/worker.js');w.postMessage('run')">worker</button><button id="frame" onclick="const f=document.createElement('iframe');f.src='/frame';document.body.append(f)">frame</button><button id="popup" onclick="window.open('/popup','probe-popup')">popup</button>`)
	}))
	defer page.Close()

	st, err := m.StartSession("about:blank")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Stop(st.ID) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	browserWS, err := fetchCDPBrowserWSContext(ctx, st.DebugPort)
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, browserWS, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadLimit(1 << 20)

	var sendMu sync.Mutex
	var nextID atomic.Int64
	send := func(method, sessionID string, params map[string]any) (int64, error) {
		id := nextID.Add(1)
		msg := map[string]any{"id": id, "method": method, "params": params}
		if sessionID != "" {
			msg["sessionId"] = sessionID
		}
		sendMu.Lock()
		defer sendMu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return id, ws.WriteJSON(msg)
	}
	type paused struct {
		id, session, method, url, resource string
	}
	armed := make(chan struct{}, 1)
	held := make(chan paused, 1)
	errs := make(chan error, 1)
	go func() {
		enableIDs := map[int64]string{}
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				select {
				case errs <- err:
				default:
				}
				return
			}
			var msg struct {
				ID        int64           `json:"id"`
				Method    string          `json:"method"`
				SessionID string          `json:"sessionId"`
				Params    json.RawMessage `json:"params"`
				Error     json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if targetType, ok := enableIDs[msg.ID]; ok {
				delete(enableIDs, msg.ID)
				if len(msg.Error) != 0 {
					if targetType == "worker" {
						workerFetchUnavailable.Store(true)
						continue
					}
					if targetType == "page" {
						errs <- fmt.Errorf("page Fetch.enable refused: %s", msg.Error)
						return
					}
					continue
				}
				if targetType == "page" {
					select {
					case armed <- struct{}{}:
					default:
					}
				}
				continue
			}
			switch msg.Method {
			case "Target.attachedToTarget":
				var p struct {
					SessionID  string `json:"sessionId"`
					TargetInfo struct {
						Type string `json:"type"`
					} `json:"targetInfo"`
				}
				if json.Unmarshal(msg.Params, &p) != nil || p.SessionID == "" {
					continue
				}
				// Related workers and out-of-process frames may need this
				// setting again on their parent target.
				_, _ = send("Target.setAutoAttach", p.SessionID, map[string]any{
					"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
				})
				id, err := send("Fetch.enable", p.SessionID, map[string]any{
					"patterns": []map[string]string{{"urlPattern": "*", "requestStage": "Request"}},
				})
				if err != nil {
					errs <- err
					return
				}
				enableIDs[id] = p.TargetInfo.Type
				_, _ = send("Runtime.runIfWaitingForDebugger", p.SessionID, map[string]any{})
			case "Fetch.requestPaused":
				var p struct {
					RequestID    string `json:"requestId"`
					ResourceType string `json:"resourceType"`
					Request      struct {
						Method string `json:"method"`
						URL    string `json:"url"`
					} `json:"request"`
				}
				if json.Unmarshal(msg.Params, &p) != nil || p.RequestID == "" {
					continue
				}
				event := paused{p.RequestID, msg.SessionID, p.Request.Method, p.Request.URL, p.ResourceType}
				if (event.url == page.URL || event.url == page.URL+"/") && event.method == "GET" && event.resource == "Document" {
					documentSeen.Store(true)
				}
				if event.method == "GET" && event.resource == "Document" {
					switch event.url {
					case page.URL + "/frame":
						at := time.Now()
						framePausedAt.Store(&at)
						framePaused.Store(true)
					case page.URL + "/popup":
						at := time.Now()
						popupPausedAt.Store(&at)
						popupPaused.Store(true)
					}
				}
				if p.Request.Method == "POST" {
					held <- event
					continue
				}
				if _, err := send("Fetch.continueRequest", msg.SessionID, map[string]any{"requestId": p.RequestID}); err != nil {
					errs <- err
					return
				}
			}
		}
	}()
	if _, err := send("Target.setAutoAttach", "", map[string]any{
		"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-armed:
	case err := <-errs:
		t.Fatalf("browser interception setup: %v", err)
	case <-ctx.Done():
		t.Fatal("existing page was not attached and armed")
	}
	if _, err := m.Navigate(st.ID, page.URL); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#post", nil, 100)
		return err == nil && got.Text == "send"
	}) {
		t.Fatal("fixture page did not load")
	}
	if !documentSeen.Load() {
		t.Fatal("top-level GET navigation was not observed by Fetch")
	}
	if _, err := m.Click(st.ID, "#post", nil, nil); err != nil {
		t.Fatal(err)
	}
	var post paused
	select {
	case post = <-held:
	case err := <-errs:
		t.Fatalf("interception stopped: %v", err)
	case <-ctx.Done():
		t.Fatal("click POST was not paused")
	}
	if post.url != page.URL+"/post" || post.resource == "" || posts.Load() != 0 {
		t.Fatalf("POST was not held before the server: method=%q resource=%q hits=%d", post.method, post.resource, posts.Load())
	}
	if _, err := send("Fetch.continueRequest", post.session, map[string]any{"requestId": post.id}); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool { return posts.Load() == 1 }) {
		t.Fatalf("continued POST reached the server %d times, want once", posts.Load())
	}
	if _, err := m.Click(st.ID, "#worker", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, func() bool { return len(held) > 0 || workerPosts.Load() > 0 }) {
		t.Fatal("worker request neither paused nor reached the fixture server")
	}
	select {
	case post = <-held:
		if post.url != page.URL+"/worker-post" || workerPosts.Load() != 0 {
			t.Fatalf("worker POST was not held before the server: url=%q hits=%d", post.url, workerPosts.Load())
		}
		if _, err := send("Fetch.continueRequest", post.session, map[string]any{"requestId": post.id}); err != nil {
			t.Fatal(err)
		}
		if !waitEffectProbe(10*time.Second, func() bool { return workerPosts.Load() == 1 }) {
			t.Fatalf("continued worker POST reached the server %d times, want once", workerPosts.Load())
		}
	default:
		if !workerFetchUnavailable.Load() || workerPosts.Load() != 1 {
			t.Fatalf("worker POST escaped without a known unsupported target: unavailable=%t hits=%d", workerFetchUnavailable.Load(), workerPosts.Load())
		}
		t.Log("dedicated worker target has no Fetch domain; effect guard must refuse worker-capable pages")
	}
	if _, err := m.Click(st.ID, "#frame", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, frameReached.Load) {
		t.Fatal("iframe fixture did not load")
	}
	if frameEscaped.Load() {
		t.Error("iframe first document reached the server before Fetch observed it")
	}
	if _, err := m.Click(st.ID, "#popup", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitEffectProbe(10*time.Second, popupReached.Load) {
		t.Fatal("popup fixture did not load")
	}
	if popupEscaped.Load() {
		t.Error("popup first document reached the server before Fetch observed it")
	}
	iframeDelay, windowDelay := frameDelay.Load(), popupDelay.Load()
	if iframeDelay == nil || windowDelay == nil {
		t.Fatalf("missing first-request timing: iframe=%v popup=%v", iframeDelay, windowDelay)
	}
	t.Logf("first-document Fetch pause to fixture arrival: iframe=%s popup=%s", *iframeDelay, *windowDelay)
}

func waitEffectProbe(limit time.Duration, ready func() bool) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if ready() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return ready()
}
