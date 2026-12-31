//go:build !windows

package computeruse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGuest is a TLS controller that records what it was sent and how many
// ledger records existed when each request arrived.
type fakeGuest struct {
	srvs [3]*httptest.Server // computer, browser, terminal; one handler, one built-in certificate
	mu   sync.Mutex
	// per request
	hits      int
	hdr       http.Header
	path      string
	query     string
	body      []byte
	atForward []int // ledger record count seen at each request
	status    int
}

func newFakeGuest(t *testing.T, led func() int) *fakeGuest {
	t.Helper()
	g := &fakeGuest{status: 200}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.hits++
		g.hdr, g.path, g.query, g.body = r.Header.Clone(), r.URL.Path, r.URL.RawQuery, b
		if led != nil {
			g.atForward = append(g.atForward, led())
		}
		st := g.status
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	for i := range g.srvs {
		g.srvs[i] = httptest.NewTLSServer(h)
		t.Cleanup(g.srvs[i].Close)
	}
	return g
}

func (g *fakeGuest) target(t *testing.T, token string) Target {
	t.Helper()
	var p [3]int
	for i, s := range g.srvs {
		_, ps, _ := net.SplitHostPort(s.Listener.Addr().String())
		p[i], _ = strconv.Atoi(ps)
	}
	return Target{Alias: "g1", Address: "127.0.0.1", ComputerPort: p[0], BrowserPort: p[1], TerminalPort: p[2],
		LeafSPKISHA256: pinOf(g.srvs[0]), TokenFile: token}
}

func (g *fakeGuest) count() int { g.mu.Lock(); defer g.mu.Unlock(); return g.hits }

type faceEnv struct {
	face  *ControllerFace
	guest *fakeGuest
	led   *Ledger
	now   *time.Time
	cfg   ControllerFaceConfig
}

func records(t *testing.T, path string) []Record {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []Record
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var r Record
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func newFaceEnv(t *testing.T, mod func(*ControllerFaceConfig)) *faceEnv {
	t.Helper()
	led, err := Open(filepath.Join(t.TempDir(), "ledger"), "task-1", fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	g := newFakeGuest(t, func() int { return len(records(t, led.Path())) })
	now := fixedNow()
	cfg := ControllerFaceConfig{RunID: "run-1", Target: g.target(t, tokenFile(t, 0o600)), Ledger: led,
		OwnAddr: func(netip.Addr) (bool, error) { return false, nil }, Now: func() time.Time { return now }}
	if mod != nil {
		mod(&cfg)
	}
	f, err := NewControllerFace(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &faceEnv{face: f, guest: g, led: led, now: &now, cfg: cfg}
}

func (e *faceEnv) do(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.face.Credential())
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.face.ServeHTTP(w, req)
	return w
}

func TestStandInCredentialRequired(t *testing.T) {
	e := newFaceEnv(t, nil)
	for name, hdr := range map[string][]string{
		"none":     nil,
		"wrong":    {"Bearer nope"},
		"basic":    {"Basic " + e.face.Credential()},
		"two":      {"Bearer " + e.face.Credential(), "Bearer " + e.face.Credential()},
		"realtok":  {"Bearer s3cret"},
		"emptyval": {"Bearer "},
	} {
		req := httptest.NewRequest("GET", "/computer/health/live", nil)
		for _, v := range hdr {
			req.Header.Add("Authorization", v)
		}
		w := httptest.NewRecorder()
		e.face.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, w.Code)
		}
	}
	req := httptest.NewRequest("GET", "/computer/health/live", nil)
	req.Header.Set("Authorization", "Bearer "+e.face.Credential())
	req.Header.Set("X-Api-Key", "x")
	w := httptest.NewRecorder()
	e.face.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || e.guest.count() != 0 || len(records(t, e.led.Path())) != 0 {
		t.Fatalf("an unauthenticated caller reached the guest or the ledger: %d hits %d", w.Code, e.guest.count())
	}
}

func TestRealTokenInjectedAndCallerCredentialDropped(t *testing.T) {
	e := newFaceEnv(t, nil)
	w := e.do("GET", "/computer/screenshot/?display_id=d1&media_type=image%2Fpng", "",
		map[string]string{"Cookie": "sid=1", "X-Forwarded-For": "1.2.3.4", "Proxy-Authorization": "p"})
	if w.Code != 200 || w.Body.String() != `{"ok":true}` {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	h := e.guest.hdr
	if h.Get("Authorization") != "Bearer s3cret" {
		t.Fatalf("guest saw %q", h.Get("Authorization"))
	}
	for _, k := range []string{"Cookie", "X-Forwarded-For", "Proxy-Authorization", "X-Api-Key"} {
		if h.Get(k) != "" {
			t.Errorf("caller header %s reached the guest", k)
		}
	}
	for k, vs := range h {
		for _, v := range vs {
			if strings.Contains(v, e.face.Credential()) {
				t.Errorf("stand-in credential leaked in %s", k)
			}
		}
	}
	if e.guest.path != "/screenshot/" || e.guest.query != "display_id=d1&media_type=image%2Fpng" {
		t.Fatalf("guest saw %s?%s", e.guest.path, e.guest.query)
	}
	// An unreadable token file refuses the call before anything is sent.
	if err := os.Chmod(e.cfg.Target.TokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	before := e.guest.count()
	if w := e.do("GET", "/computer/health/live", "", nil); w.Code != http.StatusBadGateway || e.guest.count() != before {
		t.Fatalf("a group-readable token file was used: %d", w.Code)
	}
}

func TestOnlyRegisteredAddressAndPortsAreDialed(t *testing.T) {
	var gs [3]*fakeGuest
	for i := range gs {
		gs[i] = newFakeGuest(t, nil)
	}
	port := func(g *fakeGuest) int {
		_, p, _ := net.SplitHostPort(g.srvs[0].Listener.Addr().String())
		n, _ := strconv.Atoi(p)
		return n
	}
	e := newFaceEnv(t, func(c *ControllerFaceConfig) {
		c.Target.ComputerPort, c.Target.BrowserPort, c.Target.TerminalPort = port(gs[0]), port(gs[1]), port(gs[2])
	})
	// Each service answers only on its own registered port.
	for i, p := range []string{"/computer/health/live", "/browser/health", "/terminal/health"} {
		if w := e.do("GET", p, "", nil); w.Code != 200 || gs[i].count() != 1 {
			t.Fatalf("%s: status %d, hits %d", p, w.Code, gs[i].count())
		}
	}
	for _, addr := range []string{"127.0.0.1:" + strconv.Itoa(port(gs[0])+9000), "10.9.9.9:" + strconv.Itoa(port(gs[0])), "localhost:" + strconv.Itoa(port(gs[0])), "garbage"} {
		if _, err := e.face.dial(context.Background(), "tcp", addr); !errors.Is(err, ErrAddressRefused) {
			t.Errorf("dial %s: %v, want refusal", addr, err)
		}
	}
	// A host name target is resolved by the face and the checked IP is dialed.
	h := newFaceEnv(t, func(c *ControllerFaceConfig) {
		c.Target.Address = "guest.test"
		c.Resolve = func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
	})
	if w := h.do("GET", "/computer/health/live", "", nil); w.Code != 200 {
		t.Fatalf("name target: %d %s", w.Code, w.Body)
	}
}

func TestOwnAndHypervisorAddressesRefused(t *testing.T) {
	loop := netip.MustParseAddr("127.0.0.1")
	cases := map[string]func(*ControllerFaceConfig){
		"own": func(c *ControllerFaceConfig) { c.OwnAddr = func(netip.Addr) (bool, error) { return true, nil } },
		"own-error": func(c *ControllerFaceConfig) {
			c.OwnAddr = func(netip.Addr) (bool, error) { return false, errors.New("x") }
		},
		"hypervisor": func(c *ControllerFaceConfig) { c.HypervisorAddrs = []netip.Addr{loop} },
		"name-to-hypervisor": func(c *ControllerFaceConfig) {
			c.Target.Address = "guest.test"
			c.HypervisorAddrs = []netip.Addr{loop}
			c.Resolve = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.1.1.1"), loop}, nil
			}
		},
	}
	for name, mod := range cases {
		e := newFaceEnv(t, mod)
		w := e.do("GET", "/computer/health/live", "", nil)
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "target_address_refused") || e.guest.count() != 0 {
			t.Errorf("%s: status %d body %s hits %d", name, w.Code, w.Body, e.guest.count())
		}
		rs := records(t, e.led.Path())
		if len(rs) != 2 || rs[1].Outcome != "refused" {
			t.Errorf("%s: ledger %+v", name, rs)
		}
	}
}

func TestRouteClassification(t *testing.T) {
	for _, c := range []struct{ service, method, path, class string }{
		{"computer", "GET", "/screenshot/", ClassObserve},
		{"computer", "GET", "/artifacts/a1", ClassObserve},
		{"computer", "POST", "/accessibility/snapshot", ClassObserve},
		{"computer", "POST", "/mouse/click", ClassAct},
		{"computer", "POST", "/keyboard/type", ClassAct},
		{"computer", "POST", "/actions", ClassAct},
		{"browser", "GET", "/health", ClassObserve},
		{"browser", "POST", "/state/get_current_state", ClassObserve},
		{"browser", "POST", "/navigation/go_to_url", ClassAct},
		{"browser", "DELETE", "/interaction/clipboard/s1", ClassAct},
		{"browser", "GET", "/interaction/clipboard/s1", ClassObserve},
		{"terminal", "POST", "/operation/output", ClassObserve},
		{"terminal", "GET", "/operation/op-1", ClassObserve},
		{"terminal", "DELETE", "/operation/op-1", ClassAct},
		{"terminal", "POST", "/command/execute", ClassAct},
		{"terminal", "POST", "/file/write", ClassAct},
		{"terminal", "POST", "/file/read", ClassObserve},
	} {
		if got, ok := ClassifyRoute(c.service, c.method, c.path); !ok || got != c.class {
			t.Errorf("%s %s %s = %q %v, want %s", c.service, c.method, c.path, got, ok, c.class)
		}
	}
	for _, c := range []struct{ service, method, path string }{
		{"computer", "GET", "/debug/inputConfig"},
		{"computer", "GET", "/mouse/click"},     // wrong method
		{"browser", "GET", "/session/initiate"}, // wrong method
		{"terminal", "GET", "/artifacts/a1"},    // wrong service
		{"computer", "GET", "/artifacts/a/../b"},
		{"other", "GET", "/health"},
	} {
		if got, ok := ClassifyRoute(c.service, c.method, c.path); ok {
			t.Errorf("%s %s %s classified %q, want refusal", c.service, c.method, c.path, got)
		}
	}
	e := newFaceEnv(t, nil)
	for _, p := range []string{"/computer/debug/inputConfig", "/nothing", "/computer", "/computer/%2e%2e/actions", "/computer//actions", "/computer/artifacts/a%2fb"} {
		if w := e.do("GET", p, "", nil); w.Code != 404 && w.Code != 400 {
			t.Errorf("%s: status %d", p, w.Code)
		}
	}
	if e.guest.count() != 0 {
		t.Fatal("an unlisted route reached the guest")
	}
}

func TestApprovalWindow(t *testing.T) {
	e := newFaceEnv(t, nil) // default mode is ask
	if w := e.do("POST", "/computer/mouse/click", `{"x":1}`, nil); w.Code != 403 || !strings.Contains(w.Body.String(), "approval_required") {
		t.Fatalf("act without a window: %d %s", w.Code, w.Body)
	}
	if e.guest.count() != 0 {
		t.Fatal("act reached the guest without approval")
	}
	if w := e.do("GET", "/computer/screenshot/", "", nil); w.Code != 200 {
		t.Fatalf("observe in ask mode: %d", w.Code)
	}
	if err := e.face.OpenApprovalWindow("bad id"); err == nil {
		t.Fatal("an invalid request id opened a window")
	}
	if err := e.face.OpenApprovalWindow("req-7"); err != nil {
		t.Fatal(err)
	}
	if w := e.do("POST", "/computer/mouse/click", `{"x":1}`, nil); w.Code != 200 {
		t.Fatalf("act in an open window: %d", w.Code)
	}
	rs := records(t, e.led.Path())
	var rode bool
	for _, r := range rs {
		rode = rode || (r.Kind == KindCall && r.Class == ClassAct && r.RequestID == "req-7" && r.ApprovalMode == "ask")
	}
	if !rode {
		t.Fatalf("no act call carries the approval request id: %+v", rs)
	}
	*e.now = e.now.Add(ApprovalWindowTTL + time.Second)
	if w := e.do("POST", "/computer/mouse/click", `{"x":1}`, nil); w.Code != 403 {
		t.Fatalf("act after the window expired: %d", w.Code)
	}
	if err := e.face.OpenApprovalWindow("req-8"); err != nil {
		t.Fatal(err)
	}
	e.face.CloseApprovalWindow()
	if w := e.do("POST", "/computer/mouse/click", `{"x":1}`, nil); w.Code != 403 {
		t.Fatalf("act after a deny: %d", w.Code)
	}

	obs := newFaceEnv(t, func(c *ControllerFaceConfig) { c.Mode = ModeObserve })
	if obs.face.OpenApprovalWindow("req-1") == nil {
		t.Fatal("observe mode took an approval")
	}
	if w := obs.do("POST", "/computer/mouse/click", "{}", nil); w.Code != 403 || !strings.Contains(w.Body.String(), "observe_only") {
		t.Fatalf("observe mode act: %d %s", w.Code, w.Body)
	}
	if w := obs.do("GET", "/computer/screenshot/", "", nil); w.Code != 200 {
		t.Fatalf("observe mode read: %d", w.Code)
	}

	auto := newFaceEnv(t, func(c *ControllerFaceConfig) { c.Mode = ModeAuto })
	if w := auto.do("POST", "/computer/mouse/click", "{}", nil); w.Code != 200 {
		t.Fatalf("auto mode act: %d", w.Code)
	}
	auto.face.Close()
	if w := auto.do("GET", "/computer/screenshot/", "", nil); w.Code != 403 || !strings.Contains(w.Body.String(), "run_closed") {
		t.Fatalf("after close: %d %s", w.Code, w.Body)
	}
}

func TestLedgerRecordPrecedesForward(t *testing.T) {
	e := newFaceEnv(t, func(c *ControllerFaceConfig) { c.Mode = ModeAuto })
	w := e.do("POST", "/terminal/command/execute", `{"command":"typed-secret-text"}`, nil)
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	if len(e.guest.atForward) != 1 || e.guest.atForward[0] != 1 {
		t.Fatalf("ledger held %v records when the guest was called, want exactly the call record", e.guest.atForward)
	}
	rs := records(t, e.led.Path())
	if len(rs) != 2 || rs[0].Kind != KindCall || rs[1].Kind != KindResult || rs[1].PendingSeq != rs[0].Seq || rs[1].Status != 200 {
		t.Fatalf("ledger: %+v", rs)
	}
	if rs[0].Service != "terminal" || rs[0].Route != "/command/execute" || rs[0].Class != ClassAct || rs[1].Outcome != "forwarded" || rs[1].BodyLen == 0 {
		t.Fatalf("record contents: %+v", rs)
	}
	if _, err := Verify(e.led.Path()); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(e.led.Path()); bytes.Contains(data, []byte("typed-secret-text")) {
		t.Fatal("a request body reached the ledger")
	}
}

func TestFailedLedgerWriteRefusesTheCall(t *testing.T) {
	e := newFaceEnv(t, func(c *ControllerFaceConfig) { c.Mode = ModeAuto })
	old := openAppendFile
	openAppendFile = func(string) (appendFile, error) { return nil, errors.New("disk full") }
	t.Cleanup(func() { openAppendFile = old })
	for method, p := range map[string]string{"POST": "/computer/mouse/click", "GET": "/computer/screenshot/"} {
		if w := e.do(method, p, "", nil); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "ledger_unavailable") {
			t.Fatalf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	if e.guest.count() != 0 {
		t.Fatal("a call was forwarded without a ledger record")
	}
}

func TestBoundsAndGuestFailures(t *testing.T) {
	e := newFaceEnv(t, func(c *ControllerFaceConfig) { c.MaxBodyBytes = 16; c.MaxCalls = 3; c.Mode = ModeAuto })
	if w := e.do("POST", "/computer/actions", strings.Repeat("x", 17), nil); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", w.Code)
	}
	if w := e.do("GET", "/computer/screenshot/?"+strings.Repeat("a", controllerMaxQuery+1), "", nil); w.Code != 400 {
		t.Fatalf("oversized query: %d", w.Code)
	}
	e.guest.status = http.StatusUnauthorized
	if w := e.do("GET", "/computer/health/live", "", nil); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "controller_auth_failed") {
		t.Fatalf("guest 401: %d %s", w.Code, w.Body)
	}
	e.guest.status = 200
	e.do("GET", "/computer/health/live", "", nil)
	e.do("GET", "/computer/health/live", "", nil)
	if w := e.do("GET", "/computer/health/live", "", nil); w.Code != http.StatusTooManyRequests {
		t.Fatalf("call limit: %d", w.Code)
	}

	bad := newFaceEnv(t, func(c *ControllerFaceConfig) { c.Target.LeafSPKISHA256 = strings.Repeat("0", 64) })
	if w := bad.do("GET", "/computer/health/live", "", nil); !strings.Contains(w.Body.String(), "controller_cert_mismatch") || bad.guest.count() != 0 {
		t.Fatalf("pin mismatch: %d %s hits %d", w.Code, w.Body, bad.guest.count())
	}
}

func TestControllerFaceConfigRefused(t *testing.T) {
	e := newFaceEnv(t, nil)
	for name, mod := range map[string]func(*ControllerFaceConfig){
		"no ledger": func(c *ControllerFaceConfig) { c.Ledger = nil },
		"no own":    func(c *ControllerFaceConfig) { c.OwnAddr = nil },
		"bad mode":  func(c *ControllerFaceConfig) { c.Mode = "yolo" },
		"bad pin":   func(c *ControllerFaceConfig) { c.Target.LeafSPKISHA256 = "abc" },
		"no run":    func(c *ControllerFaceConfig) { c.RunID = "" },
	} {
		cfg := e.cfg
		mod(&cfg)
		if _, err := NewControllerFace(cfg); !errors.Is(err, ErrControllerFaceConfig) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRefusedCallsCountTowardTheLimit(t *testing.T) {
	e := newFaceEnv(t, func(c *ControllerFaceConfig) { c.MaxCalls = 2 })
	for i := 0; i < 5; i++ {
		e.do("POST", "/computer/mouse/click", "{}", nil)
	}
	if n := len(records(t, e.led.Path())); n != 4 {
		t.Fatalf("%d ledger records after five refused calls with a limit of two, want 4", n)
	}
	if w := e.do("POST", "/computer/mouse/click", "{}", nil); w.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d", w.Code)
	}
}
