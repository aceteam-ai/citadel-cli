package computeruse

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const warmingBody = `{"error":{"type":"model_warming"},"status":"model_warming","model":"m1","retry_after":2}`

type fakeGateway struct {
	*httptest.Server
	mu      sync.Mutex
	calls   int
	headers []http.Header
	bodies  []string
	warm    int // first N calls answer model_warming
	reply   func(w http.ResponseWriter, n int)
}

func newFakeGateway(t *testing.T, warm int, reply func(http.ResponseWriter, int)) *fakeGateway {
	g := &fakeGateway{warm: warm, reply: reply}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.calls++
		n := g.calls
		g.headers = append(g.headers, r.Header.Clone())
		g.bodies = append(g.bodies, string(b))
		g.mu.Unlock()
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("gateway got path %q", r.URL.Path)
		}
		if n <= g.warm {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, warmingBody)
			return
		}
		g.reply(w, n)
	}))
	t.Cleanup(g.Close)
	return g
}

func jsonReply(w http.ResponseWriter, _ int) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":5,"total_tokens":16}}`)
}

func newFace(t *testing.T, g *fakeGateway, mut func(*ModelFaceConfig)) (*ModelFace, *httptest.Server) {
	t.Helper()
	cfg := ModelFaceConfig{RunID: "run1", Models: []string{"m1", "m2"}, Upstream: g.URL,
		Wait: func(context.Context, time.Duration) error { return nil }}
	if mut != nil {
		mut(&cfg)
	}
	f, err := NewModelFace(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func post(t *testing.T, srv *httptest.Server, cred, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if cred != "" {
		req.Header.Set("Authorization", "Bearer "+cred)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestModelFaceRequiresStandIn(t *testing.T) {
	g := newFakeGateway(t, 0, jsonReply)
	f, srv := newFace(t, g, nil)
	for _, cred := range []string{"", "wrong", f.Credential() + "x"} {
		if got := post(t, srv, cred, `{"model":"m1"}`, nil).StatusCode; got != http.StatusUnauthorized {
			t.Errorf("cred %q: status %d", cred, got)
		}
	}
	if g.calls != 0 || f.Refused() != 3 {
		t.Errorf("gateway calls %d refused %d", g.calls, f.Refused())
	}
}

func TestModelFaceRefusesModelOutsideSet(t *testing.T) {
	g := newFakeGateway(t, 0, jsonReply)
	f, srv := newFace(t, g, nil)
	for _, body := range []string{`{"model":"other"}`, `{"x":1}`, `{"model":"m1","model":"m1"}`, `{"model":"M1"}`} {
		if got := post(t, srv, f.Credential(), body, nil).StatusCode; got != http.StatusForbidden {
			t.Errorf("%s: status %d", body, got)
		}
	}
	if g.calls != 0 {
		t.Errorf("a refused model reached the gateway %d times", g.calls)
	}
	if got := post(t, srv, f.Credential(), `{"model":"m2"}`, nil).StatusCode; got != http.StatusOK {
		t.Errorf("allowed model: %d", got)
	}
}

func TestModelFaceRoutesAndFreshRequest(t *testing.T) {
	g := newFakeGateway(t, 0, jsonReply)
	f, srv := newFace(t, g, nil)
	for _, p := range []string{"/v1/messages", "/v1/embeddings", "/"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+p, strings.NewReader(`{"model":"m1"}`))
		req.Header.Set("Authorization", "Bearer "+f.Credential())
		req.Header.Set("Content-Type", "application/json")
		resp, _ := http.DefaultClient.Do(req)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
		resp.Body.Close()
	}
	post(t, srv, f.Credential(), `{"model":"m1"}`, map[string]string{
		"Cookie": "s=1", "X-Forwarded-For": "1.2.3.4", "X-Api-Key-Other": "k", "Proxy-Authorization": "p"})
	h := g.headers[0]
	for _, k := range []string{"Authorization", "Cookie", "X-Forwarded-For", "Proxy-Authorization", "X-Api-Key-Other"} {
		if h.Get(k) != "" {
			t.Errorf("caller header %s crossed: %q", k, h.Get(k))
		}
	}
	// models listing comes from the run's set, not the gateway
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+f.Credential())
	resp, _ := http.DefaultClient.Do(req)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"m1"`) || !strings.Contains(string(b), `"m2"`) || g.calls != 1 {
		t.Errorf("models %s calls %d", b, g.calls)
	}
}

func TestModelFaceReceiptCarriesUsage(t *testing.T) {
	g := newFakeGateway(t, 0, jsonReply)
	f, srv := newFace(t, g, nil)
	post(t, srv, f.Credential(), `{"model":"m1"}`, nil)
	r := receipts(f)
	if len(r) != 1 || !r[0].UsageKnown || r[0].PromptTokens != 11 || r[0].CompletionTokens != 5 ||
		r[0].TotalTokens != 16 || r[0].Model != "m1" || r[0].Status != 200 || r[0].Attempts != 1 {
		t.Fatalf("receipts %+v", r)
	}
}

func TestModelFaceStreamsAndReadsUsage(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"
	g := newFakeGateway(t, 0, func(w http.ResponseWriter, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	})
	f, srv := newFace(t, g, nil)
	resp := post(t, srv, f.Credential(), `{"model":"m1","stream":true}`, map[string]string{"Accept": "text/event-stream"})
	b, _ := io.ReadAll(resp.Body)
	if string(b) != sse {
		t.Errorf("stream altered: %q", b)
	}
	r := receipts(f)
	if len(r) != 1 || !r[0].Streamed || !r[0].UsageKnown || r[0].TotalTokens != 10 {
		t.Fatalf("receipts %+v", r)
	}
}

func TestModelFaceAbsorbsWarmingUpToBound(t *testing.T) {
	var waits atomic.Int32
	wait := func(_ context.Context, d time.Duration) error {
		if d != 2*time.Second {
			t.Errorf("wait %v, want Retry-After", d)
		}
		waits.Add(1)
		return nil
	}
	// two warming replies, then success: the caller never sees the 503
	g := newFakeGateway(t, 2, jsonReply)
	f, srv := newFace(t, g, func(c *ModelFaceConfig) { c.Wait = wait; c.WarmingRetries = 3 })
	if got := post(t, srv, f.Credential(), `{"model":"m1"}`, nil).StatusCode; got != http.StatusOK {
		t.Fatalf("status %d", got)
	}
	if r := receipts(f); len(r) != 1 || r[0].Attempts != 3 || waits.Load() != 2 {
		t.Errorf("receipts %+v waits %d", r, waits.Load())
	}

	// always warming: bound is 2 retries, so 3 sends, then the 503 passes through
	waits.Store(0)
	g2 := newFakeGateway(t, 1000, jsonReply)
	f2, srv2 := newFace(t, g2, func(c *ModelFaceConfig) { c.Wait = wait; c.WarmingRetries = 2 })
	resp := post(t, srv2, f2.Credential(), `{"model":"m1"}`, nil)
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "2" || string(b) != warmingBody {
		t.Errorf("status %d body %s", resp.StatusCode, b)
	}
	if g2.calls != 3 || waits.Load() != 2 {
		t.Errorf("gateway calls %d waits %d", g2.calls, waits.Load())
	}
	if r := receipts(f2); len(r) != 1 || r[0].Status != 503 || r[0].Attempts != 3 || r[0].UsageKnown {
		t.Errorf("receipts %+v", r)
	}
}

func TestModelFaceOtherUnavailableIsNotRetried(t *testing.T) {
	g := newFakeGateway(t, 0, func(w http.ResponseWriter, _ int) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"type":"insufficient_vram"}}`)
	})
	f, srv := newFace(t, g, nil)
	if got := post(t, srv, f.Credential(), `{"model":"m1"}`, nil).StatusCode; got != 503 || g.calls != 1 {
		t.Errorf("status %d calls %d", got, g.calls)
	}
}

func TestModelFaceRedirectNotFollowed(t *testing.T) {
	var hit atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer other.Close()
	g := newFakeGateway(t, 0, func(w http.ResponseWriter, _ int) {
		http.Redirect(w, &http.Request{}, other.URL, http.StatusTemporaryRedirect)
	})
	f, srv := newFace(t, g, nil)
	if got := post(t, srv, f.Credential(), `{"model":"m1"}`, nil).StatusCode; got != http.StatusBadGateway || hit.Load() {
		t.Errorf("status %d followed %v", got, hit.Load())
	}
}

func TestModelFaceRefusesNonLoopbackUpstream(t *testing.T) {
	for _, up := range []string{
		"http://10.0.0.5:8080", "http://192.168.1.2", "http://example.com", "http://localhost:8080",
		"https://127.0.0.1:8080", "http://0.0.0.0:8080", "http://127.0.0.1:8080/v1", "http://user@127.0.0.1:1",
		"http://127.0.0.1:8080?x=1", "", "127.0.0.1:8080",
	} {
		if _, err := NewModelFace(ModelFaceConfig{RunID: "r", Models: []string{"m"}, Upstream: up}); err == nil {
			t.Errorf("upstream %q accepted", up)
		}
	}
	for _, up := range []string{"http://127.0.0.1:8080", "http://[::1]:8080"} {
		if _, err := NewModelFace(ModelFaceConfig{RunID: "r", Models: []string{"m"}, Upstream: up}); err != nil {
			t.Errorf("upstream %q refused: %v", up, err)
		}
	}
	if _, err := NewModelFace(ModelFaceConfig{RunID: "r", Upstream: "http://127.0.0.1:1"}); err == nil {
		t.Error("empty model set accepted")
	}
}

// receipts waits briefly for the handler to record: the receipt is written as
// the handler returns, which can be just after the client sees the body end.
func receipts(f *ModelFace) []ModelReceipt {
	for i := 0; i < 200; i++ {
		if r := f.Receipts(); len(r) > 0 {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}
