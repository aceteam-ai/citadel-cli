package meshclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/meshtransfer"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

type fakeGateway struct {
	conn     *serviceborrow.PeerConn
	err      error
	connects []string
}

func (f *fakeGateway) Connect(_ context.Context, ip string) (*serviceborrow.PeerConn, error) {
	f.connects = append(f.connects, ip)
	return f.conn, f.err
}

func resolveTo(ip string) Resolver {
	return func(context.Context, string) (mesh.Peer, error) {
		return mesh.Peer{Hostname: "gpu-a", IP: ip, Online: true}, nil
	}
}

func localReq(path, target, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if target != "" {
		r.Header.Set(TargetHeader, target)
	}
	return r
}

func TestHandlerRefusesMissingOrAddressTargetsBeforeResolving(t *testing.T) {
	var resolved int32
	h := NewHandler(func(context.Context, string) (mesh.Peer, error) {
		atomic.AddInt32(&resolved, 1)
		return mesh.Peer{}, nil
	}, &fakeGateway{})
	for _, target := range []string{"", "100.64.0.2", "10.0.0.1", "127.0.0.1", "::1", "has space", "a/b", strings.Repeat("x", 200)} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, localReq("/v1/chat/completions", target, `{}`))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("target %q: status %d, want 400", target, rec.Code)
		}
	}
	if resolved != 0 {
		t.Errorf("an invalid target reached discovery %d time(s)", resolved)
	}
}

func TestHandlerOnlyForwardsOpenAIChatPaths(t *testing.T) {
	gw := &fakeGateway{}
	h := NewHandler(resolveTo("100.64.0.2"), gw)
	for _, p := range []string{"/v1/embeddings", "/status", "/borrow/embedding", "/v1/models", "/"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, localReq(p, "gpu-a", `{}`))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d", rec.Code)
	}
	if len(gw.connects) != 0 {
		t.Errorf("refused requests connected to a peer: %v", gw.connects)
	}
}

func TestHandlerForwardsVerbatimWithNoCallerHeadersAndStreams(t *testing.T) {
	var gotPath, gotBody string
	var gotHeader http.Header
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotHeader = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, c := range []string{"data: one\n\n", "data: two\n\n", "data: [DONE]\n\n"} {
			_, _ = io.WriteString(w, c)
			fl.Flush()
		}
	}))
	defer peer.Close()
	gw := &fakeGateway{conn: &serviceborrow.PeerConn{HTTP: peer.Client(), BaseURL: peer.URL}}
	h := NewHandler(resolveTo("100.64.0.2"), gw)

	const body = `{"model":"m","stream":true,"messages":[]}`
	req := localReq("/v1/chat/completions", "gpu-a", body)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("Cookie", "a=b")
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != 200 || rec.Body.String() != "data: one\n\ndata: two\n\ndata: [DONE]\n\n" {
		t.Fatalf("stream not relayed: %d %q", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Errorf("content type %q", rec.Header().Get("Content-Type"))
	}
	if gotPath != "/v1/chat/completions" || gotBody != body {
		t.Errorf("peer saw path %q body %q", gotPath, gotBody)
	}
	for _, k := range []string{"Authorization", "X-Forwarded-For", "Cookie", TargetHeader} {
		if gotHeader.Get(k) != "" {
			t.Errorf("caller header %s crossed the mesh: %q", k, gotHeader.Get(k))
		}
	}
	if gotHeader.Get("Accept") != "text/event-stream" || gotHeader.Get("Content-Type") != "application/json" {
		t.Errorf("shaping headers wrong: %v", gotHeader)
	}
	if len(gw.connects) != 1 || gw.connects[0] != "100.64.0.2" {
		t.Errorf("connected to %v", gw.connects)
	}
}

func TestHandlerPassesPeerErrorStatusThrough(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"type":"usage_unavailable"}}`)
	}))
	defer peer.Close()
	h := NewHandler(resolveTo("100.64.0.2"), &fakeGateway{conn: &serviceborrow.PeerConn{HTTP: peer.Client(), BaseURL: peer.URL}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, localReq("/v1/chat/completions", "gpu-a", `{}`))
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "7" || !strings.Contains(rec.Body.String(), "usage_unavailable") {
		t.Fatalf("peer refusal not relayed: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
}

func TestHandlerMapsDiscoveryOutcomes(t *testing.T) {
	cases := map[error]int{
		mesh.ErrTargetNotFound:  http.StatusNotFound,
		mesh.ErrTargetAmbiguous: http.StatusConflict,
		errors.New("boom"):      http.StatusBadGateway,
	}
	for rerr, want := range cases {
		gw := &fakeGateway{}
		h := NewHandler(func(context.Context, string) (mesh.Peer, error) { return mesh.Peer{}, rerr }, gw)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, localReq("/v1/chat/completions", "gpu-a", `{}`))
		if rec.Code != want || len(gw.connects) != 0 {
			t.Errorf("%v: status %d connects %v", rerr, rec.Code, gw.connects)
		}
		if strings.Contains(rec.Body.String(), "boom") {
			t.Errorf("discovery detail leaked: %s", rec.Body)
		}
	}
}

// The real verification gateway, with a dialer that fails the test if anything is
// dialed: a non-mesh address or a foreign/unverified peer must be refused before
// a single byte leaves this node.
func TestHandlerNeverDialsANonMeshOrUnverifiedPeer(t *testing.T) {
	var dials, whois int32
	dial := func(context.Context, string, string) (net.Conn, error) {
		atomic.AddInt32(&dials, 1)
		return nil, errors.New("dial must not happen")
	}
	resolver := func(context.Context, string) (*meshtransfer.PeerIdentity, error) {
		atomic.AddInt32(&whois, 1)
		return &meshtransfer.PeerIdentity{StableID: "n", OwnerID: "o", SameOwner: false}, nil
	}
	gw := serviceborrow.NewMeshGateway(resolver, dial, 8443)

	for name, ip := range map[string]string{
		"lan address":        "192.168.1.20",
		"public address":     "203.0.113.9",
		"loopback":           "127.0.0.1",
		"foreign mesh owner": "100.64.0.7",
	} {
		t.Run(name, func(t *testing.T) {
			h := NewHandler(resolveTo(ip), gw)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, localReq("/v1/chat/completions", "gpu-a", `{}`))
			if rec.Code != http.StatusBadGateway {
				t.Errorf("status %d, want 502", rec.Code)
			}
		})
	}
	if dials != 0 {
		t.Fatalf("the node dialed %d time(s) toward an unverified or non-mesh peer", dials)
	}
}

func shortForwardTimeouts(t *testing.T, header, whole time.Duration) {
	t.Helper()
	ph, fd := peerHeaderTimeout, forwardDeadline
	peerHeaderTimeout, forwardDeadline = header, whole
	t.Cleanup(func() { peerHeaderTimeout, forwardDeadline = ph, fd })
}

// runBounded fails the test instead of hanging when the handler never returns.
func runBounded(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.ServeHTTP(rec, req); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler is still waiting on the peer: its slot would never be released")
	}
	return rec
}

// A peer that accepts the request and never answers releases the call at the
// header timeout, with a clear 504, instead of holding the slot forever.
func TestHandlerGivesUpOnAPeerThatNeverAnswers(t *testing.T) {
	shortForwardTimeouts(t, 100*time.Millisecond, time.Minute)
	release := make(chan struct{})
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer func() { close(release); peer.Close() }()
	h := NewHandler(resolveTo("100.64.0.2"), &fakeGateway{conn: &serviceborrow.PeerConn{HTTP: peer.Client(), BaseURL: peer.URL}})
	rec := runBounded(t, h, localReq("/v1/chat/completions", "gpu-a", `{}`))
	if rec.Code != http.StatusGatewayTimeout || !strings.Contains(rec.Body.String(), "peer_timeout") {
		t.Fatalf("want 504 peer_timeout, got %d %s", rec.Code, rec.Body)
	}
}

// A stream that starts and then stops is cut at the overall forward deadline.
func TestHandlerCutsAStreamThatStalls(t *testing.T) {
	shortForwardTimeouts(t, time.Minute, 150*time.Millisecond)
	release := make(chan struct{})
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer func() { close(release); peer.Close() }()
	h := NewHandler(resolveTo("100.64.0.2"), &fakeGateway{conn: &serviceborrow.PeerConn{HTTP: peer.Client(), BaseURL: peer.URL}})
	rec := runBounded(t, h, localReq("/v1/chat/completions", "gpu-a", `{}`))
	if !strings.Contains(rec.Body.String(), "data: one") {
		t.Errorf("the part of the stream that arrived was lost: %q", rec.Body)
	}
}

// A caller that goes away is not a peer timeout.
func TestHandlerCallerCancelIsNotAPeerTimeout(t *testing.T) {
	shortForwardTimeouts(t, time.Minute, time.Minute)
	release := make(chan struct{})
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer func() { close(release); peer.Close() }()
	h := NewHandler(resolveTo("100.64.0.2"), &fakeGateway{conn: &serviceborrow.PeerConn{HTTP: peer.Client(), BaseURL: peer.URL}})
	ctx, cancel := context.WithCancel(context.Background())
	req := localReq("/v1/chat/completions", "gpu-a", `{}`).WithContext(ctx)
	time.AfterFunc(100*time.Millisecond, cancel)
	rec := runBounded(t, h, req)
	if rec.Code == http.StatusGatewayTimeout {
		t.Errorf("a caller disconnect was reported as a peer timeout")
	}
}

// A listener's slot holds one copy of the body: the stages behind the limit
// handler (the pinned-model check, the forwarder) use the bytes it already read
// under its deadline instead of reading the body again.
func TestBodyIsReadOncePerSlot(t *testing.T) {
	const body = `{"model":"m","messages":[]}`
	var calls int32
	var sawBody string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Whatever is left of r.Body is of no use to later stages: they must get
		// the copy the limit handler made.
		r.Body = io.NopCloser(failingReader{&calls})
		b, err := readBody(w, r)
		if err != nil {
			t.Errorf("readBody: %v", err)
		}
		sawBody = string(b)
	})
	h := newLimitHandler(NewPinnedHandler(next, "gpu-a", "m"), 1, time.Second)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, localReq("/v1/chat/completions", "", body))
	if sawBody != body || atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("body read again (saw %q, %d extra reads)", sawBody, calls)
	}
}

type failingReader struct{ n *int32 }

func (f failingReader) Read([]byte) (int, error) {
	atomic.AddInt32(f.n, 1)
	return 0, errors.New("body read a second time")
}
