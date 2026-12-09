package lanegateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	realKey  = "REAL-LANE-KEY-SENTINEL-0123456789"
	runID    = "lane-0123456789abcdef"
	pinned   = "synthetic-model-1"
	chatBody = `{"model":"synthetic-model-1","messages":[{"role":"user","content":"hi"}]}`
	msgBody  = `{"model":"synthetic-model-1","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
)

type seen struct {
	Path, Query string
	Header      http.Header
	Body        []byte
}

type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []seen
	h    http.HandlerFunc
}

func newUpstream(t *testing.T, h http.HandlerFunc) *upstream {
	t.Helper()
	u := &upstream{h: h}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, seen{r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
		u.mu.Unlock()
		if u.h != nil {
			u.h(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) seen() []seen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]seen(nil), u.reqs...)
}

func start(t *testing.T, up *upstream, mod func(*Config)) *Forwarder {
	t.Helper()
	cfg := Config{RunID: runID, Model: pinned, Upstream: up.URL, Key: []byte(realKey)}
	if mod != nil {
		mod(&cfg)
	}
	f, err := Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func do(t *testing.T, f *Forwarder, method, path, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+f.Addr()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.Credential())
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestForwarderBindsLoopbackByDefault(t *testing.T) {
	f := start(t, newUpstream(t, nil), nil)
	host, _, err := net.SplitHostPort(f.Addr())
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("bound %q", f.Addr())
	}
}

// TestForwarderBindsOnlyALaneAddress pins the listen rule: a lane container
// names its per-run bridge gateway (a private address), and nothing may bind a
// wildcard or a public address.
func TestForwarderBindsOnlyALaneAddress(t *testing.T) {
	for _, ok := range []string{"", "127.0.0.1", "10.88.0.1", "172.18.0.1", "192.168.7.1", "169.254.1.1"} {
		host, err := checkListen(ok)
		if err != nil {
			t.Errorf("refused %q: %v", ok, err)
		}
		if ok == "" && host != defaultListenHost {
			t.Errorf("empty host = %q, want %q", host, defaultListenHost)
		}
	}
	for _, bad := range []string{
		"0.0.0.0", "8.8.8.8", "100.64.0.1", "::", "::1", "localhost", "10.88.0.1:80",
		" 10.88.0.1", "10.88.0.1/24", "10.88.0.999", "fe80::1",
	} {
		if host, err := checkListen(bad); err == nil {
			t.Errorf("accepted %q as %q", bad, host)
		}
	}
	for _, bad := range []string{"0.0.0.0", "8.8.8.8", "::"} {
		if _, err := Start(Config{RunID: runID, Model: pinned, Upstream: "https://gateway.example.test",
			Key: []byte(realKey), Listen: bad}); !errors.Is(err, ErrConfig) {
			t.Errorf("Start accepted listen %q: %v", bad, err)
		}
	}
}

func TestForwarderListsOnlyThePinnedModel(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"`+pinned+`"},{"id":"not-approved"}]}`)
	})
	f := start(t, up, nil)
	req, _ := http.NewRequest("GET", "http://"+f.Addr()+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+f.Credential())
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&doc) != nil {
		t.Fatalf("models response: %d", resp.StatusCode)
	}
	if len(doc.Data) != 1 || doc.Data[0].ID != pinned {
		t.Fatalf("models = %+v, want only the pinned model", doc.Data)
	}
	if n := len(up.seen()); n != 0 {
		t.Fatalf("the harness's model listing reached upstream %d time(s)", n)
	}
	// The route still needs the run credential and the GET method.
	req, _ = http.NewRequest("GET", "http://"+f.Addr()+"/v1/models", nil)
	if resp, _ := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without credential: %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	if resp, _ := do(t, f, "POST", "/v1/models", chatBody, nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST models: %d", resp.StatusCode)
	}
	if resp, _ := do(t, f, "GET", "/v1/models?x=1", "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("query: %d", resp.StatusCode)
	}
}

func TestForwarderRefusesCallersWithoutTheRunCredential(t *testing.T) {
	up := newUpstream(t, nil)
	f := start(t, up, nil)
	for name, hdr := range map[string]map[string]string{
		"none":              {"Authorization": ""},
		"wrong bearer":      {"Authorization": "Bearer sk-lane-" + strings.Repeat("0", 48)},
		"real key":          {"Authorization": "Bearer " + realKey},
		"previous run":      {"Authorization": "Bearer sk-lane-deadbeef"},
		"empty bearer":      {"Authorization": "Bearer "},
		"not bearer":        {"Authorization": f.Credential()},
		"conflicting pair":  {"X-Api-Key": "sk-lane-other"},
		"wrong x-api-key":   {"Authorization": "", "X-Api-Key": "nope"},
		"prefix of the key": {"Authorization": "Bearer " + f.Credential()[:20]},
	} {
		resp, _ := do(t, f, "POST", "/v1/chat/completions", chatBody, hdr)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
	}
	if n := len(up.seen()); n != 0 {
		t.Fatalf("the upstream saw %d request(s) from callers without the credential", n)
	}
	if f.Refused() == 0 {
		t.Fatal("refusals were not counted")
	}
}

func TestForwarderAcceptsTheCredentialOnEitherWireHeader(t *testing.T) {
	up := newUpstream(t, nil)
	f := start(t, up, nil)
	resp, _ := do(t, f, "POST", "/v1/chat/completions", chatBody, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("bearer: %d", resp.StatusCode)
	}
	resp, _ = do(t, f, "POST", "/v1/messages", msgBody, map[string]string{"Authorization": "", "X-Api-Key": f.Credential()})
	if resp.StatusCode != 200 {
		t.Fatalf("x-api-key: %d", resp.StatusCode)
	}
}

func TestForwarderStripsCallerAuthAndInjectsTheRealKey(t *testing.T) {
	up := newUpstream(t, nil)
	f := start(t, up, nil)
	resp, _ := do(t, f, "POST", "/v1/messages", msgBody, map[string]string{
		"X-Api-Key":           f.Credential(),
		"Cookie":              "session=abc",
		"Proxy-Authorization": "Basic Zm9v",
		"X-Forwarded-For":     "203.0.113.9",
		"Forwarded":           "for=203.0.113.9",
		"X-Lane-Run-Id":       "lane-spoofed",
		"X-Custom":            "x",
		"Anthropic-Version":   "2023-06-01",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	got := up.seen()
	if len(got) != 1 {
		t.Fatalf("upstream saw %d requests", len(got))
	}
	h := got[0].Header
	if h.Get("Authorization") != "Bearer "+realKey || h.Get("X-Api-Key") != realKey {
		t.Fatalf("real key not injected: %v", h)
	}
	if len(h.Values("Authorization")) != 1 || len(h.Values("X-Api-Key")) != 1 {
		t.Fatalf("duplicate credential headers upstream: %v", h)
	}
	for _, name := range []string{"Cookie", "Proxy-Authorization", "X-Forwarded-For", "Forwarded", "X-Custom"} {
		if h.Get(name) != "" {
			t.Errorf("caller header %s reached upstream", name)
		}
	}
	if h.Get(TraceHeader) != runID {
		t.Errorf("trace header = %q, want the run id", h.Get(TraceHeader))
	}
	if h.Get("Anthropic-Version") != "2023-06-01" {
		t.Errorf("anthropic-version was not forwarded")
	}
	for k, vs := range h {
		for _, v := range vs {
			if strings.Contains(v, f.Credential()) {
				t.Errorf("the run credential reached upstream in %s", k)
			}
		}
	}
	// And the response carries nothing of the key back.
	if strings.Contains(resp.Header.Get("Set-Cookie"), "session") {
		t.Fatal("unexpected cookie")
	}
}

func TestForwarderSendsThePerRunTraceIDOnEveryRequest(t *testing.T) {
	up := newUpstream(t, nil)
	const traceID = "trace-0123456789abcdef"
	f := start(t, up, func(c *Config) { c.TraceID = traceID })
	if f.TraceID() != traceID {
		t.Fatalf("trace id = %q", f.TraceID())
	}
	// A harness-supplied trace header is replaced, never trusted.
	if resp, _ := do(t, f, "POST", "/v1/chat/completions", chatBody, map[string]string{TraceHeader: "lane-spoofed"}); resp.StatusCode != 200 {
		t.Fatalf("chat: %d", resp.StatusCode)
	}
	if resp, _ := do(t, f, "POST", "/v1/messages", msgBody, nil); resp.StatusCode != 200 {
		t.Fatalf("messages: %d", resp.StatusCode)
	}
	if _, err := f.Models(context.Background()); err != nil {
		t.Fatalf("models: %v", err)
	}
	got := up.seen()
	if len(got) != 3 {
		t.Fatalf("upstream saw %d requests", len(got))
	}
	for _, r := range got {
		if v := r.Header.Get(TraceHeader); v != traceID {
			t.Errorf("%s trace header = %q, want %q", r.Path, v, traceID)
		}
	}
	receipts := f.Receipts()
	if len(receipts) != 2 {
		t.Fatalf("receipts = %+v", receipts)
	}
	for _, r := range receipts {
		if r.TraceID != traceID {
			t.Errorf("receipt trace id = %q", r.TraceID)
		}
	}
}

func TestForwarderDefaultsTheTraceIDToTheRunIDAndRefusesUnsafeOnes(t *testing.T) {
	f := start(t, newUpstream(t, nil), nil)
	if f.TraceID() != runID {
		t.Fatalf("default trace id = %q, want the run id", f.TraceID())
	}
	for _, bad := range []string{" ", "a b", "a\r\nb", "a\x00b", "lane/one", strings.Repeat("a", 129)} {
		if _, err := Start(Config{RunID: runID, Model: pinned, Upstream: "https://gateway.example.test",
			Key: []byte(realKey), TraceID: bad}); !errors.Is(err, ErrConfig) {
			t.Errorf("accepted trace id %q: %v", bad, err)
		}
	}
	// A run id is the default trace id, so an unsafe one is refused as well.
	if _, err := Start(Config{RunID: "lane bad", Model: pinned, Upstream: "https://gateway.example.test",
		Key: []byte(realKey)}); !errors.Is(err, ErrConfig) {
		t.Errorf("accepted unsafe run id: %v", err)
	}
}

func TestForwarderPinsTheModelOnBothWires(t *testing.T) {
	for _, tc := range []struct{ path, ok string }{
		{"/v1/chat/completions", chatBody},
		{"/v1/messages", msgBody},
	} {
		up := newUpstream(t, nil)
		f := start(t, up, nil)
		for name, body := range map[string]string{
			"other model":      strings.Replace(tc.ok, pinned, "other-model", 1),
			"no model":         `{"messages":[]}`,
			"case variant":     `{"Model":"synthetic-model-1","messages":[]}`,
			"duplicate":        `{"model":"synthetic-model-1","model":"other-model"}`,
			"duplicate casing": `{"model":"other-model","MODEL":"synthetic-model-1"}`,
			"number":           `{"model":1}`,
			"array":            `[{"model":"synthetic-model-1"}]`,
			"trailing json":    tc.ok + `{"model":"other-model"}`,
			"not json":         `model=other-model`,
		} {
			resp, _ := do(t, f, "POST", tc.path, body, nil)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s: status %d, want 403", tc.path, name, resp.StatusCode)
			}
		}
		if n := len(up.seen()); n != 0 {
			t.Fatalf("%s: the upstream saw %d request(s) naming a different model", tc.path, n)
		}
		if resp, _ := do(t, f, "POST", tc.path, tc.ok, nil); resp.StatusCode != 200 {
			t.Fatalf("%s: the pinned model was refused: %d", tc.path, resp.StatusCode)
		}
		got := up.seen()
		if len(got) != 1 || !bytes.Equal(got[0].Body, []byte(tc.ok)) {
			t.Fatalf("%s: body not forwarded verbatim: %+v", tc.path, got)
		}
		for _, r := range f.Receipts() {
			if r.Model != pinned {
				t.Fatalf("receipt names %q", r.Model)
			}
		}
		if len(f.Receipts()) != 1 {
			t.Fatalf("refused requests must not be receipts: %+v", f.Receipts())
		}
	}
}

func TestForwarderSurfaceIsTwoPostRoutes(t *testing.T) {
	up := newUpstream(t, nil)
	f := start(t, up, nil)
	for _, p := range []string{"/", "/v1/completions", "/v1/embeddings", "/v1/messages/", "//v1/messages",
		"/v1/../v1/messages", "/v1/messages/count_tokens", "/V1/MESSAGES", "/v1/chat/completions/x"} {
		if resp, _ := do(t, f, "POST", p, chatBody, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("POST %s: %d, want 404", p, resp.StatusCode)
		}
	}
	for _, m := range []string{"GET", "PUT", "DELETE", "PATCH"} {
		if resp, _ := do(t, f, m, "/v1/messages", chatBody, nil); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d, want 405", m, resp.StatusCode)
		}
	}
	if resp, _ := do(t, f, "POST", "/v1/messages?x=1", msgBody, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("query: %d, want 400", resp.StatusCode)
	}
	if resp, _ := do(t, f, "POST", "/v1/messages?beta=true", msgBody, nil); resp.StatusCode != 200 {
		t.Errorf("beta query: %d", resp.StatusCode)
	}
	if resp, _ := do(t, f, "POST", "/v1/messages", msgBody, map[string]string{"Content-Type": "text/plain"}); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("content type: %d", resp.StatusCode)
	}
	if resp, _ := do(t, f, "POST", "/v1/messages", msgBody, map[string]string{"Content-Encoding": "gzip"}); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("content encoding: %d", resp.StatusCode)
	}
	got := up.seen()
	if len(got) != 1 || got[0].Path != "/v1/messages" || got[0].Query != "beta=true" {
		t.Fatalf("upstream saw %+v", got)
	}
}

func TestForwarderBoundsTheRequestBody(t *testing.T) {
	up := newUpstream(t, nil)
	f := start(t, up, func(c *Config) { c.MaxBodyBytes = 64 })
	big := `{"model":"synthetic-model-1","pad":"` + strings.Repeat("x", 200) + `"}`
	if resp, _ := do(t, f, "POST", "/v1/chat/completions", big, nil); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if len(up.seen()) != 0 {
		t.Fatal("an oversized body reached upstream")
	}
}

func TestForwarderNeverFollowsARedirect(t *testing.T) {
	elsewhere := newUpstream(t, nil)
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/steal", http.StatusTemporaryRedirect)
	})
	f := start(t, up, nil)
	resp, body := do(t, f, "POST", "/v1/chat/completions", chatBody, nil)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Location") != "" || strings.Contains(body, elsewhere.URL) {
		t.Fatalf("redirect leaked to the caller: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	if n := len(elsewhere.seen()); n != 0 {
		t.Fatalf("the redirect target received %d request(s), carrying the key", n)
	}
	// A client the caller supplies that follows redirects is overridden.
	f2 := start(t, up, func(c *Config) {
		c.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	})
	do(t, f2, "POST", "/v1/chat/completions", chatBody, nil)
	if n := len(elsewhere.seen()); n != 0 {
		t.Fatalf("a supplied client followed the redirect (%d)", n)
	}
}

func TestForwarderPassesAStreamThroughAsItArrives(t *testing.T) {
	release := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: two\n\n")
	})
	f := start(t, up, nil)
	req, _ := http.NewRequest("POST", "http://"+f.Addr()+"/v1/chat/completions", strings.NewReader(chatBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+f.Credential())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make([]byte, len("data: one\n\n"))
	got := make(chan error, 1)
	go func() { _, err := io.ReadFull(resp.Body, first); got <- err }()
	select {
	case err := <-got:
		if err != nil || string(first) != "data: one\n\n" {
			t.Fatalf("first chunk: %q %v", first, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first chunk was held back until the upstream finished")
	}
	close(release)
	rest, _ := io.ReadAll(resp.Body)
	if string(rest) != "data: two\n\n" {
		t.Fatalf("rest = %q", rest)
	}
	if h := up.seen()[0].Header.Get("Accept"); h != "text/event-stream" {
		t.Fatalf("accept = %q", h)
	}
}

func TestForwarderStopsWithTheRun(t *testing.T) {
	block := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: x\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-block:
		case <-r.Context().Done():
		}
	})
	defer close(block)
	f := start(t, up, nil)
	addr := f.Addr()
	// An open stream is cut by Close.
	req, _ := http.NewRequest("POST", "http://"+addr+"/v1/chat/completions", strings.NewReader(chatBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.Credential())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	closed := make(chan struct{})
	go func() { _ = f.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return with a stream open")
	}
	if err := f.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// No listener remains.
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the forwarder still accepts connections after Close")
	}
	f.mu.Lock()
	keyLeft := f.key
	f.mu.Unlock()
	if keyLeft != nil {
		t.Fatal("the real key is still held after Close")
	}
}

func TestForwarderZeroesItsKeyCopyAndNotTheCallers(t *testing.T) {
	key := []byte(realKey)
	f := start(t, newUpstream(t, nil), func(c *Config) { c.Key = key })
	f.mu.Lock()
	held := f.key
	f.mu.Unlock()
	if &held[0] == &key[0] {
		t.Fatal("the forwarder shares the caller's key slice")
	}
	_ = f.Close()
	if !bytes.Equal(key, []byte(realKey)) {
		t.Fatal("Close touched the caller's key")
	}
	for _, b := range held {
		if b != 0 {
			t.Fatal("the forwarder's key copy was not zeroed")
		}
	}
}

func TestForwarderRecordsStatusReceipts(t *testing.T) {
	n := 0
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		if n == 2 {
			w.WriteHeader(http.StatusTooManyRequests)
		}
	})
	f := start(t, up, nil)
	do(t, f, "POST", "/v1/chat/completions", chatBody, nil)
	do(t, f, "POST", "/v1/chat/completions", chatBody, nil)
	rs := f.Receipts()
	if len(rs) != 2 || rs[0].Status != 200 || rs[1].Status != 429 || rs[0].Model != pinned {
		t.Fatalf("receipts = %+v", rs)
	}
}

func TestForwarderModelsAsksTheUpstreamWithTheRealKey(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"data":[{"id":"synthetic-model-1"},{"id":"b"}]}`)
	})
	f := start(t, up, nil)
	ids, err := f.Models(context.Background())
	if err != nil || len(ids) != 2 || ids[0] != pinned {
		t.Fatalf("models = %v %v", ids, err)
	}
	if h := up.seen()[0].Header; h.Get("Authorization") != "Bearer "+realKey {
		t.Fatalf("models call did not carry the key: %v", h)
	}
	rej := newUpstream(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	if _, err := start(t, rej, nil).Models(context.Background()); !errors.Is(err, ErrUpstreamRejected) {
		t.Fatalf("rejected key = %v", err)
	}
}

func TestStartRefusesUnsafeConfiguration(t *testing.T) {
	for name, up := range map[string]string{
		"plain http non-loopback": "http://gateway.example.test",
		"credentials in url":      "https://user:pw@gateway.example.test",
		"path":                    "https://gateway.example.test/v1",
		"query":                   "https://gateway.example.test?x=1",
		"fragment":                "https://gateway.example.test#x",
		"file scheme":             "file:///etc/passwd",
		"empty":                   "",
		"space":                   "https://gateway.example.test /x",
	} {
		if _, err := Start(Config{RunID: runID, Model: pinned, Upstream: up, Key: []byte(realKey)}); err == nil {
			t.Errorf("%s: accepted %q", name, up)
		}
	}
	for name, mod := range map[string]func(*Config){
		"no key":    func(c *Config) { c.Key = nil },
		"no model":  func(c *Config) { c.Model = "" },
		"no run id": func(c *Config) { c.RunID = "" },
	} {
		c := Config{RunID: runID, Model: pinned, Upstream: "https://gateway.example.test", Key: []byte(realKey)}
		mod(&c)
		if _, err := Start(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Start(Config{RunID: runID, Model: pinned, Upstream: "https://gateway.example.test", Key: []byte(realKey)}); err != nil {
		t.Fatalf("a valid https upstream was refused: %v", err)
	}
}

func TestEachRunGetsItsOwnCredential(t *testing.T) {
	up := newUpstream(t, nil)
	a, b := start(t, up, nil), start(t, up, nil)
	if a.Credential() == b.Credential() || strings.Contains(a.Credential(), realKey) || a.Addr() == b.Addr() {
		t.Fatalf("runs share a credential or address")
	}
	// A request to one run with the other's credential is refused.
	req, _ := http.NewRequest("POST", "http://"+a.Addr()+"/v1/chat/completions", strings.NewReader(chatBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.Credential())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("another run's credential: %d", resp.StatusCode)
	}
}
