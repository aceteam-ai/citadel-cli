//go:build linux

package lanerun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aceteam-ai/citadel-cli/internal/laneenroll"
	"github.com/aceteam-ai/citadel-cli/internal/lanegateway"
)

const (
	fwdRealKey  = "REAL-LANE-KEY-SENTINEL-9f8e7d6c5b4a39281706"
	fwdModel    = "synthetic-model-1"
	helperEnv   = "LANE_FWD_HELPER"
	otherModel  = "other-model-sentinel"
	attackerHdr = "attacker-auth-sentinel"
)

// TestForwarderHarnessHelper is the fake harness. The run's harness script
// re-executes this test binary with LANE_FWD_HELPER set; outside that it is a no-op.
// It talks to the forwarder the way a real harness would (the base URL and key
// come from the rendered environment), records what it saw into $DUMPS and
// leaves a patch and a report so the run succeeds.
func TestForwarderHarnessHelper(t *testing.T) {
	if os.Getenv(helperEnv) == "" {
		t.Skip("harness helper")
	}
	dumps := os.Getenv("DUMPS")
	base, key := os.Getenv("ANTHROPIC_BASE_URL"), os.Getenv("ANTHROPIC_API_KEY")
	_ = os.WriteFile(filepath.Join(dumps, "base.txt"), []byte(base), 0o600)
	call := func(label, path, model string, hdr map[string]string) {
		body := fmt.Sprintf(`{"model":%q,"max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, model)
		req, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
		line := label + " "
		if err != nil {
			line += "error"
		} else {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			line += strconv.Itoa(resp.StatusCode) + " " + string(b)
		}
		f, _ := os.OpenFile(filepath.Join(dumps, "calls.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		fmt.Fprintln(f, line)
		f.Close()
	}
	call("good", "/v1/messages", fwdModel, map[string]string{"X-Api-Key": key, "Authorization": "Bearer " + key, "Cookie": "c=" + attackerHdr})
	call("othermodel", "/v1/messages", otherModel, map[string]string{"X-Api-Key": key})
	call("nocred", "/v1/messages", fwdModel, nil)
	call("wrongcred", "/v1/messages", fwdModel, map[string]string{"X-Api-Key": attackerHdr})
	call("chat", "/v1/chat/completions", otherModel, map[string]string{"Authorization": "Bearer " + key})
	_ = os.WriteFile("pkg/b.go", []byte("package pkg // added\n"), 0o644)
	_ = os.WriteFile(".lane/REPORT.md", []byte("# Report\nAdded pkg/b.go.\n"), 0o644)
	if os.Getenv("LANE_FWD_SLEEP") != "" {
		time.Sleep(300 * time.Second)
	}
	if os.Getenv("LANE_FWD_FAIL") != "" {
		os.Exit(3)
	}
	os.Exit(0)
}

// fwdHarnessScript dumps the environment and argv (as the other fixtures do) and
// re-executes the test binary as the harness.
func fwdHarnessScript(exe, extra string) string {
	return "env > \"$DUMPS/env.txt\"\nprintf '%s\\n' \"$@\" > \"$DUMPS/args.txt\"\nexport " + helperEnv + "=1\n" + extra +
		"exec " + exe + " -test.run='^TestForwarderHarnessHelper$' >/dev/null 2>&1\n"
}

type fwdWorld struct {
	f        *fixture
	nodeDir  string
	up       *httptest.Server
	mu       sync.Mutex
	bodies   []string
	headers  []http.Header
	runFiles []string // files under the work root that held the key while the harness ran
	keys     *keyCounter
}

type keyCounter struct {
	lanegateway.KeySource
	mu    sync.Mutex
	calls int
}

func (k *keyCounter) LaneKey(ref string) ([]byte, error) {
	k.mu.Lock()
	k.calls++
	k.mu.Unlock()
	return k.KeySource.LaneKey(ref)
}

func newFwdWorld(t *testing.T, harnessExit string) *fwdWorld {
	t.Helper()
	f := newFixture(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f.harness(fwdHarnessScript(exe, harnessExit))
	w := &fwdWorld{f: f, nodeDir: t.TempDir()}
	store := laneenroll.FileStore{NodeDir: w.nodeDir}
	if err := store.Save("lane-a-key", laneenroll.Grant{Credential: []byte(fwdRealKey), NodeID: "node-1", Lane: "lane-a-key",
		Tools: []string{"mcp", "session"}, RequestsPerMinute: 60, AccountLabel: "acct", HostApproved: true}); err != nil {
		t.Fatal(err)
	}
	w.up = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(rw, `{"data":[{"id":"synthetic-model-1"}]}`)
			return
		}
		w.mu.Lock()
		w.bodies = append(w.bodies, string(b))
		w.headers = append(w.headers, r.Header.Clone())
		// The harness is running right now: look for the key in everything it can see.
		_ = filepath.WalkDir(f.work, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if raw, _ := os.ReadFile(p); strings.Contains(string(raw), fwdRealKey) {
					w.runFiles = append(w.runFiles, p)
				}
			}
			return nil
		})
		w.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rw, `{"type":"message","model":"synthetic-model-1"}`)
	}))
	t.Cleanup(w.up.Close)
	w.keys = &keyCounter{KeySource: lanegateway.SealedKeys{Store: store}}
	f.deps.Gateway = ForwarderGateway{
		Keys: w.keys, Upstream: w.up.URL,
		// The declared harness identity is a uid no account has; the real check
		// runs over the real store.
		Identity: func() error {
			return lanegateway.Check(lanegateway.IdentityConfig{HarnessUID: 4242424, Paths: w.keys.Paths()})
		},
	}
	return w
}

// grepTree reports every file under root that contains needle.
func grepTree(t *testing.T, root, needle string) []string {
	t.Helper()
	var hits []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if raw, err := os.ReadFile(p); err == nil && strings.Contains(string(raw), needle) {
			hits = append(hits, p)
		}
		return nil
	})
	return hits
}

func TestForwarderGatewayRunSealsTheKeyAndPinsTheModel(t *testing.T) {
	w := newFwdWorld(t, "")
	f := w.f
	res := f.mustRun()
	if res.Record.Outcome != OutcomeSuccess || !res.Record.Publishable {
		t.Fatalf("outcome %s gate=%+v", res.Record.Outcome, res.Record.Gate)
	}
	calls, _ := os.ReadFile(filepath.Join(f.dumps, "calls.txt"))
	got := string(calls)
	for _, want := range []string{"good 200", "othermodel 403", "nocred 401", "wrongcred 401", "chat 403"} {
		if !strings.Contains(got, want) {
			t.Errorf("harness did not see %q:\n%s", want, got)
		}
	}
	// The upstream saw exactly one request, with the real key, and never the other model.
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.bodies) != 1 {
		t.Fatalf("upstream saw %d requests: %v", len(w.bodies), w.bodies)
	}
	for _, b := range w.bodies {
		if strings.Contains(b, otherModel) {
			t.Fatalf("the upstream saw the other model: %s", b)
		}
	}
	h := w.headers[0]
	if h.Get("Authorization") != "Bearer "+fwdRealKey || h.Get("X-Api-Key") != fwdRealKey || h.Get("Cookie") != "" {
		t.Fatalf("upstream headers = %v", h)
	}
	for k, vs := range h {
		for _, v := range vs {
			if strings.Contains(v, attackerHdr) {
				t.Fatalf("a caller-supplied value reached upstream in %s", k)
			}
		}
	}
	// One receipt (the pinned request), pinned model.
	if len(res.Record.ModelsSeen) != 1 || res.Record.ModelsSeen[0] != fwdModel {
		t.Fatalf("models seen = %v", res.Record.ModelsSeen)
	}

	// Sentinel: the real key is in no argv, environment, harness-visible file
	// (checked while the harness ran), dump, log, run.json or outbox file, and in
	// no file under the work root, the outbox or the dump directory afterwards.
	dumpedEnv, _ := os.ReadFile(filepath.Join(f.dumps, "env.txt"))
	dumpedArgs, _ := os.ReadFile(filepath.Join(f.dumps, "args.txt"))
	if strings.Contains(string(dumpedEnv), fwdRealKey) || strings.Contains(string(dumpedArgs), fwdRealKey) {
		t.Fatal("the real key is in the harness environment or argv")
	}
	if len(w.runFiles) != 0 {
		t.Fatalf("the key was on disk in the run directory while the harness ran: %v", w.runFiles)
	}
	for _, root := range []string{f.work, f.outbox, f.dumps, w.nodeDir} {
		if hits := grepTree(t, root, fwdRealKey); len(hits) != 0 {
			t.Fatalf("the real key is in the clear under %s: %v", root, hits)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(res.OutboxDir, OutboxRunJSON)); err != nil || strings.Contains(string(raw), fwdRealKey) {
		t.Fatalf("run.json: %v", err)
	}
	// The harness did get a stand-in key and the forwarder's loopback address.
	env := envMap(strings.Split(strings.TrimSpace(string(dumpedEnv)), "\n"))
	standIn := env["ANTHROPIC_API_KEY"]
	if !strings.HasPrefix(standIn, "sk-lane-") || strings.Contains(standIn, fwdRealKey) {
		t.Fatalf("stand-in key = %q", standIn)
	}
	u, err := url.Parse(env["ANTHROPIC_BASE_URL"])
	if err != nil || u.Hostname() != "127.0.0.1" {
		t.Fatalf("base url = %q", env["ANTHROPIC_BASE_URL"])
	}
	// The stand-in credential is not in the outbox either (the gate treats it as a secret).
	if hits := grepTree(t, f.outbox, standIn); len(hits) != 0 {
		t.Fatalf("stand-in key in the outbox: %v", hits)
	}
	// No listener remains once the run has ended.
	if c, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the forwarder is still listening after the run ended")
	}
	f.workRootEmpty()
}

func TestForwarderGatewayTearsDownWhenTheRunFails(t *testing.T) {
	w := newFwdWorld(t, "")
	w.f.harness(fwdHarnessScript(mustExe(t), "export LANE_FWD_FAIL=1\n"))
	res := w.f.mustRun()
	if res.Record.Publishable {
		t.Fatalf("a failing harness published: %s", res.Record.Outcome)
	}
	calls, _ := os.ReadFile(filepath.Join(w.f.dumps, "calls.txt"))
	if !strings.Contains(string(calls), "good 200") {
		t.Fatalf("harness never reached the forwarder: %s", calls)
	}
	base, _ := os.ReadFile(filepath.Join(w.f.dumps, "base.txt"))
	u, err := url.Parse(string(base))
	if err != nil || u.Host == "" {
		t.Fatalf("base url %q", base)
	}
	if c, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the forwarder is still listening after a failed run")
	}
	for _, root := range []string{w.f.work, w.f.outbox, w.nodeDir} {
		if hits := grepTree(t, root, fwdRealKey); len(hits) != 0 {
			t.Fatalf("key in the clear under %s: %v", root, hits)
		}
	}
	w.f.workRootEmpty()
}

// assertForwarderGone reads the base URL the harness saw and proves nothing
// listens there any more.
func assertForwarderGone(t *testing.T, w *fwdWorld) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.f.dumps, "base.txt"))
	if err != nil {
		t.Fatalf("the harness did not record the base URL: %v", err)
	}
	u, err := url.Parse(strings.TrimSpace(string(raw)))
	if err != nil || u.Host == "" {
		t.Fatalf("base url %q", raw)
	}
	if c, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the forwarder is still listening after the run ended")
	}
}

func TestForwarderGatewayTearsDownWhenTheRunTimesOut(t *testing.T) {
	w := newFwdWorld(t, "")
	w.f.deps.WallUnit = 200 * time.Millisecond
	w.f.profile.Caps.MaxWallSeconds = 1
	w.f.harness(fwdHarnessScript(mustExe(t), "export LANE_FWD_SLEEP=1\n"))
	res := w.f.mustRun()
	if !res.Record.TimedOut || res.Record.Publishable {
		t.Fatalf("a timed-out run was not recorded as such: %+v", res.Record)
	}
	calls, _ := os.ReadFile(filepath.Join(w.f.dumps, "calls.txt"))
	if !strings.Contains(string(calls), "good 200") {
		t.Fatalf("the harness never reached the forwarder: %s", calls)
	}
	assertForwarderGone(t, w)
	for _, root := range []string{w.f.work, w.f.outbox, w.nodeDir} {
		if hits := grepTree(t, root, fwdRealKey); len(hits) != 0 {
			t.Fatalf("key in the clear under %s: %v", root, hits)
		}
	}
	w.f.workRootEmpty()
}

func TestForwarderGatewayTearsDownWhenTheRunIsCancelled(t *testing.T) {
	w := newFwdWorld(t, "")
	w.f.harness(fwdHarnessScript(mustExe(t), "export LANE_FWD_SLEEP=1\n"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for i := 0; i < 500; i++ {
			if raw, err := os.ReadFile(filepath.Join(w.f.dumps, "calls.txt")); err == nil && strings.Contains(string(raw), "good 200") {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	res, err := Run(ctx, w.f.deps, w.f.profile, w.f.task())
	if err != nil {
		t.Fatal(err)
	}
	if res.Record.Outcome != OutcomeCancelled || res.Record.Publishable {
		t.Fatalf("a cancelled run was not recorded as such: %+v", res.Record)
	}
	assertForwarderGone(t, w)
	for _, root := range []string{w.f.work, w.f.outbox, w.nodeDir} {
		if hits := grepTree(t, root, fwdRealKey); len(hits) != 0 {
			t.Fatalf("key in the clear under %s: %v", root, hits)
		}
	}
	w.f.workRootEmpty()
}

func mustExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// openLoopbackListeners counts this process's LISTEN sockets on 127.0.0.1 other
// than the test upstream's.
func openLoopbackListeners(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		t.Skip("no /proc/net/tcp")
	}
	own := map[string]bool{}
	ents, _ := os.ReadDir("/proc/self/fd")
	for _, e := range ents {
		if l, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && strings.HasPrefix(l, "socket:[") {
			own[strings.TrimSuffix(strings.TrimPrefix(l, "socket:["), "]")] = true
		}
	}
	n := 0
	for _, line := range strings.Split(string(raw), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != "0A" || !strings.HasPrefix(fields[1], "0100007F:") {
			continue
		}
		if own[fields[9]] {
			n++
		}
	}
	return n
}

func TestForwarderGatewayWithoutAKeyIsACredentialOutcome(t *testing.T) {
	w := newFwdWorld(t, "")
	w.f.profile.CredentialRef = "no-such-lane"
	res := w.f.mustRun()
	if res.Record.Outcome != OutcomeCredential {
		t.Fatalf("outcome = %s", res.Record.Outcome)
	}
	if _, err := os.Stat(filepath.Join(w.f.dumps, "calls.txt")); err == nil {
		t.Fatal("the harness started without a key")
	}
}

func TestForwarderGatewayRefusesToLoadTheKeyWithoutAnIdentityProof(t *testing.T) {
	w := newFwdWorld(t, "")
	g := w.f.deps.Gateway.(ForwarderGateway)
	baseline := openLoopbackListeners(t)
	req := GatewayRequest{RunID: "lane-0123456789abcdef", CredentialRef: "lane-a-key", Model: fwdModel, Wire: "anthropic_messages"}
	for name, mod := range map[string]func(*ForwarderGateway){
		"nil identity":    func(g *ForwarderGateway) { g.Identity = nil },
		"failed identity": func(g *ForwarderGateway) { g.Identity = func() error { return errors.New("same identity") } },
		"nil keys":        func(g *ForwarderGateway) { g.Keys = nil },
	} {
		gg := g
		mod(&gg)
		before := w.keys.calls
		if _, err := gg.Open(context.Background(), req); !errors.Is(err, ErrCredentialUnavailable) {
			t.Errorf("%s: %v", name, err)
		}
		if w.keys.calls != before {
			t.Errorf("%s: the sealed store was read", name)
		}
	}
	if n := openLoopbackListeners(t); n != baseline {
		t.Fatalf("%d listener(s) after refusals, was %d", n, baseline)
	}
	bad := req
	bad.Wire = "openai_responses"
	if _, err := g.Open(context.Background(), bad); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("unsupported wire: %v", err)
	}
}

// TestRunRefusesWhenTheHarnessIsTheKeyHolder drives the real uid check, over the
// real store, through Run: the harness identity equal to this process's own
// identity is refused before any harness starts or any key is read.
func TestRunRefusesWhenTheHarnessIsTheKeyHolder(t *testing.T) {
	w := newFwdWorld(t, "")
	w.f.deps.Identity = IdentityCheckFor(lanegateway.IdentityConfig{HarnessUID: os.Geteuid(), Paths: w.keys.Paths()})
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	_, err := w.f.run()
	if err == nil || reasonOf(t, err) != ReasonIdentity {
		t.Fatalf("got %v, want %s", err, ReasonIdentity)
	}
	if w.keys.calls != 0 {
		t.Fatal("the sealed store was read")
	}
	if _, err := os.Stat(filepath.Join(w.f.dumps, "calls.txt")); err == nil {
		t.Fatal("the harness ran")
	}
	w.f.workRootEmpty()
}

// TestIdentityGateAppliesToPublicProfilesWhenTheGatewayIsReal pins that a
// public-repo profile with no Deps.Identity still cannot load the key without
// the gateway's own check passing (Deps.Identity is nil here).
func TestIdentityGateAppliesToPublicProfilesWhenTheGatewayIsReal(t *testing.T) {
	w := newFwdWorld(t, "")
	g := w.f.deps.Gateway.(ForwarderGateway)
	g.Identity = func() error {
		return lanegateway.Check(lanegateway.IdentityConfig{HarnessUID: os.Geteuid(), Paths: w.keys.Paths()})
	}
	w.f.deps.Gateway = g
	w.f.deps.Identity = nil
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	res := w.f.mustRun()
	if res.Record.Outcome != OutcomeCredential || w.keys.calls != 0 {
		t.Fatalf("outcome %s, key reads %d", res.Record.Outcome, w.keys.calls)
	}
}

// retainingKeys hands out one slice and keeps a reference to it.
type retainingKeys struct {
	lanegateway.KeySource
	got []byte
}

func (r *retainingKeys) LaneKey(ref string) ([]byte, error) {
	k, err := r.KeySource.LaneKey(ref)
	r.got = k
	return k, err
}

func TestForwarderGatewayZeroesTheKeyItReadsAndHardensTheProcess(t *testing.T) {
	w := newFwdWorld(t, "")
	g := w.f.deps.Gateway.(ForwarderGateway)
	rk := &retainingKeys{KeySource: g.Keys}
	g.Keys = rk
	s, err := g.Open(context.Background(), GatewayRequest{RunID: "lane-0123456789abcdef", CredentialRef: "lane-a-key", Model: fwdModel, Wire: "anthropic_messages"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(rk.got) == 0 {
		t.Fatal("the key was not read")
	}
	for _, b := range rk.got {
		if b != 0 {
			t.Fatal("the runner's own copy of the key was not zeroed after the forwarder took its copy")
		}
	}
	if v, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || v != 0 {
		t.Fatalf("the process is still dumpable while it holds the key (%d, %v)", v, err)
	}
}

func TestForwarderGatewayBaseURLShapeFollowsTheWire(t *testing.T) {
	w := newFwdWorld(t, "")
	g := w.f.deps.Gateway.(ForwarderGateway)
	for wire, suffix := range map[string]string{"anthropic_messages": "", "openai_chat": "/v1"} {
		s, err := g.Open(context.Background(), GatewayRequest{RunID: "lane-0123456789abcdef", CredentialRef: "lane-a-key", Model: fwdModel, Wire: wire})
		if err != nil {
			t.Fatal(err)
		}
		ep := s.Endpoint()
		if !strings.HasPrefix(ep.BaseURL, "http://127.0.0.1:") || !strings.HasSuffix(ep.BaseURL, suffix) || (suffix == "" && strings.Contains(ep.BaseURL[len("http://"):], "/")) {
			t.Errorf("%s: base = %q", wire, ep.BaseURL)
		}
		if ids, err := s.Models(context.Background()); err != nil || len(ids) != 1 || ids[0] != fwdModel {
			t.Errorf("models = %v %v", ids, err)
		}
		_ = s.Close()
		if _, err := s.Receipts(context.Background()); err != nil {
			t.Error(err)
		}
	}
}
