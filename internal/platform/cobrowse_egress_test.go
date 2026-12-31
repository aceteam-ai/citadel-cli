package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
	"github.com/gorilla/websocket"
)

// egressEnv records the launch options every launch received and the guards
// the manager started. Mutates package vars: not parallel-safe.
type egressEnv struct {
	mu       sync.Mutex
	opts     []LaunchOptions
	guards   []*browserurl.EgressGuard
	launches int
	stops    int
	startErr error
	routeErr error
	routed   int
	gate     chan struct{}
	// events records launch, route-check and first-navigation order.
	events  []string
	navErr  error
	workDir func(profileDir string)
}

func newEgressEnv(t *testing.T) *egressEnv {
	t.Helper()
	e := &egressEnv{}
	prevLaunch, prevStart, prevRoute := launchCobrowseProc, startSessionEgressGuard, egressRouteCheck
	egressRouteCheck = func(proc *cobrowseProc, g *browserurl.EgressGuard) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.routed++
		e.events = append(e.events, "route-check")
		return e.routeErr
	}
	prevNav := egressFirstNavigate
	egressFirstNavigate = func(ctx context.Context, s *cobrowseSession, url string) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.events = append(e.events, "navigate "+url)
		return e.navErr
	}
	launchCobrowseProc = func(profileDir, startURL string, lo LaunchOptions) (*cobrowseProc, error) {
		if e.gate != nil {
			<-e.gate
		}
		if e.workDir != nil {
			e.workDir(profileDir)
		}
		e.mu.Lock()
		e.launches++
		n := e.launches
		e.opts = append(e.opts, lo)
		e.events = append(e.events, "launch "+startURL)
		e.mu.Unlock()
		return &cobrowseProc{
			debugPort: 9100 + n, display: ":" + strconv.Itoa(70+n),
			browserPID: 100000 + n, xvfbPID: 200000 + n,
			exited: make(chan struct{}),
			stop: func() error {
				e.mu.Lock()
				e.stops++
				e.mu.Unlock()
				return nil
			},
		}, nil
	}
	startSessionEgressGuard = func(onRefused func(scheme, host string)) (*browserurl.EgressGuard, error) {
		if e.startErr != nil {
			return nil, e.startErr
		}
		g, err := browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{OnRefused: onRefused})
		if err == nil {
			e.mu.Lock()
			e.guards = append(e.guards, g)
			e.mu.Unlock()
		}
		return g, err
	}
	t.Cleanup(func() {
		launchCobrowseProc, startSessionEgressGuard, egressRouteCheck = prevLaunch, prevStart, prevRoute
		egressFirstNavigate = prevNav
		e.mu.Lock()
		for _, g := range e.guards {
			g.Close()
		}
		e.mu.Unlock()
	})
	return e
}

func (e *egressEnv) last() LaunchOptions {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.opts[len(e.opts)-1]
}

// guardListening reports whether a guard's proxy port still accepts.
func guardListening(g *browserurl.EgressGuard) bool {
	c, err := net.DialTimeout("tcp", strings.TrimPrefix(g.ProxyURL(), "http://"), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func setNodeEgress(t *testing.T, f func() bool) {
	t.Helper()
	nodeEgressMu.Lock()
	prev := nodeEgressRequired
	nodeEgressRequired = f
	nodeEgressMu.Unlock()
	t.Cleanup(func() {
		nodeEgressMu.Lock()
		nodeEgressRequired = prev
		nodeEgressMu.Unlock()
	})
}

// TestEgressActivation covers absent, false and true: only true launches the
// browser behind a loopback guard and reports egress public_only.
func TestEgressActivation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source func() bool
		want   bool
	}{
		{"absent", nil, false},
		{"false", func() bool { return false }, false},
		{"true", func() bool { return true }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEgressEnv(t)
			setNodeEgress(t, tc.source)
			m := adoptMgr(trustedBaseDir(t)) // node-wide shaped
			defer m.StopAll()
			st, err := m.StartSession("")
			if err != nil {
				t.Fatal(err)
			}
			lo := e.last()
			if got := lo.ProxyServer != ""; got != tc.want {
				t.Fatalf("proxy set = %v (%q), want %v", got, lo.ProxyServer, tc.want)
			}
			if tc.want {
				if !strings.HasPrefix(lo.ProxyServer, "http://127.0.0.1:") {
					t.Fatalf("guard is not on loopback: %q", lo.ProxyServer)
				}
				if lo.Quiet {
					t.Fatal("public-only must not change other launch options")
				}
				if st.Egress != EgressPublicOnly {
					t.Fatalf("status egress = %q", st.Egress)
				}
				if s2, _ := m.SessionStatus(st.ID); s2.Egress != EgressPublicOnly {
					t.Fatalf("later status egress = %q", s2.Egress)
				}
			} else if st.Egress != "" || len(e.guards) != 0 {
				t.Fatalf("no guard expected: egress=%q guards=%d", st.Egress, len(e.guards))
			}
		})
	}
}

func TestEffectProxyKeepsNodePublicOnlyPolicy(t *testing.T) {
	previousEffect, previousPublic := startSessionEffectProxy, startSessionPublicEffectProxy
	defer func() { startSessionEffectProxy, startSessionPublicEffectProxy = previousEffect, previousPublic }()
	var effectCalls, publicCalls int
	start := func() (*browserurl.EgressGuard, error) {
		return browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{HoldTraffic: true})
	}
	startSessionEffectProxy = func(func(string, string)) (*browserurl.EgressGuard, error) {
		effectCalls++
		return start()
	}
	startSessionPublicEffectProxy = func(func(string, string)) (*browserurl.EgressGuard, error) {
		publicCalls++
		return start()
	}
	for _, publicOnly := range []bool{false, true} {
		var lo LaunchOptions
		guard, err := startEgressForLaunch("test", &lo, true, publicOnly)
		if err != nil {
			t.Fatal(err)
		}
		if lo.ProxyServer != guard.ProxyURL() || lo.Detach || lo.UseContainer || !lo.Quiet {
			t.Fatalf("guarded launch options: %+v", lo)
		}
		guard.Close()
	}
	if effectCalls != 1 || publicCalls != 1 {
		t.Fatalf("effect proxy calls=%d public-only calls=%d", effectCalls, publicCalls)
	}
}

func TestStandbySessionFollowsNodeAddressPolicy(t *testing.T) {
	previousStandby, previousPublic := startSessionStandbyProxy, startSessionEgressGuard
	defer func() { startSessionStandbyProxy, startSessionEgressGuard = previousStandby, previousPublic }()
	var standbyCalls, publicCalls int
	startSessionStandbyProxy = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		standbyCalls++
		return previousStandby(onRefused)
	}
	startSessionEgressGuard = func(onRefused func(string, string)) (*browserurl.EgressGuard, error) {
		publicCalls++
		return previousPublic(onRefused)
	}
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer local.Close()
	for _, publicOnly := range []bool{false, true} {
		var lo LaunchOptions
		guard, err := startEgressForLaunch("test", &lo, false, publicOnly)
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := url.Parse(lo.ProxyServer)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return proxy, nil }, DisableKeepAlives: true}}
		want := http.StatusNoContent
		if publicOnly {
			want = http.StatusForbidden
		}
		resp, err := client.Get(local.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("publicOnly=%v: local address status %d, want %d", publicOnly, resp.StatusCode, want)
		}
		guard.Close()
	}
	if standbyCalls != 1 || publicCalls != 1 {
		t.Fatalf("standby proxy calls=%d public-only calls=%d", standbyCalls, publicCalls)
	}
}

func TestEffectActionsRefusedWithoutWatcher(t *testing.T) {
	s := &cobrowseSession{effectWanted: true}
	if err := s.effectGapRefusal(); !errors.Is(err, ErrEffectGuardGap) {
		t.Fatalf("unarmed effect session = %v, want ErrEffectGuardGap", err)
	}
	s.effectWatcher = &effectWatcher{}
	if err := s.effectGapRefusal(); err != nil {
		t.Fatalf("armed effect session refused: %v", err)
	}
}

func TestPublicOnlySweepStopsProxyOnlySession(t *testing.T) {
	e := newEgressEnv(t)
	m := adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	s := m.sessions[st.ID]
	m.mu.Unlock()
	s.mu.Lock()
	s.egress = EgressProxyOnly
	s.mu.Unlock()
	m.SetEgressRequired(func() bool { return true })
	m.sweepUnguarded()
	if _, ok := m.SessionStatus(st.ID); ok || e.stops != 1 {
		t.Fatalf("proxy-only session survived public-only activation: alive=%v stops=%d", ok, e.stops)
	}
}

// TestEgressReadLivePerSessionStart: the setting is re-read for every start.
func TestEgressReadLivePerSessionStart(t *testing.T) {
	e := newEgressEnv(t)
	on := false
	m := adoptMgr(trustedBaseDir(t))
	m.SetEgressRequired(func() bool { return on })
	defer m.StopAll()
	a, _ := m.StartSession("")
	on = true
	b, _ := m.StartSession("")
	if a.Egress != "" || b.Egress != EgressPublicOnly {
		t.Fatalf("egress a=%q b=%q", a.Egress, b.Egress)
	}
	if len(e.guards) != 1 {
		t.Fatalf("guards = %d", len(e.guards))
	}
}

// TestEgressGuardFailureFailsClosed: when the guard cannot start, the session
// is refused before any browser launches, and no slot or dir is left.
func TestEgressGuardFailureFailsClosed(t *testing.T) {
	e := newEgressEnv(t)
	e.startErr = errors.New("no loopback")
	setNodeEgress(t, func() bool { return true })
	base := trustedBaseDir(t)
	m := adoptMgr(base)
	_, err := m.StartSession("https://a.example")
	if err == nil || !strings.Contains(err.Error(), "egress guard could not start") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if e.launches != 0 {
		t.Fatalf("browser launched %d time(s) without its guard", e.launches)
	}
	if n := len(m.List()); n != 0 {
		t.Fatalf("%d session(s) left after a refused start", n)
	}
	entries, _ := os.ReadDir(base)
	if len(entries) != 0 {
		t.Fatalf("session dir left behind: %v", entries)
	}
}

// TestLocalModeIgnoresNodeEgress: an isolated (local-mode) manager never reads
// the node setting; its own launch options are passed through unchanged.
func TestLocalModeIgnoresNodeEgress(t *testing.T) {
	e := newEgressEnv(t)
	setNodeEgress(t, func() bool { return true })
	m := newCobrowseSessionManager(trustedBaseDir(t), 2)
	want := LaunchOptions{ProxyServer: "http://127.0.0.1:1", Quiet: true}
	m.SetLaunchOptions(want)
	defer m.StopAll()
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	if got := e.last(); got != want {
		t.Fatalf("local launch options changed: %+v", got)
	}
	if st.Egress != "" || len(e.guards) != 0 {
		t.Fatalf("local mode got a node guard: egress=%q guards=%d", st.Egress, len(e.guards))
	}
}

func TestLocalGuardCanaryPrecedesFirstPage(t *testing.T) {
	e := newEgressEnv(t)
	guard, err := browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	m.SetLaunchOptions(LaunchOptions{ProxyServer: guard.ProxyURL(), EgressGuard: guard, Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession("https://example.com/start")
	if err != nil {
		t.Fatal(err)
	}
	if st.Egress != EgressPublicOnly || e.routed != 1 || len(e.guards) != 0 {
		t.Fatalf("local guard status=%q checks=%d node guards=%d", st.Egress, e.routed, len(e.guards))
	}
	if got := e.events; len(got) < 3 || got[0] != "launch about:blank" || got[1] != "route-check" || got[2] != "navigate https://example.com/start" {
		t.Fatalf("local route order = %v", got)
	}
	if !guardListening(guard) {
		t.Fatal("manager took custody of the local owner's guard")
	}
}

func TestLocalGuardCanaryFailureRefusesSession(t *testing.T) {
	e := newEgressEnv(t)
	e.routeErr = errEgressNotRouted
	guard, err := browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	m.SetLaunchOptions(LaunchOptions{ProxyServer: guard.ProxyURL(), EgressGuard: guard, Quiet: true})
	if _, err := m.StartSession("https://example.com/start"); !errors.Is(err, errEgressNotRouted) {
		t.Fatalf("unrouted local browser start = %v", err)
	}
	if e.stops != 1 || len(m.List()) != 0 {
		t.Fatalf("unrouted browser stops=%d sessions=%d", e.stops, len(m.List()))
	}
	if len(e.events) != 2 || e.events[0] != "launch about:blank" || e.events[1] != "route-check" {
		t.Fatalf("unrouted local page was opened: %v", e.events)
	}
	if !guardListening(guard) {
		t.Fatal("failed session closed the local owner's guard")
	}
}

// TestEgressGuardClosedWithSession: the guard stops with its browser, on stop
// and on a stop that lands while the browser is still launching.
func TestEgressGuardClosedWithSession(t *testing.T) {
	e := newEgressEnv(t)
	setNodeEgress(t, func() bool { return true })
	m := adoptMgr(trustedBaseDir(t))
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	g := e.guards[0]
	if !guardListening(g) {
		t.Fatal("guard not listening while the session runs")
	}
	if err := m.Stop(st.ID); err != nil {
		t.Fatal(err)
	}
	if guardListening(g) {
		t.Fatal("guard still listening after stop")
	}

	// Stopped during launch: the launcher is held until StopAll has run.
	e.gate = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := m.StartSession(""); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.mu.Lock()
		n := len(e.guards)
		e.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second guard never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = m.StopAll()
	close(e.gate)
	if err := <-done; err == nil {
		t.Fatal("a session stopped during launch should report it")
	}
	if guardListening(e.guards[1]) {
		t.Fatal("guard of a session stopped during launch is still listening")
	}
}

// TestEgressSessionRunsOnHost: a guarded session never uses the container or
// a detached scope; the container's network cannot reach the loopback guard,
// and a detached browser would outlive it.
func TestEgressSessionRunsOnHost(t *testing.T) {
	e := newEgressEnv(t)
	prevRunner, prevDet := activeBrowserRunner, detachedWorker.Load()
	consulted := 0
	activeBrowserRunner = choosingRunner{consulted: &consulted}
	detachedWorker.Store(true)
	t.Cleanup(func() { activeBrowserRunner = prevRunner; detachedWorker.Store(prevDet) })

	m := adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	on := false
	m.SetEgressRequired(func() bool { return on })
	if _, err := m.StartSession(""); err != nil {
		t.Fatal(err)
	}
	if lo := e.last(); !lo.UseContainer || !lo.Detach {
		t.Fatalf("control: without public-only this manager uses the container and detaches: %+v", lo)
	}
	if consulted == 0 {
		t.Fatal("the container chooser must be consulted for an unguarded session")
	}
	consulted = 0
	on = true
	if _, err := m.StartSession(""); err != nil {
		t.Fatal(err)
	}
	if lo := e.last(); lo.UseContainer || lo.Detach || lo.ProxyServer == "" {
		t.Fatalf("public-only session must run directly on the host behind the guard: %+v", lo)
	}
	// A public-only start must not consult the chooser at all: consulting it
	// first can pull an image the guarded session will never use (#1894).
	if consulted != 0 {
		t.Fatalf("public-only start consulted the container chooser %d times", consulted)
	}
}

// choosingRunner is a host runner that would pick the container for every
// node-wide launch. consulted, when set, counts the chooser calls.
type choosingRunner struct{ consulted *int }

func (choosingRunner) Name() string                   { return "choosing" }
func (choosingRunner) Discover() (BrowserInfo, error) { return BrowserInfo{Path: "x"}, nil }
func (choosingRunner) PrepareBaseDir(string) error    { return nil }
func (choosingRunner) SweepOrphans(string)            {}
func (choosingRunner) Launch(string, string, LaunchOptions) (*cobrowseProc, error) {
	return nil, errors.New("not used")
}
func (c choosingRunner) useContainer(nodeWide bool) bool {
	if c.consulted != nil {
		*c.consulted++
	}
	return nodeWide
}

// TestEgressSessionIsNeverAdopted: the record is marked, a restart does not
// re-adopt it, and a self-restart stops it even where adoption is supported.
func TestEgressSessionIsNeverAdopted(t *testing.T) {
	newAdoptEnv(t)
	newEgressEnv(t)
	setNodeEgress(t, func() bool { return true })
	base := trustedBaseDir(t)
	m := adoptMgr(base)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := loadRecord(m.registryDir(), st.ID)
	if err != nil || rec.Egress != EgressPublicOnly {
		t.Fatalf("record egress = %q (%v)", rec.Egress, err)
	}
	// A new manager over the same dirs must not take the browser over.
	m2 := adoptMgr(base)
	if _, ok := m2.SessionStatus(st.ID); ok {
		t.Fatal("public-only session was re-adopted without its guard")
	}
	rec2, err := loadRecord(m2.registryDir(), st.ID)
	if err != nil || rec2.State != RecordExpired {
		t.Fatalf("unadopted record should be expired: %+v %v", rec2, err)
	}
}

func TestEgressSessionStoppedBeforeSelfRestart(t *testing.T) {
	newAdoptEnv(t) // adoption supported
	e := newEgressEnv(t)
	m := adoptMgr(trustedBaseDir(t))
	on := true
	m.SetEgressRequired(func() bool { return on })
	guarded, _ := m.StartSession("")
	on = false
	plain, _ := m.StartSession("")

	m.prepareSelfRestart(EndedReasonNodeUpdate, "to v9")

	if _, ok := m.SessionStatus(guarded.ID); ok {
		t.Fatal("public-only session must be stopped before a self-restart")
	}
	if e2, ok := m.EndedSession(guarded.ID); !ok || e2.Reason != "node_update" {
		t.Fatalf("ended = %+v %v", e2, ok)
	}
	if guardListening(e.guards[0]) {
		t.Fatal("guard still listening")
	}
	if _, ok := m.SessionStatus(plain.ID); !ok {
		t.Fatal("an unguarded session should stay for re-adoption")
	}
}

func TestEgressAuditLogsOncePerDestinationAndCaps(t *testing.T) {
	a := newEgressAudit("cb-0123456789abcdef")
	for i := 0; i < 3; i++ {
		a.refused("http", "10.0.0.1")
	}
	if len(a.seen) != 1 {
		t.Fatalf("seen = %d", len(a.seen))
	}
	for i := 0; i < egressAuditMaxHosts+10; i++ {
		a.refused("https", "h"+strconv.Itoa(i)+".test")
	}
	if len(a.seen) != egressAuditMaxHosts || !a.capped {
		t.Fatalf("seen = %d capped = %v", len(a.seen), a.capped)
	}
}

// TestLegacyCobrowseRefusedWhenPublicOnly: the legacy single browser has no
// guard, so a public-only node refuses to start or navigate it.
func TestLegacyCobrowseRefusedWhenPublicOnly(t *testing.T) {
	setNodeEgress(t, func() bool { return true })
	m := &CobrowseManager{driver: DriverAI, debugPort: DefaultCobrowseDebugPort}
	if _, err := m.Start(t.TempDir(), "https://a.example", 0); !errors.Is(err, ErrLegacyCobrowsePublicOnly) {
		t.Fatalf("start: want public-only refusal, got %v", err)
	}
	if _, err := m.Navigate("https://a.example"); !errors.Is(err, ErrLegacyCobrowsePublicOnly) {
		t.Fatalf("navigate: want public-only refusal, got %v", err)
	}
	setNodeEgress(t, func() bool { return false })
	if _, err := m.Navigate("https://a.example"); errors.Is(err, ErrLegacyCobrowsePublicOnly) {
		t.Fatal("refused with public-only off")
	}
}

// TestEgressRouteCheckFailureRefusesSession: a browser that does not send the
// canary through its guard (a managed proxy policy) is stopped and refused.
func TestEgressRouteCheckFailureRefusesSession(t *testing.T) {
	e := newEgressEnv(t)
	e.routeErr = errEgressNotRouted
	setNodeEgress(t, func() bool { return true })
	m := adoptMgr(trustedBaseDir(t))
	if _, err := m.StartSession(""); !errors.Is(err, errEgressNotRouted) {
		t.Fatalf("want a route refusal, got %v", err)
	}
	if e.routed != 1 || e.stops != 1 {
		t.Fatalf("route checks = %d, browser stops = %d; want 1 and 1", e.routed, e.stops)
	}
	if guardListening(e.guards[0]) {
		t.Fatal("guard still listening after a refused start")
	}
	if n := len(m.List()); n != 0 {
		t.Fatalf("%d session(s) left", n)
	}
	// Unguarded sessions are never route-checked.
	setNodeEgress(t, func() bool { return false })
	if _, err := m.StartSession(""); err != nil {
		t.Fatal(err)
	}
	defer m.StopAll()
	if e.routed != 1 {
		t.Fatalf("an unguarded session was route-checked")
	}
}

// TestWatchGuardStopsSessionOnGuardFailure: a guard that stops serving on its
// own ends the session; a normal stop does not trigger it.
func TestWatchGuardStopsSessionOnGuardFailure(t *testing.T) {
	newEgressEnv(t)
	m := adoptMgr(trustedBaseDir(t))
	m.SetEgressRequired(func() bool { return true })
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	failed, stopped := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() { m.watchGuard(st.ID, failed, stopped); close(done) }()
	close(failed)
	<-done
	if _, ok := m.SessionStatus(st.ID); ok {
		t.Fatal("session kept running after its guard failed")
	}

	st2, _ := m.StartSession("")
	defer m.StopAll()
	failed2, stopped2 := make(chan struct{}), make(chan struct{})
	done2 := make(chan struct{})
	go func() { m.watchGuard(st2.ID, failed2, stopped2); close(done2) }()
	close(stopped2)
	<-done2
	if _, ok := m.SessionStatus(st2.ID); !ok {
		t.Fatal("a normally stopped guard must not stop another path's session")
	}
}

// TestLegacyCobrowseStoppedWhenPublicOnlyTurnsOn: a legacy browser already
// running when the setting turns on is stopped at its next action.
func TestLegacyCobrowseStoppedWhenPublicOnlyTurnsOn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sleep as a stand-in process")
	}
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("sleep not available")
	}
	m := &CobrowseManager{driver: DriverAI, debugPort: DefaultCobrowseDebugPort}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	m.cmd, m.exited = cmd, exited
	go func() { _ = cmd.Wait(); close(exited) }()
	defer m.Stop()
	if !m.IsRunning() {
		t.Fatal("stand-in not running")
	}
	setNodeEgress(t, func() bool { return true })
	if _, err := m.Handoff(); !errors.Is(err, ErrLegacyCobrowsePublicOnly) {
		t.Fatalf("want public-only refusal, got %v", err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the legacy browser kept running after public-only turned on")
	}
}

func (e *egressEnv) eventList() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.events...)
}

// TestEgressStartURLOnlyAfterRouteCheck: a guarded browser launches on
// about:blank, and the start URL is requested once, after the route check
// passed. An unguarded session still launches straight at its URL.
func TestEgressStartURLOnlyAfterRouteCheck(t *testing.T) {
	e := newEgressEnv(t)
	m := adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	on := true
	m.SetEgressRequired(func() bool { return on })
	if _, err := m.StartSession("https://a.example/login"); err != nil {
		t.Fatal(err)
	}
	want := []string{"launch about:blank", "route-check", "navigate https://a.example/login"}
	if got := e.eventList(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("order = %v, want %v", got, want)
	}

	on = false
	e.mu.Lock()
	e.events = nil
	e.mu.Unlock()
	if _, err := m.StartSession("https://b.example/"); err != nil {
		t.Fatal(err)
	}
	if got := e.eventList(); strings.Join(got, "|") != "launch https://b.example/" {
		t.Fatalf("unguarded order = %v", got)
	}
}

// TestEgressStartURLNotRequestedWhenRouteCheckFails: the canary failure
// refuses the session before the start URL is ever requested.
func TestEgressStartURLNotRequestedWhenRouteCheckFails(t *testing.T) {
	e := newEgressEnv(t)
	e.routeErr = errEgressNotRouted
	m := adoptMgr(trustedBaseDir(t))
	m.SetEgressRequired(func() bool { return true })
	if _, err := m.StartSession("https://a.example/"); !errors.Is(err, errEgressNotRouted) {
		t.Fatalf("want a route refusal, got %v", err)
	}
	for _, ev := range e.eventList() {
		if strings.Contains(ev, "a.example") {
			t.Fatalf("the start URL was requested before the session was refused: %v", e.eventList())
		}
	}
}

// TestEgressFirstNavigationFailureStopsSession: if the deferred navigation
// cannot be sent, the session is stopped and the start refused.
func TestEgressFirstNavigationFailureStopsSession(t *testing.T) {
	e := newEgressEnv(t)
	e.navErr = errors.New("no page target")
	m := adoptMgr(trustedBaseDir(t))
	m.SetEgressRequired(func() bool { return true })
	if _, err := m.StartSession("https://a.example/"); err == nil {
		t.Fatal("start should fail")
	}
	if n := len(m.List()); n != 0 || e.stops != 1 {
		t.Fatalf("sessions left = %d, browser stops = %d", n, e.stops)
	}
}

type restoreProfile struct{}

func (restoreProfile) Materialize(dir string) error {
	for _, p := range []string{"Default/Sessions/Tabs_1", "Default/Current Tabs", "Default/Last Session", "Profile 1/Sessions/Session_1", "Default/Cookies"} {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
			return err
		}
	}
	return nil
}
func (restoreProfile) Persist(string) error { return nil }
func (restoreProfile) Close() error         { return nil }

// TestEgressPersistentProfileCannotRestoreTabs: a restored profile's saved
// tabs are removed before a guarded launch (they would load before the route
// check); cookies stay. An unguarded launch leaves the profile as it was.
func TestEgressPersistentProfileCannotRestoreTabs(t *testing.T) {
	for _, guarded := range []bool{true, false} {
		e := newEgressEnv(t)
		var seen map[string]bool
		e.workDir = func(profileDir string) {
			seen = map[string]bool{}
			for _, p := range []string{"Default/Sessions", "Default/Current Tabs", "Default/Last Session", "Profile 1/Sessions", "Default/Cookies"} {
				if _, err := os.Stat(filepath.Join(profileDir, p)); err == nil {
					seen[p] = true
				}
			}
		}
		m := adoptMgr(trustedBaseDir(t))
		m.SetEgressRequired(func() bool { return guarded })
		if _, err := m.StartSessionWithProfile("", restoreProfile{}); err != nil {
			t.Fatal(err)
		}
		_ = m.StopAll()
		if !seen["Default/Cookies"] {
			t.Fatalf("guarded=%v: cookies removed", guarded)
		}
		for _, p := range []string{"Default/Sessions", "Default/Current Tabs", "Default/Last Session", "Profile 1/Sessions"} {
			if seen[p] == guarded {
				t.Errorf("guarded=%v: %s present=%v at launch", guarded, p, seen[p])
			}
		}
	}
}

// TestStandbyClearsRestoredTabsBeforeDownloadPolicy checks that a saved tab
// cannot load before the standby browser's download policy is armed.
func TestStandbyClearsRestoredTabsBeforeDownloadPolicy(t *testing.T) {
	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })
	for _, tc := range []struct {
		name                     string
		publicOnly, downloadDeny bool
	}{
		{name: "standby only"},
		{name: "download deny", downloadDeny: true},
		{name: "public only", publicOnly: true},
		{name: "both", publicOnly: true, downloadDeny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEgressEnv(t)
			seen := map[string]bool{}
			e.workDir = func(profileDir string) {
				for _, p := range []string{"Default/Sessions", "Default/Current Tabs", "Default/Last Session", "Profile 1/Sessions", "Default/Cookies"} {
					if _, err := os.Stat(filepath.Join(profileDir, p)); err == nil {
						seen[p] = true
					}
				}
			}
			m := adoptMgr(trustedBaseDir(t))
			defer m.StopAll()
			m.SetEgressRequired(func() bool { return tc.publicOnly })
			if _, err := m.StartSessionWithEffectStandby("", restoreProfile{}, tc.downloadDeny, 0, 0); err != nil {
				t.Fatal(err)
			}
			if !seen["Default/Cookies"] {
				t.Fatal("cookies removed")
			}
			for _, p := range []string{"Default/Sessions", "Default/Current Tabs", "Default/Last Session", "Profile 1/Sessions"} {
				if seen[p] {
					t.Errorf("%s restored before launch policy", p)
				}
			}
		})
	}
}

// TestUnguardedSessionStoppedWhenPublicOnlyTurnsOn: a session launched
// without a guard ends at its next action, or at the periodic sweep, once the
// setting turns on.
func TestUnguardedSessionStoppedWhenPublicOnlyTurnsOn(t *testing.T) {
	newEgressEnv(t)
	prevInterval := egressSweepInterval
	t.Cleanup(func() { egressSweepInterval = prevInterval })
	// The action path first, with the sweep too slow to interfere.
	egressSweepInterval = time.Hour
	m := adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	var on atomicBool
	m.SetEgressRequired(on.get)

	a, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Handoff(a.ID); err != nil {
		t.Fatalf("handoff with public-only off: %v", err)
	}
	on.set(true)
	_, err = m.Handoff(a.ID)
	var se *SessionEndedError
	if !errors.As(err, &se) || se.Reason != EndedReasonPublicOnly {
		t.Fatalf("want a public-only ended error, got %v", err)
	}
	if _, ok := m.SessionStatus(a.ID); ok {
		t.Fatal("unguarded session still running")
	}

	// The sweep catches an idle one without any action (a fresh manager, so
	// its sweep starts with the short interval).
	egressSweepInterval = 20 * time.Millisecond
	m = adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	on.set(false)
	m.SetEgressRequired(on.get)
	b, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	on.set(true)
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		_, still := m.sessions[b.ID]
		m.mu.Unlock()
		if !still {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sweep did not stop the idle unguarded session")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A guarded session is left alone.
	g, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, ok := m.SessionStatus(g.ID); !ok {
		t.Fatal("a guarded session was stopped")
	}
}

// TestLocalModeNeverSwept: a manager without a public-only source (local
// mode) never stops its sessions on the node setting.
func TestLocalModeNeverSwept(t *testing.T) {
	newEgressEnv(t)
	setNodeEgress(t, func() bool { return true })
	m := newCobrowseSessionManager(trustedBaseDir(t), 2)
	defer m.StopAll()
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	m.sweepUnguarded()
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatalf("local session refused: %v", err)
	}
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (b *atomicBool) get() bool  { b.mu.Lock(); defer b.mu.Unlock(); return b.v }
func (b *atomicBool) set(v bool) { b.mu.Lock(); b.v = v; b.mu.Unlock() }

// TestAdoptedUnguardedSessionIsSwept: a session re-adopted after a restart
// (never guarded) starts the sweep, so it ends once public-only turns on,
// with no launch and no action in the new process.
func TestAdoptedUnguardedSessionIsSwept(t *testing.T) {
	newAdoptEnv(t)
	prevInterval := egressSweepInterval
	egressSweepInterval = 20 * time.Millisecond
	t.Cleanup(func() { egressSweepInterval = prevInterval })
	var on atomicBool
	setNodeEgress(t, on.get)
	base := trustedBaseDir(t)
	launcher, id := startOneMgr(t, base)
	// The session was launched by the process that is now restarting. That
	// process's sweep would otherwise still run in this test and record the
	// public-only end reason for a manager whose own map has not yet dropped
	// the session. stopEgressSweep does not join the sweep goroutine, so a
	// tick selected just before the stop could still run after the flip below.
	// Pin the launcher to a per-manager source that never turns public-only
	// first: no launcher tick, in flight or later, can then act on the flip.
	launcher.SetEgressRequired(func() bool { return false })
	launcher.stopEgressSweep()
	defer launcher.StopAll()

	m2 := adoptMgr(base)
	defer m2.StopAll()
	m2.Recover()
	m2.mu.Lock()
	_, adopted := m2.sessions[id]
	running := m2.egressSweepStop != nil
	m2.mu.Unlock()
	if !adopted || !running {
		t.Fatalf("adopted=%v sweep running=%v", adopted, running)
	}
	on.set(true)
	if launcher.egressRequiredNow() {
		t.Fatal("the launching manager observed the public-only flip; its sweep could end the adopted session")
	}
	// Wait for the recorded end, which is written after the teardown, so no
	// sweep work is still running when the test's fakes are restored.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if e, ok := m2.EndedSession(id); ok {
			if e.Reason != EndedReasonPublicOnly {
				t.Fatalf("ended = %+v", e)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the adopted unguarded session was never swept")
		}
		time.Sleep(20 * time.Millisecond)
	}
	m2.mu.Lock()
	_, still := m2.sessions[id]
	m2.mu.Unlock()
	if still {
		t.Fatal("swept session still tracked")
	}
}

// TestStopUnguardedKeepsEarlierEndReason: a session that something else
// already ended keeps that reason; the public-only stop records nothing.
func TestStopUnguardedKeepsEarlierEndReason(t *testing.T) {
	newEgressEnv(t)
	m := adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	on := false
	m.SetEgressRequired(func() bool { return on })
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	s := m.sessions[st.ID]
	m.mu.Unlock()
	_ = m.Stop(st.ID)
	m.recordEnded(st.ID, EndedReasonNodeUpdate, "to v9")

	if m.stopUnguarded(st.ID) {
		t.Fatal("stopUnguarded claimed a session that was already gone")
	}
	on = true
	err = m.stopIfUnguarded(s)
	var se *SessionEndedError
	if !errors.As(err, &se) || se.Reason != EndedReasonNodeUpdate {
		t.Fatalf("want the earlier node_update reason, got %v", err)
	}
	if e, ok := m.EndedSession(st.ID); !ok || e.Reason != EndedReasonNodeUpdate {
		t.Fatalf("end reason overwritten: %+v %v", e, ok)
	}
}

// TestEgressSweepStopsWithManager: StopAll ends the sweep goroutine, and a
// later unguarded launch can start it again.
func TestEgressSweepStopsWithManager(t *testing.T) {
	newEgressEnv(t)
	m := adoptMgr(trustedBaseDir(t))
	m.SetEgressRequired(func() bool { return false })
	running := func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.egressSweepStop != nil }
	if !running() {
		t.Fatal("SetEgressRequired did not start the sweep")
	}
	_ = m.StopAll()
	if running() {
		t.Fatal("StopAll left the sweep running")
	}
	if _, err := m.StartSession(""); err != nil {
		t.Fatal(err)
	}
	if !running() {
		t.Fatal("an unguarded launch did not restart the sweep")
	}
	_ = m.StopAll()
}

// TestFirstNavigateRetriesDialFailures: a page whose debugger endpoint does
// not accept the handshake yet (a cold browser on a slow runner) is retried
// until it does, and Page.navigate is sent exactly once.
func TestFirstNavigateRetriesDialFailures(t *testing.T) {
	f := startFakeCDPServer(t)
	notReady := httptest.NewServer(http.NotFoundHandler()) // bad handshake
	defer notReady.Close()
	var pins int
	pinFn := func() (pin, error) {
		pins++
		switch {
		case pins == 1:
			return pin{}, errors.New("no page target yet")
		case pins < 4:
			return pin{port: f.port, ws: "ws" + strings.TrimPrefix(notReady.URL, "http") + "/devtools/page/1"}, nil
		}
		return pin{port: f.port, ws: fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/1", f.port)}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := firstNavigateWithRetry(ctx, pinFn, "https://a.example/once"); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	calls := f.callsFor("Page.navigate")
	if len(calls) != 1 || calls[0].Params["url"] != "https://a.example/once" {
		t.Fatalf("Page.navigate calls = %+v", calls)
	}
	if pins != 4 {
		t.Fatalf("pins = %d, want 4", pins)
	}
}

// TestFirstNavigateFailsClosedAndNeverResends: a dial that never succeeds
// gives up at the deadline; an error after the command may have been sent is
// not retried (a start URL may be single use).
func TestFirstNavigateFailsClosedAndNeverResends(t *testing.T) {
	notReady := httptest.NewServer(http.NotFoundHandler())
	defer notReady.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	bad := func() (pin, error) {
		return pin{port: 1, ws: "ws" + strings.TrimPrefix(notReady.URL, "http") + "/x"}, nil
	}
	if err := firstNavigateWithRetry(ctx, bad, "https://a.example/"); err == nil || !strings.Contains(err.Error(), "CDP dial") {
		t.Fatalf("want a dial failure at the deadline, got %v", err)
	}

	// The connection is accepted and then dropped without a reply: the
	// command may have reached the browser, so it is not sent again.
	var sends atomic.Int64
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	drop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		var msg map[string]any
		_ = c.ReadJSON(&msg)
		sends.Add(1)
		c.Close()
	}))
	defer drop.Close()
	dropPin := func() (pin, error) {
		return pin{port: 1, ws: "ws" + strings.TrimPrefix(drop.URL, "http") + "/devtools/page/1"}, nil
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := firstNavigateWithRetry(ctx2, dropPin, "https://a.example/"); err == nil {
		t.Fatal("a dropped reply should fail the navigation")
	} else if errors.Is(err, errFirstLoadPending) {
		t.Fatal("a dropped connection was reported as a slow page")
	}
	if sends.Load() != 1 {
		t.Fatalf("Page.navigate sent %d times, want 1", sends.Load())
	}
}

// TestGuardedSlowStartPageIsPending: the browser accepts Page.navigate but does
// not answer until the server does. The session survives with a pending first
// load, the start URL is sent once, and the marker clears when the page lands.
func TestGuardedSlowStartPageIsPending(t *testing.T) {
	realNavigate := egressFirstNavigate
	newEgressEnv(t)
	egressFirstNavigate = realNavigate // newEgressEnv's cleanup restores it
	prevWait := egressFirstNavigateWait
	egressFirstNavigateWait = 500 * time.Millisecond
	t.Cleanup(func() { egressFirstNavigateWait = prevWait })

	f := startFakeCDPServer(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var landed atomic.Bool
	f.mu.Lock()
	f.custom = func(method string, _ map[string]any) (map[string]any, bool) {
		if method == "Page.navigate" {
			<-release
		}
		return nil, false
	}
	f.listedURL = func() string {
		if landed.Load() {
			return slowStartURL
		}
		return "about:blank"
	}
	f.mu.Unlock()
	installFixedPortLauncher(t, f.port)

	guard, err := browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	m.SetLaunchOptions(LaunchOptions{ProxyServer: guard.ProxyURL(), EgressGuard: guard, Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(slowStartURL)
	if err != nil {
		t.Fatalf("a slow start page ended the session: %v", err)
	}
	if st.FirstLoad != FirstLoadPending || st.PendingOrigin != "https://slow.example:8443" {
		t.Fatalf("first_load/origin = %q / %q, want pending + origin", st.FirstLoad, st.PendingOrigin)
	}
	landed.Store(true)
	if got, ok := m.SessionStatus(st.ID); !ok || got.FirstLoad != "" || got.URL != slowStartURL {
		t.Fatalf("after the page lands: %+v (found %v), want the marker cleared", got, ok)
	}
	if n := len(f.callsFor("Page.navigate")); n != 1 {
		t.Fatalf("Page.navigate sent %d times, want 1", n)
	}
}
