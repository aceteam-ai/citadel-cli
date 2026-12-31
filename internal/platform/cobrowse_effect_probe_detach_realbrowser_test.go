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

// Outcomes of a request that was paused by Fetch when the DevTools client
// that paused it went away.
const (
	effectDetachReleased = "released" // the request reached the server
	effectDetachFailed   = "failed"   // the page saw a network error, nothing was sent
	effectDetachStuck    = "stuck"    // neither within the observation window
)

// classifyEffectDetach turns what the fixture server and the page observed
// after the detach into one outcome. A page result that contradicts the
// server count is reported as an error rather than guessed.
func classifyEffectDetach(hits int64, pageResult string) (string, error) {
	switch {
	case hits > 1:
		return "", fmt.Errorf("paused request reached the server %d times after detach, want at most once", hits)
	case hits == 1:
		if pageResult == "err" {
			return "", fmt.Errorf("server received the request but the page saw a network error")
		}
		return effectDetachReleased, nil
	case pageResult == "err":
		return effectDetachFailed, nil
	case pageResult == "ok":
		return "", fmt.Errorf("page saw a response but the server received nothing")
	default:
		return effectDetachStuck, nil
	}
}

// runEffectProbeDetachRealBrowser settles the S1 question the effect guard's
// fail-closed design depends on: what Chrome does with a request paused by
// the Fetch domain when the DevTools connection that paused it closes. It is
// observe only: it never continues or fails the request itself, and the
// session's own CDP connections stay open, so only the pausing client goes
// away.
func runEffectProbeDetachRealBrowser(t *testing.T, m *CobrowseSessionManager) string {
	t.Helper()
	var posts atomic.Int64
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/post" {
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><button id="post" onclick="fetch('/post',{method:'POST',body:'probe'}).then(()=>{document.getElementById('result').textContent='ok'},()=>{document.getElementById('result').textContent='err'})">send</button><p id="result">pending</p>`)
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
	closed := false
	defer func() {
		if !closed {
			_ = ws.Close()
		}
	}()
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
	armed := make(chan struct{}, 1)
	held := make(chan struct{}, 1)
	errs := make(chan error, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		pageEnables := map[int64]bool{}
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				ID        int64           `json:"id"`
				Method    string          `json:"method"`
				SessionID string          `json:"sessionId"`
				Params    json.RawMessage `json:"params"`
				Error     json.RawMessage `json:"error"`
			}
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if pageEnables[msg.ID] {
				delete(pageEnables, msg.ID)
				if len(msg.Error) != 0 {
					select {
					case errs <- fmt.Errorf("page Fetch.enable refused: %s", msg.Error):
					default:
					}
					return
				}
				select {
				case armed <- struct{}{}:
				default:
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
				id, err := send("Fetch.enable", p.SessionID, map[string]any{
					"patterns": []map[string]string{{"urlPattern": "*", "requestStage": "Request"}},
				})
				if err != nil {
					return
				}
				if p.TargetInfo.Type == "page" {
					pageEnables[id] = true
				}
				_, _ = send("Runtime.runIfWaitingForDebugger", p.SessionID, map[string]any{})
			case "Fetch.requestPaused":
				var p struct {
					RequestID string `json:"requestId"`
					Request   struct {
						Method string `json:"method"`
						URL    string `json:"url"`
					} `json:"request"`
				}
				if json.Unmarshal(msg.Params, &p) != nil || p.RequestID == "" {
					continue
				}
				if p.Request.Method == "POST" && p.Request.URL == page.URL+"/post" {
					// Hold it: this client never answers.
					select {
					case held <- struct{}{}:
					default:
					}
					continue
				}
				_, _ = send("Fetch.continueRequest", msg.SessionID, map[string]any{"requestId": p.RequestID})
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
	if _, err := m.Click(st.ID, "#post", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal("click POST was not paused")
	}
	// Give a released-early request a moment to show up before the detach,
	// so the count below is attributable to the detach alone.
	time.Sleep(500 * time.Millisecond)
	if got := posts.Load(); got != 0 {
		t.Fatalf("paused POST reached the server %d times before detach", got)
	}

	detachedAt := time.Now()
	closed = true
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	<-readerDone

	var pageResult string
	waitEffectProbe(10*time.Second, func() bool {
		got, err := m.ExtractBounded(st.ID, "#result", nil, 100)
		if err == nil {
			pageResult = got.Text
		}
		return posts.Load() > 0 || (pageResult != "" && pageResult != "pending")
	})
	// Let a duplicate delivery, if any, arrive before counting.
	time.Sleep(500 * time.Millisecond)
	if got, err := m.ExtractBounded(st.ID, "#result", nil, 100); err == nil {
		pageResult = got.Text
	}
	outcome, err := classifyEffectDetach(posts.Load(), pageResult)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("paused POST after DevTools detach: outcome=%s server_hits=%d page=%q settled_within=%s",
		outcome, posts.Load(), pageResult, time.Since(detachedAt).Round(time.Millisecond))
	return outcome
}
