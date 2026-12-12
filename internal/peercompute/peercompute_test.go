package peercompute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/meshtransfer"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

const (
	testModel = "embed-model"
	testDim   = 4
)

// fakePeer is one peer node: its verified identity (as the coordination server
// would report it) and its gateway.
type fakePeer struct {
	ip   string
	id   *meshtransfer.PeerIdentity
	down bool // Connect fails as if the node were unreachable

	srv *httptest.Server

	// Behaviour of the peer gateway.
	mu         sync.Mutex
	busyLeft   int    // answer this many work requests with busyStatus first
	busyStatus int    // 429 by default
	retryAfter string // Retry-After on busy answers
	status     int    // non-busy status override (0 = 200)
	errBody    string // body for a non-2xx answer
	queueDepth string // HeaderQueueDepth on 2xx answers
	advDim     int    // advertised dim (0 = testDim)
	respDim    int    // vector length in answers (0 = testDim)
	chatModel  string
	hold       chan struct{} // when set, work requests wait on it

	work       atomic.Int64 // work requests received (POST)
	inFlight   atomic.Int64
	maxInFight atomic.Int64
	priorities []string
	jobIDs     []string
	bodies     []string
}

func sameOwner(name string) *meshtransfer.PeerIdentity {
	return &meshtransfer.PeerIdentity{NodeName: name, LoginName: "owner", StableID: "stable-" + name, OwnerID: "owner-1", SameOwner: true}
}

func newFakePeer(t *testing.T, ip string, id *meshtransfer.PeerIdentity) *fakePeer {
	t.Helper()
	p := &fakePeer{ip: ip, id: id, busyStatus: http.StatusTooManyRequests}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakePeer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == serviceborrow.IdentityPath("embedding") {
		dim := p.advDim
		if dim == 0 {
			dim = testDim
		}
		_ = json.NewEncoder(w).Encode(serviceborrow.Advertisement{
			Identity:  serviceborrow.ServiceIdentity{Kind: "embedding", Model: testModel},
			Capacity:  serviceborrow.Capacity{Device: "cuda"},
			Ready:     true,
			Embedding: &serviceborrow.EmbeddingSpec{Dtype: "F32", Dim: dim},
		})
		return
	}
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	n := p.inFlight.Add(1)
	defer p.inFlight.Add(-1)
	for {
		m := p.maxInFight.Load()
		if n <= m || p.maxInFight.CompareAndSwap(m, n) {
			break
		}
	}
	p.work.Add(1)
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	p.priorities = append(p.priorities, r.Header.Get(serviceborrow.HeaderPriority))
	p.jobIDs = append(p.jobIDs, r.Header.Get(serviceborrow.HeaderJobID))
	p.bodies = append(p.bodies, string(body))
	busy := p.busyLeft > 0
	if busy {
		p.busyLeft--
	}
	hold := p.hold
	p.mu.Unlock()
	if hold != nil {
		<-hold
	}
	w.Header().Set("Content-Type", "application/json")
	if busy {
		if p.retryAfter != "" {
			w.Header().Set("Retry-After", p.retryAfter)
		}
		w.WriteHeader(p.busyStatus)
		_, _ = io.WriteString(w, p.errBody)
		return
	}
	if p.status != 0 && p.status != http.StatusOK {
		w.WriteHeader(p.status)
		_, _ = io.WriteString(w, p.errBody)
		return
	}
	if p.queueDepth != "" {
		w.Header().Set(serviceborrow.HeaderQueueDepth, p.queueDepth)
	}
	switch r.URL.Path {
	case "/borrow/embedding/v1/embeddings":
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.Unmarshal(body, &req)
		dim := p.respDim
		if dim == 0 {
			dim = testDim
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			v := make([]float32, dim)
			v[0] = float32(len(req.Input[i]))
			// Answer out of order to prove the caller reorders by index.
			data[len(req.Input)-1-i] = item{Index: i, Embedding: v}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": testModel, "data": data})
	case mesh.ChatEndpointPath:
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   req.Model,
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": `{"ok":true}`}}},
		})
	default:
		http.NotFound(w, r)
	}
}

// fakeGateway verifies peers with the REAL meshtransfer.Verify rule (same
// owner, stable and owner id present) before handing out a connection, like
// the production serviceborrow MeshGateway.
type fakeGateway struct {
	mu       sync.Mutex
	peers    map[string]*fakePeer
	connects int
}

func newFakeGateway(peers ...*fakePeer) *fakeGateway {
	g := &fakeGateway{peers: map[string]*fakePeer{}}
	for _, p := range peers {
		g.peers[p.ip] = p
	}
	return g
}

func (g *fakeGateway) Connect(ctx context.Context, ip string) (*serviceborrow.PeerConn, error) {
	g.mu.Lock()
	g.connects++
	p := g.peers[ip]
	g.mu.Unlock()
	resolver := func(context.Context, string) (*meshtransfer.PeerIdentity, error) {
		if p == nil || p.id == nil {
			return nil, errors.New("no such peer")
		}
		return p.id, nil
	}
	vp, err := meshtransfer.Verify(ctx, resolver, ip, meshtransfer.Expected{})
	if err != nil {
		return nil, err
	}
	if p.down {
		return nil, errors.New("connection refused")
	}
	return &serviceborrow.PeerConn{
		HTTP: p.srv.Client(), BaseURL: p.srv.URL, MeshIP: ip,
		StableID: vp.Identity.StableID, OwnerID: vp.Identity.OwnerID, NodeName: vp.Identity.NodeName,
	}, nil
}

func (g *fakeGateway) connectCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.connects
}

// sleepRecorder replaces the back-off sleep so tests never wait.
type sleepRecorder struct {
	mu     sync.Mutex
	sleeps []time.Duration
}

func (s *sleepRecorder) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.sleeps = append(s.sleeps, d)
	s.mu.Unlock()
	return ctx.Err()
}

func (s *sleepRecorder) all() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.sleeps...)
}

type harness struct {
	c     *Caller
	gw    *fakeGateway
	sleep *sleepRecorder
	logs  *strings.Builder
}

func newHarness(t *testing.T, mut func(*Options), peers ...*fakePeer) *harness {
	t.Helper()
	gw := newFakeGateway(peers...)
	sr := &sleepRecorder{}
	var logMu sync.Mutex
	logs := &strings.Builder{}
	o := Options{
		Gateway: gw,
		Peers: func(context.Context) ([]string, error) {
			var ips []string
			for _, p := range peers {
				ips = append(ips, p.ip)
			}
			return ips, nil
		},
		ChatModels: func(context.Context) ([]mesh.ServedModel, error) {
			var ms []mesh.ServedModel
			for _, p := range peers {
				if p.chatModel != "" {
					ms = append(ms, mesh.ServedModel{Model: p.chatModel, IP: p.ip, Hostname: "h-" + p.ip})
				}
			}
			return ms, nil
		},
		EmbedModel:  testModel,
		EmbedDtype:  "float32",
		EmbedDim:    testDim,
		BaseBackoff: time.Second,
		MaxBackoff:  20 * time.Second,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			defer logMu.Unlock()
			fmt.Fprintf(logs, format+"\n", args...)
		},
		sleep:  sr.sleep,
		jitter: func() float64 { return 0.5 },
	}
	if mut != nil {
		mut(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &harness{c: c, gw: gw, sleep: sr, logs: logs}
}

func TestEmbed_SameOwnerPeer(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	h := newHarness(t, nil, p)
	vecs, model, dim, err := h.c.Embed(context.Background(), []string{"a", "bb", "ccc"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if model != testModel || dim != testDim || len(vecs) != 3 {
		t.Fatalf("got model=%q dim=%d n=%d", model, dim, len(vecs))
	}
	for i, v := range vecs {
		if len(v) != testDim || int(v[0]) != i+1 {
			t.Fatalf("vector %d = %v, want input order restored", i, v)
		}
	}
	if p.priorities[0] != serviceborrow.PriorityBatch {
		t.Fatalf("priority header = %q, want batch", p.priorities[0])
	}
	if !serviceborrow.ValidJobID(p.jobIDs[0]) {
		t.Fatalf("job id %q not valid", p.jobIDs[0])
	}
	m := h.c.Metrics()
	if m.Successes != 1 || m.Attempts != 1 || m.BytesSent == 0 || m.BytesReceived == 0 {
		t.Fatalf("metrics = %+v", m)
	}
}

func TestEmbed_SplitsLargeInputs(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	h := newHarness(t, func(o *Options) { o.MaxEmbedBatch = 2 }, p)
	texts := []string{"a", "bb", "ccc", "dddd", "eeeee"}
	vecs, _, _, err := h.c.Embed(context.Background(), texts)
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if p.work.Load() != 3 || len(vecs) != 5 {
		t.Fatalf("requests=%d vectors=%d, want 3 and 5", p.work.Load(), len(vecs))
	}
	for i, v := range vecs {
		if int(v[0]) != i+1 {
			t.Fatalf("vector %d out of order", i)
		}
	}
	// Each request has its own job id (the serving ledger dedupes on it).
	seen := map[string]bool{}
	for _, id := range p.jobIDs {
		if seen[id] {
			t.Fatalf("job id %q reused", id)
		}
		seen[id] = true
	}
}

func TestChat_SameOwnerPeerWithSchema(t *testing.T) {
	p := newFakePeer(t, "100.64.0.3", sameOwner("gpu"))
	p.chatModel = "chat-model"
	h := newHarness(t, func(o *Options) { o.ChatModel = "CHAT-MODEL" }, p)
	schema := json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`)
	out, model, err := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: "hi"}}, schema)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if out != `{"ok":true}` || model != "chat-model" {
		t.Fatalf("got %q from %q", out, model)
	}
	var sent struct {
		Model          string `json:"model"`
		Stream         bool   `json:"stream"`
		ResponseFormat struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Schema json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err := json.Unmarshal([]byte(p.bodies[0]), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Model != "chat-model" || sent.Stream || sent.ResponseFormat.Type != "json_schema" || len(sent.ResponseFormat.JSONSchema.Schema) == 0 {
		t.Fatalf("request = %+v", sent)
	}
	if p.priorities[0] != serviceborrow.PriorityBatch {
		t.Fatalf("priority header = %q, want batch", p.priorities[0])
	}
}

func TestForeignAndSharedOrgPeersRefused(t *testing.T) {
	foreign := newFakePeer(t, "100.64.0.4", &meshtransfer.PeerIdentity{NodeName: "foreign", StableID: "s1", OwnerID: "owner-2", SameOwner: false})
	sharedOrg := newFakePeer(t, "100.64.0.5", &meshtransfer.PeerIdentity{NodeName: "shared", LoginName: "teammate", StableID: "s2", OwnerID: "owner-3", SameOwner: false})
	unverified := newFakePeer(t, "100.64.0.6", &meshtransfer.PeerIdentity{NodeName: "noid", OwnerID: "owner-1", SameOwner: true})
	for _, p := range []*fakePeer{foreign, sharedOrg, unverified} {
		p.chatModel = "chat-model"
	}
	h := newHarness(t, nil, foreign, sharedOrg, unverified)

	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("Embed err = %v, want ErrNoPeer", err)
	}
	if _, _, err := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: "x"}}, nil); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("Chat err = %v, want ErrNoPeer", err)
	}
	for _, p := range []*fakePeer{foreign, sharedOrg, unverified} {
		if p.work.Load() != 0 {
			t.Fatalf("refused peer %s received a request", p.ip)
		}
	}
	// Each refused peer is contacted once; the second call skips it for the
	// cool-down instead of re-verifying it.
	if m := h.c.Metrics(); m.PeersRefused != 3 || m.NoPeer != 2 {
		t.Fatalf("metrics = %+v", m)
	}
	if got := h.gw.connectCount(); got != 3 {
		t.Fatalf("connects = %d, want 3 (refused peers cooled down)", got)
	}
}

// A connection that claims no verified identity is refused even when a
// gateway implementation hands one out.
type laxGateway struct{ p *fakePeer }

func (g laxGateway) Connect(context.Context, string) (*serviceborrow.PeerConn, error) {
	return &serviceborrow.PeerConn{HTTP: g.p.srv.Client(), BaseURL: g.p.srv.URL, MeshIP: g.p.ip}, nil
}

func TestConnectionWithoutVerifiedIdentityRefused(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	h := newHarness(t, func(o *Options) { o.Gateway = laxGateway{p} }, p)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("err = %v, want ErrNoPeer", err)
	}
	if p.work.Load() != 0 {
		t.Fatal("unverified connection was used")
	}
}

func TestNoEligiblePeer_NoOtherPath(t *testing.T) {
	h := newHarness(t, nil) // no peers at all
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("Embed err = %v, want ErrNoPeer", err)
	}
	if _, _, err := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: "x"}}, nil); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("Chat err = %v, want ErrNoPeer", err)
	}
	if h.gw.connectCount() != 0 || len(h.sleep.all()) != 0 {
		t.Fatalf("connects=%d sleeps=%d, want none", h.gw.connectCount(), len(h.sleep.all()))
	}

	// A peer whose model does not match is not a candidate either.
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.chatModel = "other-model"
	h = newHarness(t, func(o *Options) { o.ChatModel = "chat-model" }, p)
	if _, _, err := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: "x"}}, nil); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("Chat err = %v, want ErrNoPeer", err)
	}
	if h.gw.connectCount() != 0 {
		t.Fatal("a non-matching peer was contacted")
	}

	// Discovery failures are ErrNoPeer too, never a fallback.
	h = newHarness(t, func(o *Options) {
		o.Peers = func(context.Context) ([]string, error) { return nil, errors.New("mesh down") }
	})
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("Embed err = %v, want ErrNoPeer", err)
	}
}

func TestEmbed_VectorSpaceMismatchRefused(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.advDim = 8
	h := newHarness(t, nil, p)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("advertised dim 8: err = %v, want ErrNoPeer", err)
	}
	if p.work.Load() != 0 {
		t.Fatal("mismatched peer received work")
	}

	q := newFakePeer(t, "100.64.0.3", sameOwner("gpu"))
	q.respDim = 3 // advertises 4, answers 3
	h = newHarness(t, nil, q)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrBadResponse) {
		t.Fatalf("answered dim 3: err = %v, want ErrBadResponse", err)
	}

	h = newHarness(t, func(o *Options) { o.EmbedDim = 0 }, p)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("Embed with no configured vector space must fail")
	}
}

func TestBusyPeer_BacksOffThenSucceeds(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.busyLeft = 3
	p.retryAfter = "2"
	h := newHarness(t, nil, p)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	sleeps := h.sleep.all()
	if len(sleeps) != 3 {
		t.Fatalf("sleeps = %v, want 3 back-offs", sleeps)
	}
	for i, d := range sleeps {
		if d < 2*time.Second || d > 20*time.Second {
			t.Fatalf("sleep %d = %s, want within [Retry-After, MaxBackoff]", i, d)
		}
	}
	if m := h.c.Metrics(); m.Busy != 3 || m.Attempts != 4 || m.Successes != 1 {
		t.Fatalf("metrics = %+v", m)
	}

	// 503 is a busy signal too.
	q := newFakePeer(t, "100.64.0.3", sameOwner("gpu"))
	q.busyLeft, q.busyStatus = 1, http.StatusServiceUnavailable
	h = newHarness(t, nil, q)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed after 503: %v", err)
	}
	if len(h.sleep.all()) != 1 {
		t.Fatalf("503 should back off once, sleeps = %v", h.sleep.all())
	}
}

func TestBackoff_JitterAndCaps(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.BaseBackoff = 100 * time.Millisecond
		o.MaxBackoff = 5 * time.Second
	})
	for attempt := 1; attempt <= 40; attempt++ {
		for _, j := range []float64{0, 0.5, 0.999} {
			h.c.o.jitter = func() float64 { return j }
			d := h.c.backoff(attempt, 0)
			if d <= 0 || d > 5*time.Second {
				t.Fatalf("attempt %d jitter %v: %s outside (0, MaxBackoff]", attempt, j, d)
			}
		}
	}
	h.c.o.jitter = func() float64 { return 0 }
	lo := h.c.backoff(4, 0)
	h.c.o.jitter = func() float64 { return 0.999 }
	hi := h.c.backoff(4, 0)
	if lo >= hi {
		t.Fatalf("jitter has no spread: %s vs %s", lo, hi)
	}
	if lo < 400*time.Millisecond || hi > 800*time.Millisecond {
		t.Fatalf("attempt 4 range [%s, %s], want within [400ms, 800ms]", lo, hi)
	}
	// Retry-After is a floor, but never above the cap.
	h.c.o.jitter = func() float64 { return 0 }
	if d := h.c.backoff(1, 3*time.Second); d < 3*time.Second {
		t.Fatalf("Retry-After floor ignored: %s", d)
	}
	if d := h.c.backoff(1, time.Hour); d != 5*time.Second {
		t.Fatalf("Retry-After of an hour gives %s, want the 5s cap", d)
	}
}

func TestBusyPeer_FailsOverToIdlePeer(t *testing.T) {
	busy := newFakePeer(t, "100.64.0.2", sameOwner("gpu-a"))
	busy.busyLeft = 1 << 30
	busy.chatModel = "chat-model"
	idle := newFakePeer(t, "100.64.0.3", sameOwner("gpu-b"))
	idle.chatModel = "chat-model"
	h := newHarness(t, nil, busy, idle)

	// The busy peer sorts first; the caller moves to the idle one at once.
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed should fail over to the idle peer: %v", err)
	}
	if busy.work.Load() != 1 || idle.work.Load() != 1 {
		t.Fatalf("requests: busy=%d idle=%d, want 1 and 1", busy.work.Load(), idle.work.Load())
	}
	if sleeps := h.sleep.all(); len(sleeps) != 0 {
		t.Fatalf("fail-over slept: %v", sleeps)
	}

	// The busy peer is remembered as recently busy (not failed), so the next
	// calls keep using the idle peer.
	if _, _, _, err := h.c.Embed(context.Background(), []string{"y"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if _, _, err := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: "x"}}, nil); err != nil {
		t.Fatalf("Chat should fail over to the idle peer: %v", err)
	}
	if busy.work.Load() != 1 || idle.work.Load() != 3 {
		t.Fatalf("requests: busy=%d idle=%d, want 1 and 3", busy.work.Load(), idle.work.Load())
	}
	if m := h.c.Metrics(); m.Busy != 1 || m.PeerFailures != 0 || m.NoPeer != 0 || m.Successes != 3 {
		t.Fatalf("metrics = %+v", m)
	}
}

// When every eligible peer answers busy the caller backs off instead of
// returning ErrNoPeer, and it keeps using the recently busy peer.
func TestAllPeersBusy_BacksOffNotNoPeer(t *testing.T) {
	a := newFakePeer(t, "100.64.0.2", sameOwner("gpu-a"))
	a.busyLeft = 1 << 30
	b := newFakePeer(t, "100.64.0.3", sameOwner("gpu-b"))
	b.busyLeft = 1 << 30
	h := newHarness(t, func(o *Options) { o.MaxAttempts = 3 }, a, b)

	_, _, _, err := h.c.Embed(context.Background(), []string{"x"})
	if !errors.Is(err, ErrBusy) || errors.Is(err, ErrNoPeer) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if a.work.Load() == 0 || b.work.Load() == 0 {
		t.Fatalf("both busy peers should be tried: a=%d b=%d", a.work.Load(), b.work.Load())
	}
	if len(h.sleep.all()) == 0 {
		t.Fatal("every peer busy should back off")
	}
	if m := h.c.Metrics(); m.NoPeer != 0 {
		t.Fatalf("metrics = %+v, want no NoPeer count", m)
	}
}

// A chat peer that is cooling down after a failed connection must not count
// as an idle alternative: when the only usable chat peer is busy the caller
// has to back off instead of hammering it.
func TestChatBusyPeer_BacksOffWhenOtherPeerCooling(t *testing.T) {
	busy := newFakePeer(t, "100.64.0.2", sameOwner("gpu-a"))
	busy.busyLeft = 1 << 30
	busy.chatModel = "chat-model"
	cooled := newFakePeer(t, "100.64.0.3", sameOwner("gpu-b"))
	cooled.chatModel = "chat-model"
	h := newHarness(t, func(o *Options) { o.MaxAttempts = 3 }, busy, cooled)
	// The other eligible chat peer is cooling down after a failed connection.
	h.c.coolDown(cooled.ip, cacheChat)

	_, _, err := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: "x"}}, nil)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if busy.work.Load() != 3 {
		t.Fatalf("busy peer requests = %d, want 3", busy.work.Load())
	}
	if len(h.sleep.all()) == 0 {
		t.Fatal("a busy chat peer with only a cooling-down alternative must back off")
	}
	if cooled.work.Load() != 0 {
		t.Fatalf("cooling-down peer got %d requests, want 0", cooled.work.Load())
	}
}

func TestBusyPeer_AttemptCap(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.busyLeft = 1 << 30
	h := newHarness(t, func(o *Options) { o.MaxAttempts = 3 }, p)
	_, _, _, err := h.c.Embed(context.Background(), []string{"x"})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if p.work.Load() != 3 || len(h.sleep.all()) != 2 {
		t.Fatalf("requests=%d sleeps=%d, want 3 and 2", p.work.Load(), len(h.sleep.all()))
	}
}

func TestDeadline_TypedTimeout(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.busyLeft = 1 << 30
	p.retryAfter = "5"
	h := newHarness(t, func(o *Options) { o.sleep = sleepCtx }, p)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, _, err := h.c.Embed(ctx, []string{"x"})
	var te *TimeoutError
	if !errors.As(err, &te) || !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want *TimeoutError matching ErrTimeout and DeadlineExceeded", err)
	}
	if te.LastStatus != http.StatusTooManyRequests {
		t.Fatalf("last status = %d", te.LastStatus)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("a back-off longer than the deadline must return at once, not sleep")
	}
	if h.c.Metrics().Timeouts != 1 {
		t.Fatalf("metrics = %+v", h.c.Metrics())
	}
}

func TestCancel_DuringBackoff(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.busyLeft = 1 << 30
	h := newHarness(t, func(o *Options) { o.sleep = sleepCtx; o.BaseBackoff = 10 * time.Second }, p)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	start := time.Now()
	_, _, _, err := h.c.Embed(ctx, []string{"x"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want context.Canceled (not a timeout)", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("cancellation did not interrupt the back-off")
	}
	if h.c.Metrics().Canceled != 1 {
		t.Fatalf("metrics = %+v", h.c.Metrics())
	}
}

func TestInFlightCapAndCancelWhileWaiting(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.hold = make(chan struct{})
	h := newHarness(t, nil, p) // MaxInFlight defaults to 1

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, err := h.c.Embed(context.Background(), []string{"x"})
			errs <- err
		}()
	}
	// Wait until one call is at the peer, then a cancelled call must give up
	// while queued for a slot.
	deadline := time.Now().Add(5 * time.Second)
	for p.work.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := h.c.Embed(ctx, []string{"x"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued cancelled call err = %v", err)
	}
	close(p.hold)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Embed: %v", err)
		}
	}
	if got := p.maxInFight.Load(); got != 1 {
		t.Fatalf("peer saw %d concurrent calls, want 1 (MaxInFlight)", got)
	}
}

func TestPeerDown_FailsOverAndIsolates(t *testing.T) {
	bad := newFakePeer(t, "100.64.0.2", sameOwner("gpu-a"))
	bad.status = http.StatusBadGateway
	good := newFakePeer(t, "100.64.0.3", sameOwner("gpu-b"))
	h := newHarness(t, nil, bad, good)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed should fail over to the healthy peer: %v", err)
	}
	if len(h.sleep.all()) != 0 {
		t.Fatalf("fail-over slept: %v", h.sleep.all())
	}
	// The failed peer is cooling down: the next call does not touch it.
	before := bad.work.Load()
	if _, _, _, err := h.c.Embed(context.Background(), []string{"y"}); err != nil {
		t.Fatal(err)
	}
	if bad.work.Load() != before {
		t.Fatal("a cooling-down peer was used again")
	}
	if m := h.c.Metrics(); m.PeerFailures != 1 || m.Successes != 2 {
		t.Fatalf("metrics = %+v", m)
	}

	// A single peer that is unreachable gives ErrNoPeer at once.
	down := newFakePeer(t, "100.64.0.4", sameOwner("gpu-c"))
	down.down = true
	h = newHarness(t, nil, down)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrNoPeer) {
		t.Fatalf("err = %v, want ErrNoPeer", err)
	}

	// A peer that dies after selection: transport error, cool down, ErrNoPeer
	// with no back-off sleep.
	dies := newFakePeer(t, "100.64.0.5", sameOwner("gpu-d"))
	h = newHarness(t, nil, dies)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatal(err)
	}
	dies.srv.Close()
	start := time.Now()
	_, _, _, err := h.c.Embed(context.Background(), []string{"x"})
	if !errors.Is(err, ErrNoPeer) || len(h.sleep.all()) != 0 || time.Since(start) > 5*time.Second {
		t.Fatalf("dead peer: err=%v sleeps=%v", err, h.sleep.all())
	}
}

func TestBadRequestNotRetried(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.status = http.StatusBadRequest
	h := newHarness(t, nil, p)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); !errors.Is(err, ErrRequest) {
		t.Fatalf("err = %v, want ErrRequest", err)
	}
	if p.work.Load() != 1 || len(h.sleep.all()) != 0 {
		t.Fatalf("a 400 was retried: requests=%d", p.work.Load())
	}
}

func TestQueueDepthPacesNextCall(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.queueDepth = "3"
	now := time.Unix(1000, 0)
	h := newHarness(t, func(o *Options) { o.now = func() time.Time { return now } }, p)
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if len(h.sleep.all()) != 0 {
		t.Fatal("the first call should not wait")
	}
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if len(h.sleep.all()) != 1 || h.c.Metrics().Paced != 1 {
		t.Fatalf("deep queue should pace the next call once: sleeps=%v", h.sleep.all())
	}
}

// Neither logs nor errors carry request or response bodies, on success, busy,
// refusal or failure.
func TestLogsAndErrorsAreBodyFree(t *testing.T) {
	const inSentinel = "INPUT-SENTINEL-51c3"
	const outSentinel = "OUTPUT-SENTINEL-c08d"
	cases := []func(p *fakePeer){
		func(p *fakePeer) {},
		func(p *fakePeer) { p.busyLeft = 2; p.errBody = outSentinel },
		func(p *fakePeer) { p.status = http.StatusBadRequest; p.errBody = outSentinel + " " + inSentinel },
		func(p *fakePeer) { p.status = http.StatusInternalServerError; p.errBody = outSentinel },
	}
	for i, setup := range cases {
		p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
		p.chatModel = "chat-model"
		setup(p)
		h := newHarness(t, func(o *Options) { o.MaxAttempts = 3 }, p)
		_, _, _, eerr := h.c.Embed(context.Background(), []string{inSentinel})
		_, _, cerr := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: inSentinel}}, nil)
		text := h.logs.String()
		for _, err := range []error{eerr, cerr} {
			if err != nil {
				text += err.Error()
			}
		}
		if strings.Contains(text, inSentinel) || strings.Contains(text, outSentinel) {
			t.Fatalf("case %d: a body leaked into logs or errors:\n%s", i, text)
		}
	}
}

func TestNewRequiresGateway(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New without a Gateway must fail")
	}
}

// A peer that accepts and never answers is bounded per attempt: it is cooled
// down, the in-flight slot is freed, and the call moves on.
func TestPeerNeverAnswers_AttemptTimeout(t *testing.T) {
	dark := newFakePeer(t, "100.64.0.2", sameOwner("gpu-a"))
	dark.hold = make(chan struct{})
	t.Cleanup(func() { close(dark.hold) })
	good := newFakePeer(t, "100.64.0.3", sameOwner("gpu-b"))
	h := newHarness(t, func(o *Options) { o.AttemptTimeout = 100 * time.Millisecond }, dark, good)
	start := time.Now()
	if _, _, _, err := h.c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatalf("Embed should fail over from the dark peer: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the dark peer held the call")
	}
	if m := h.c.Metrics(); m.PeerFailures != 1 || good.work.Load() != 1 {
		t.Fatalf("metrics = %+v, good peer requests = %d", m, good.work.Load())
	}
	// The slot is free: another call runs at once, on the good peer.
	if _, _, _, err := h.c.Embed(context.Background(), []string{"y"}); err != nil {
		t.Fatal(err)
	}
}

// A 404 (the peer stopped serving the model it advertised) drops that peer
// and moves on; with no other peer the caller gets ErrNoPeer.
func TestChat_ModelGoneIsPeerFailure(t *testing.T) {
	p := newFakePeer(t, "100.64.0.2", sameOwner("gpu"))
	p.chatModel = "chat-model"
	p.status = http.StatusNotFound
	h := newHarness(t, nil, p)
	_, _, err := h.c.Chat(context.Background(), []mesh.ChatMessage{{Role: "user", Content: "x"}}, nil)
	if !errors.Is(err, ErrNoPeer) {
		t.Fatalf("err = %v, want ErrNoPeer", err)
	}
	if p.work.Load() != 1 || len(h.sleep.all()) != 0 {
		t.Fatalf("requests=%d sleeps=%v", p.work.Load(), h.sleep.all())
	}
}
