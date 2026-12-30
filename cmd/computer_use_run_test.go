//go:build !windows

package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/computeruse"
)

const (
	cuTestImage = "registry.example/agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cuTestToken = "REALTOKEN-0123456789abcdef"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// cuHarness is a fake engine, gateway answer, guest check and terminal.
type cuHarness struct {
	t       *testing.T
	d       cuRunDeps
	opts    cuRunOpts
	out     *syncBuf
	errw    *syncBuf
	cfgDir  string
	mu      sync.Mutex
	calls   [][]string
	config  string
	started chan struct{} // closed when the agent container was started
	release chan struct{} // closes the fake `wait`
	logs    string
	runErr  error
	scratch []string
	stdin   *io.PipeWriter
}

// answerPrompts types each answer only once the matching question is on screen,
// as a person would; a line typed earlier is type-ahead and must not count.
func (h *cuHarness) answerPrompts(answers ...string) {
	go func() {
		for i, a := range answers {
			for strings.Count(h.out.String(), "[y/N]") <= i {
				time.Sleep(2 * time.Millisecond)
			}
			_, _ = h.stdin.Write([]byte(a + "\n"))
		}
	}()
}

func (h *cuHarness) called(prefix ...string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.calls {
		if len(c) >= len(prefix) && strings.Join(c[:len(prefix)], " ") == strings.Join(prefix, " ") {
			return true
		}
	}
	return false
}

func newCUHarness(t *testing.T) *cuHarness {
	t.Helper()
	dir := t.TempDir()
	tokDir := t.TempDir()
	tok := filepath.Join(tokDir, "token")
	if err := os.WriteFile(tok, []byte(cuTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pc := newPermissionComputerUseCommand(func() string { return dir })
	pc.SetArgs([]string{"enable"})
	pc.SetOut(io.Discard)
	if err := pc.Execute(); err != nil {
		t.Fatal(err)
	}
	// 127.0.0.1:1 refuses connections, so a forwarded call fails as guest_unreachable.
	if err := computeruse.NewRegistry(dir).Add(computeruse.Target{Alias: "g1", Address: "127.0.0.1",
		ComputerPort: 1, BrowserPort: 2, TerminalPort: 3, LeafSPKISHA256: strings.Repeat("ab", 32), TokenFile: tok}); err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	h := &cuHarness{t: t, stdin: pw, out: &syncBuf{}, errw: &syncBuf{}, cfgDir: dir, started: make(chan struct{}),
		release: make(chan struct{}), logs: `{"command":"run","ok":true,"data":{"status":"succeeded","final":{"summary":"hello saved"}}}`}
	h.opts = cuRunOpts{Target: "g1", Model: "m1", Task: "save hello.txt"}
	h.d = cuRunDeps{
		configDir: func() string { return dir },
		runtime:   func() catalog.ContainerRuntime { return catalog.ContainerRuntime{EngineBin: "docker", Bin: "docker"} },
		exec:      h.exec,
		preflight: func(...string) error { return nil },
		gateway:   func() (string, error) { return "http://127.0.0.1:1", nil },
		check: func(context.Context, computeruse.Target, string, string) computeruse.Report {
			return computeruse.Report{Services: []computeruse.ServiceStatus{{Name: "computer", Ready: true}}, ScreenshotPath: "x"}
		},
		listen:  func(netip.Addr) (net.Listener, error) { return net.Listen("tcp4", "127.0.0.1:0") },
		ownAddr: func(netip.Addr) (bool, error) { return false, nil },
		tempDir: func() (string, error) {
			p, err := os.MkdirTemp("", "cu-test-")
			h.mu.Lock()
			h.scratch = append(h.scratch, p)
			h.mu.Unlock()
			return p, err
		},
		isTTY: func() bool { return true }, exit: func(int) {}, now: time.Now, owner: "citadel-test",
		image: cuTestImage, tick: time.Hour, in: pr, out: h.out, err: h.errw,
	}
	t.Cleanup(func() {
		for _, p := range h.scratch {
			os.RemoveAll(p)
		}
	})
	return h
}

func (h *cuHarness) exec(c *exec.Cmd) ([]byte, error) {
	args := append([]string(nil), c.Args[1:]...)
	h.mu.Lock()
	h.calls = append(h.calls, args)
	h.mu.Unlock()
	switch {
	case args[0] == "network" && args[1] == "inspect":
		return []byte("10.89.0.1 \n"), nil
	case args[0] == "run":
		if h.runErr != nil {
			return []byte("boom"), h.runErr
		}
		for i, a := range args {
			if src, ok := strings.CutPrefix(a, "type=bind,source="); ok && i > 0 && args[i-1] == "--mount" {
				data, _ := os.ReadFile(filepath.Join(strings.Split(src, ",")[0], computeruse.ConfigFileName))
				h.mu.Lock()
				h.config = string(data)
				h.mu.Unlock()
			}
		}
		close(h.started)
		return []byte("cid\n"), nil
	case args[0] == "wait":
		<-h.release
		return []byte("0\n"), nil
	case args[0] == "logs":
		return []byte(h.logs + "\n"), nil
	}
	return nil, nil
}

// brokerCall sends one request to the broker the run opened, as the agent would.
func (h *cuHarness) brokerCall(method, path string) int {
	h.t.Helper()
	select {
	case <-h.started:
	case <-time.After(5 * time.Second):
		h.t.Fatal("agent never started")
	}
	var cfg struct {
		Services struct {
			URL   string `toml:"computer_use_url"`
			Token string `toml:"auth_token"`
		} `toml:"services"`
	}
	h.mu.Lock()
	text := h.config
	h.mu.Unlock()
	if _, err := toml.Decode(text, &cfg); err != nil {
		h.t.Fatal(err)
	}
	port := cfg.Services.URL[strings.LastIndex(cfg.Services.URL, ":")+1 : strings.LastIndex(cfg.Services.URL, "/")]
	req, _ := http.NewRequest(method, "http://127.0.0.1:"+port+path, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+cfg.Services.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func (h *cuHarness) run(ctx context.Context) int { return runComputerUseTask(ctx, h.d, h.opts) }

func (h *cuHarness) runAsync(ctx context.Context) <-chan int {
	ch := make(chan int, 1)
	go func() { ch <- h.run(ctx) }()
	return ch
}

func (h *cuHarness) finish(ch <-chan int) int {
	h.t.Helper()
	close(h.release)
	select {
	case c := <-ch:
		return c
	case <-time.After(10 * time.Second):
		h.t.Fatal("run did not finish")
	}
	return -1
}

func TestComputerUseRunRefusalsStartNothing(t *testing.T) {
	cases := map[string]func(h *cuHarness){
		"permission off": func(h *cuHarness) {
			c := newPermissionComputerUseCommand(func() string { return h.cfgDir })
			c.SetArgs([]string{"disable"})
			c.SetOut(io.Discard)
			_ = c.Execute()
		},
		"unknown target":    func(h *cuHarness) { h.opts.Target = "nope" },
		"image not pinned":  func(h *cuHarness) { h.d.image = "" },
		"ask without a tty": func(h *cuHarness) { h.d.isTTY = func() bool { return false } },
		"gateway down":      func(h *cuHarness) { h.d.gateway = func() (string, error) { return "", errors.New("gateway down") } },
		"guest not ready": func(h *cuHarness) {
			h.d.check = func(context.Context, computeruse.Target, string, string) computeruse.Report {
				return computeruse.Report{Services: []computeruse.ServiceStatus{{Name: "browser"}}}
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newCUHarness(t)
			setup(h)
			if code := h.run(context.Background()); code != cuExitRefused {
				t.Fatalf("exit = %d, want refused; err=%q", code, h.errw.String())
			}
			if len(h.calls) != 0 {
				t.Fatalf("engine was called before the refusal: %v", h.calls)
			}
		})
	}
}

func TestComputerUseAskModePromptsAndNoRefusesTheCall(t *testing.T) {
	h := newCUHarness(t)
	h.answerPrompts("n")
	ch := h.runAsync(context.Background())
	if got := h.brokerCall("GET", "/computer/health/live"); got == http.StatusForbidden {
		t.Fatalf("an observe call was refused: %d", got)
	}
	if strings.Contains(h.out.String(), "wants to act") {
		t.Fatal("an observe call prompted")
	}
	if got := h.brokerCall("POST", "/computer/mouse/click"); got != http.StatusForbidden {
		t.Fatalf("act call after a no = %d, want 403", got)
	}
	if !strings.Contains(h.out.String(), "POST") || !strings.Contains(h.out.String(), "/mouse/click") {
		t.Fatalf("no prompt naming the call: %q", h.out.String())
	}
	if code := h.finish(ch); code != cuExitOK {
		t.Fatalf("exit = %d: %s", code, h.errw.String())
	}
	// The refusal is in the ledger: the call and its refused result.
	res, err := computeruse.Verify(filepath.Join(h.cfgDir, "computer-use", "ledgers", h.ledgerName()))
	if err != nil || res.HeadSeq < 2 {
		t.Fatalf("ledger = %+v, %v", res, err)
	}
}

func (h *cuHarness) ledgerName() string {
	es, _ := os.ReadDir(filepath.Join(h.cfgDir, "computer-use", "ledgers"))
	if len(es) != 1 {
		h.t.Fatalf("want one ledger, have %d", len(es))
	}
	return es[0].Name()
}

func TestComputerUseAskModeYesOpensTheWindowOnce(t *testing.T) {
	h := newCUHarness(t)
	h.answerPrompts("y")
	ch := h.runAsync(context.Background())
	// Past the gate the call is forwarded to the unreachable guest: 502, not 403.
	for i := 0; i < 2; i++ {
		if got := h.brokerCall("POST", "/computer/mouse/click"); got != http.StatusBadGateway {
			t.Fatalf("approved act call %d = %d, want 502", i, got)
		}
	}
	if n := strings.Count(h.out.String(), "wants to act"); n != 1 {
		t.Fatalf("prompted %d times, want once for the window", n)
	}
	if code := h.finish(ch); code != cuExitOK {
		t.Fatalf("exit = %d", code)
	}
}

func TestComputerUseAutoNeverPrompts(t *testing.T) {
	h := newCUHarness(t)
	h.opts.Auto, h.d.isTTY = true, func() bool { return false }
	ch := h.runAsync(context.Background())
	if got := h.brokerCall("POST", "/computer/mouse/click"); got != http.StatusBadGateway {
		t.Fatalf("auto act call = %d, want 502", got)
	}
	if strings.Contains(h.out.String(), "wants to act") {
		t.Fatal("auto mode prompted")
	}
	h.finish(ch)
}

func TestComputerUseUnauthenticatedCallNeverPrompts(t *testing.T) {
	h := newCUHarness(t)
	h.answerPrompts("y")
	ch := h.runAsync(context.Background())
	<-h.started
	h.mu.Lock()
	text := h.config
	h.mu.Unlock()
	port := text[strings.Index(text, "10.89.0.1:")+len("10.89.0.1:"):]
	port = port[:strings.IndexAny(port, "/'\"")]
	resp, err := http.Post("http://127.0.0.1:"+port+"/computer/mouse/click", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(h.out.String(), "wants to act") {
		t.Fatalf("status %d, out %q", resp.StatusCode, h.out.String())
	}
	h.finish(ch)
}

func TestComputerUseTeardownRunsOnStartFailure(t *testing.T) {
	h := newCUHarness(t)
	h.runErr = errors.New("engine refused")
	if code := h.run(context.Background()); code != cuExitFailed {
		t.Fatalf("exit = %d", code)
	}
	if !h.called("rm", "-f") || !h.called("network", "rm") {
		t.Fatalf("teardown missing: %v", h.calls)
	}
}

func TestComputerUseTeardownRunsOnCancel(t *testing.T) {
	h := newCUHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	ch := h.runAsync(ctx)
	<-h.started
	cancel()
	go func() { // the container exits once it is told to stop
		for !h.called("stop") {
			time.Sleep(5 * time.Millisecond)
		}
		close(h.release)
	}()
	select {
	case code := <-ch:
		if code != cuExitStopped {
			t.Fatalf("exit = %d, want stopped", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop")
	}
	if !h.called("stop") || !h.called("rm", "-f") || !h.called("network", "rm") {
		t.Fatalf("stop or teardown missing: %v", h.calls)
	}
	for _, p := range h.scratch {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("scratch dir %s survived", p)
		}
	}
}

func TestComputerUseNoRealSecretInConfigOrOutput(t *testing.T) {
	h := newCUHarness(t)
	h.opts.Auto = true
	ch := h.runAsync(context.Background())
	<-h.started
	h.mu.Lock()
	cfg := h.config
	h.mu.Unlock()
	var parsed struct {
		Services struct {
			Token string `toml:"auth_token"`
		} `toml:"services"`
		Models map[string]struct {
			APIKey string `toml:"api_key"`
		} `toml:"models"`
	}
	if _, err := toml.Decode(cfg, &parsed); err != nil {
		t.Fatal(err)
	}
	// An agent that echoes its credentials must not get them printed back.
	h.logs = `{"ok":true,"data":{"status":"succeeded","final":"done ` + parsed.Services.Token + " " + parsed.Models["default"].APIKey + " " + cuTestToken + `"}}`
	if strings.Contains(cfg, cuTestToken) || parsed.Services.Token == cuTestToken || parsed.Services.Token == "" {
		t.Fatalf("config holds the real token or no stand-in: %q", cfg)
	}
	if code := h.finish(ch); code != cuExitOK {
		t.Fatalf("exit = %d", code)
	}
	all := h.out.String() + h.errw.String()
	for _, s := range []string{cuTestToken, parsed.Services.Token, parsed.Models["default"].APIKey} {
		if strings.Contains(all, s) {
			t.Fatalf("output leaks %q: %s", s, all)
		}
	}
	if !strings.Contains(all, "Ledger head: seq") || !strings.Contains(all, ".jsonl") {
		t.Fatalf("no ledger path and head: %s", all)
	}
}

func TestComputerUseRunFailsOnAgentError(t *testing.T) {
	h := newCUHarness(t)
	h.opts.Auto = true
	h.logs = `{"command":"run","ok":false,"error":{"code":"model_error","message":"model_error: reply cut"}}`
	ch := h.runAsync(context.Background())
	if code := h.finish(ch); code != cuExitFailed {
		t.Fatalf("exit = %d, want failed", code)
	}
}

func TestCuAnswerCleansText(t *testing.T) {
	got := cuAnswer("noise\n{\"ok\":true,\"data\":{\"status\":\"succeeded\",\"final\":\"a\\u001b[31mb SECRET\"}}", "SECRET")
	if !got.Succeeded || strings.ContainsRune(got.Text, 0x1b) || strings.Contains(got.Text, "SECRET") {
		t.Fatalf("answer = %+v", got)
	}
	if got := cuAnswer(strings.Repeat("x", 20000)); len([]rune(got.Text)) > cuAnswerCap+3 {
		t.Fatalf("answer not capped: %d", len(got.Text))
	}
}

func TestCuAnswerOnlySucceededCounts(t *testing.T) {
	for _, st := range []string{"waiting_approval", "paused", "failed", "stopped", "interrupted", ""} {
		if r := cuAnswer(`{"ok":true,"data":{"status":"` + st + `","final":null}}`); r.Succeeded {
			t.Fatalf("status %q counted as success", st)
		}
	}
	if cuAnswer("not json at all").Succeeded || cuAnswer("").Succeeded {
		t.Fatal("unparseable output counted as success")
	}
}

func TestComputerUseRunWaitingApprovalIsNotSuccess(t *testing.T) {
	h := newCUHarness(t)
	h.opts.Auto = true
	h.logs = `{"command":"run","ok":true,"data":{"status":"waiting_approval","final":null}}`
	if code := h.finish(h.runAsync(context.Background())); code != cuExitFailed {
		t.Fatalf("exit = %d, want failed", code)
	}
	if !strings.Contains(h.errw.String(), "waiting_approval") {
		t.Fatalf("status not reported: %q", h.errw.String())
	}
}

func TestComputerUseTypeAheadNeverApproves(t *testing.T) {
	old := cuPromptTimeout
	cuPromptTimeout = 300 * time.Millisecond
	t.Cleanup(func() { cuPromptTimeout = old })
	h := newCUHarness(t)
	go func() { _, _ = h.stdin.Write([]byte("y\n")) }() // typed before any question exists
	time.Sleep(50 * time.Millisecond)
	ch := h.runAsync(context.Background())
	if got := h.brokerCall("POST", "/computer/mouse/click"); got != http.StatusForbidden {
		t.Fatalf("act call after only type-ahead = %d, want 403", got)
	}
	// A late "y" after the timeout must not carry over to the next question either.
	go func() { _, _ = h.stdin.Write([]byte("y\n")) }()
	time.Sleep(50 * time.Millisecond)
	if got := h.brokerCall("POST", "/computer/mouse/click"); got != http.StatusForbidden {
		t.Fatalf("act call after a late answer = %d, want 403", got)
	}
	h.finish(ch)
}
