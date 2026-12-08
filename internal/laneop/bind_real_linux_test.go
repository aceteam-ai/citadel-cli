//go:build linux

package laneop

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests drive the real prover and the real Unix socket path. The tmux
// server is a scripted fake; the process tree, /proc reads, socket peer
// credentials and pidfds are all the kernel's.

const helperModeEnv = "LANEOP_BIND_HELPER"

// TestBindPeerHelper is the child half of the tests below. Run normally it
// does nothing.
func TestBindPeerHelper(t *testing.T) {
	mode := os.Getenv(helperModeEnv)
	if mode == "" {
		return
	}
	dir, out := os.Getenv("LANEOP_BIND_DIR"), os.Getenv("LANEOP_BIND_OUT")
	waitFor := func(name string) {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(os.Getenv(name)); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	switch mode {
	case "connect":
		reply, closer, err := DialBindTicket(context.Background(), dir)
		if err != nil {
			_ = os.WriteFile(out, []byte("error: "+err.Error()), 0600)
			return
		}
		raw, _ := json.Marshal(reply)
		_ = os.WriteFile(out, raw, 0600)
		waitFor("LANEOP_BIND_RELEASE")
		_ = closer.Close()
	case "retain":
		// Connect, hand the socket to a child that outlives this process,
		// then exit on request: the shape of a forked child that keeps the
		// connection after its parent is gone.
		conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: BindSocketPath(dir), Net: "unix"})
		if err != nil {
			os.Exit(2)
		}
		file, err := conn.File()
		if err != nil {
			os.Exit(2)
		}
		child := exec.Command("/bin/sh", "-c", `cat <&3 > "$LANEOP_BIND_OUT"; touch "$LANEOP_BIND_DONE"`)
		child.ExtraFiles = []*os.File{file}
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		waitFor("LANEOP_BIND_EXIT")
		os.Exit(0)
	}
}

// unavailable skips a real-path test locally but fails it when CI is set, so a
// green CI run proves these tests executed rather than skipped.
func unavailable(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatalf("real-path test cannot run in CI: "+format, args...)
	}
	t.Skipf(format, args...)
}

func requirePeerPIDFD(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("", "lb")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "s")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	_, pidfd, err := bindPeer(server, true)
	if errors.Is(err, errPeerPIDFDUnsupported) {
		unavailable(t, "kernel has no SO_PEERPIDFD")
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = syscall.Close(pidfd)
}

func requireProofEnvironment(t *testing.T) {
	t.Helper()
	if os.Getuid() == 0 {
		unavailable(t, "the bind proof refuses root")
	}
	for pid := os.Getpid(); pid > 1; {
		owner, ok := procOwner("/proc", pid)
		identity, identityOK := procIdentityAt(pid)
		if !ok || !identityOK {
			unavailable(t, "cannot read ancestor %d", pid)
		}
		if owner != uint32(os.Getuid()) {
			unavailable(t, "ancestor %d belongs to another user", pid)
		}
		pid = identity.parent
	}
	scope := filepath.Join(t.TempDir(), "ptrace_scope")
	if err := os.WriteFile(scope, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	saved := ptraceScopePath
	ptraceScopePath = scope
	t.Cleanup(func() { ptraceScopePath = saved })
}

type fixtureOptions struct {
	paneLabel    string // ACETEAM_SESSION_NAME in the pane root
	harnessLabel string // overrides the label in the harness, when set
	shape        string // "", "root-harness" or "nested-root-harness"
	leafBin      string
	leafArgs     string
	env          []string
}

// paneFixture is a real tree: pane root shell, a pinned "codex" executable (a
// copy of the shell) and a leaf process standing in for the bind command.
type paneFixture struct {
	root, harness, leaf int
	harnessPath         string
	targets             map[string][]installedHarness
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && convErr == nil && pid > 0 {
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

func startPaneFixture(t *testing.T, opts fixtureOptions) *paneFixture {
	t.Helper()
	dir := t.TempDir()
	shell, err := exec.LookPath("sh")
	if err != nil {
		unavailable(t, "no sh")
	}
	body, err := os.ReadFile(shell)
	if err != nil {
		unavailable(t, "cannot read sh")
	}
	harnessPath := filepath.Join(dir, "codex")
	if err := os.WriteFile(harnessPath, body, 0700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(harnessPath)
	if err != nil {
		t.Fatal(err)
	}
	targets := []installedHarness{{path: harnessPath, info: info}}
	if opts.leafBin == "" {
		sleep, lookErr := exec.LookPath("sleep")
		if lookErr != nil {
			unavailable(t, "no sleep")
		}
		opts.leafBin, opts.leafArgs = sleep, "60"
	}
	script := `if [ -n "$HLABEL" ]; then export ACETEAM_SESSION_NAME="$HLABEL"; fi
"$H" -c 'echo $$ > "$HP"; "$LEAFBIN" $LEAFARGS & echo $! > "$LEAF"; wait'; true`
	cmd := exec.Command("/bin/sh", "-c", script)
	switch opts.shape {
	case "root-harness":
		// The pane was started directly with the harness as its root process.
		cmd = exec.Command(harnessPath, "-c", `echo $$ > "$HP"; "$LEAFBIN" $LEAFARGS & echo $! > "$LEAF"; wait`)
	case "nested-root-harness":
		cmd = exec.Command(harnessPath, "-c", `echo $$ > "$HP"; "$H" -c '"$LEAFBIN" $LEAFARGS & echo $! > "$LEAF"; wait'; true`)
	case "wrapped-root-harness":
		// The pane root is a script of the same kind whose direct child is the
		// native harness. The pair counts as one harness.
		interpreterPath := filepath.Join(dir, "sh-wrapper")
		if err := os.WriteFile(interpreterPath, body, 0700); err != nil {
			t.Fatal(err)
		}
		interpreterInfo, err := os.Stat(interpreterPath)
		if err != nil {
			t.Fatal(err)
		}
		wrapperPath := filepath.Join(dir, "codex-wrapper")
		if err := os.WriteFile(wrapperPath, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		wrapperInfo, err := os.Stat(wrapperPath)
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, installedHarness{
			path: wrapperPath, info: wrapperInfo, interpreter: interpreterPath, interpreterInfo: interpreterInfo,
		})
		cmd = exec.Command(interpreterPath, wrapperPath)
	}
	env := []string{}
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "ACETEAM_SESSION_NAME=") {
			env = append(env, item)
		}
	}
	if opts.paneLabel != "" {
		env = append(env, "ACETEAM_SESSION_NAME="+opts.paneLabel)
	}
	env = append(env, "H="+harnessPath, "HP="+filepath.Join(dir, "harness.pid"), "LEAF="+filepath.Join(dir, "leaf.pid"),
		"LEAFBIN="+opts.leafBin, "LEAFARGS="+opts.leafArgs, "HLABEL="+opts.harnessLabel)
	cmd.Env = append(env, opts.env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	fx := &paneFixture{
		root: cmd.Process.Pid, harnessPath: harnessPath,
		harness: readPIDFile(t, filepath.Join(dir, "harness.pid")),
		leaf:    readPIDFile(t, filepath.Join(dir, "leaf.pid")),
		targets: map[string][]installedHarness{"codex": targets},
	}
	// The background child is the harness's fork until it execs the leaf.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		exe, err := os.Readlink("/proc/" + strconv.Itoa(fx.leaf) + "/exe")
		// A helper that already refused and exited is as started as it gets.
		if (err == nil && exe != harnessPath) || os.IsNotExist(err) {
			return fx
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("leaf did not start")
	return nil
}

type tmuxPane struct{ id, pid, session string }

// mutableTmux answers exactly the tmux calls the prover and the pane binding
// recheck make, and lets a test change the answers after a ticket exists.
type mutableTmux struct {
	mu        sync.Mutex
	serverPID string
	panes     []tmuxPane
}

func (m *mutableTmux) setServerPID(pid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serverPID = pid
}

func (m *mutableTmux) setPanePID(id, pid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.panes {
		if m.panes[i].id == id {
			m.panes[i].pid = pid
		}
	}
}

func (m *mutableTmux) exec(_ context.Context, _ []byte, args ...string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	join := strings.Join(args, " ")
	switch {
	case join == "list-panes -a -F #{pane_id}|#{pane_pid}|#{session_id}":
		var lines []string
		for _, p := range m.panes {
			lines = append(lines, p.id+"|"+p.pid+"|"+p.session)
		}
		return []byte(strings.Join(lines, "\n") + "\n"), nil
	case join == "list-panes -a -F #{pane_id}":
		var lines []string
		for _, p := range m.panes {
			lines = append(lines, p.id)
		}
		return []byte(strings.Join(lines, "\n") + "\n"), nil
	case join == "display-message -p #{pid}":
		return []byte(m.serverPID + "\n"), nil
	case len(args) == 5 && args[0] == "display-message" && args[1] == "-p" && args[2] == "-t":
		for _, p := range m.panes {
			if p.id != args[3] {
				continue
			}
			if args[4] == "#{pane_pid}" {
				return []byte(p.pid + "\n"), nil
			}
			return []byte(p.id + "|" + p.session + "|0|0|0|0|0\n"), nil
		}
	}
	return nil, ErrTmuxUnavailable
}

func newMutableTmux(serverPID string, panes ...tmuxPane) *mutableTmux {
	return &mutableTmux{serverPID: serverPID, panes: panes}
}

func scriptedTmux(serverPID string, panes ...tmuxPane) Exec {
	return newMutableTmux(serverPID, panes...).exec
}

func TestBindProverProvesRealProcessTree(t *testing.T) {
	requireProofEnvironment(t)
	ctx := context.Background()
	paneOf := func(fx *paneFixture) tmuxPane {
		return tmuxPane{id: "%7", pid: strconv.Itoa(fx.root), session: "$2"}
	}
	t.Run("one harness in one pane", func(t *testing.T) {
		fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
		facts, err := newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets)(ctx, fx.leaf)
		if err != nil {
			t.Fatalf("proof refused: %v", err)
		}
		identity, _ := procIdentityAt(fx.harness)
		want := BindFacts{
			Pane: "%7", PanePID: strconv.Itoa(fx.root), SessionID: "$2", TmuxServerPID: "4242",
			HarnessType: "codex", HarnessPID: strconv.Itoa(fx.harness), HarnessStart: identity.start, Label: "lane-a",
		}
		if facts != want {
			t.Fatalf("facts=%+v, want %+v", facts, want)
		}
	})
	refusals := map[string]func(t *testing.T) (func(context.Context, int) (BindFacts, error), int){
		"peer outside every pane": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
			return newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets), os.Getpid()
		},
		"two panes in the peer ancestry": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
			inner := tmuxPane{id: "%8", pid: strconv.Itoa(fx.harness), session: "$3"}
			return newBindProver(scriptedTmux("4242", paneOf(fx), inner), fx.targets), fx.leaf
		},
		"tmux restarted with a different pane process": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
			restarted := tmuxPane{id: "%7", pid: strconv.Itoa(fx.root + 100000), session: "$2"}
			return newBindProver(scriptedTmux("4243", restarted), fx.targets), fx.leaf
		},
		"peer reparented away from the pane": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
			if err := syscall.Kill(fx.harness, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if identity, ok := procIdentityAt(fx.leaf); ok && identity.parent != fx.harness {
					return newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets), fx.leaf
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("peer was never reparented")
			return nil, 0
		},
		"peer exited and its pid is gone": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
			if err := syscall.Kill(fx.leaf, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if _, ok := procIdentityAt(fx.leaf); !ok {
					return newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets), fx.leaf
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("peer never exited")
			return nil, 0
		},
		"harness overrides the lane label": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a", harnessLabel: "lane-b"})
			return newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets), fx.leaf
		},
		"pane root has no lane label": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{})
			return newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets), fx.leaf
		},
		"harness is not an installed one": func(t *testing.T) (func(context.Context, int) (BindFacts, error), int) {
			fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
			return newBindProver(scriptedTmux("4242", paneOf(fx)), map[string][]installedHarness{}), fx.leaf
		},
	}
	for name, setup := range refusals {
		t.Run(name, func(t *testing.T) {
			prove, peer := setup(t)
			if facts, err := prove(ctx, peer); !errors.Is(err, ErrBindTicket) || facts != (BindFacts{}) {
				t.Fatalf("facts=%+v err=%v, want a refusal", facts, err)
			}
		})
	}
	t.Run("pane root is the harness", func(t *testing.T) {
		fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a", shape: "root-harness"})
		if fx.root != fx.harness {
			t.Fatalf("fixture root %d is not the harness %d", fx.root, fx.harness)
		}
		facts, err := newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets)(ctx, fx.leaf)
		if err != nil || facts.HarnessPID != strconv.Itoa(fx.root) || facts.PanePID != strconv.Itoa(fx.root) || facts.Label != "lane-a" {
			t.Fatalf("facts=%+v err=%v", facts, err)
		}
	})
	t.Run("script wrapper pane root with a native harness child", func(t *testing.T) {
		fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a", shape: "wrapped-root-harness"})
		if fx.root == fx.harness {
			t.Fatalf("fixture root %d is the harness; want a wrapper parent", fx.root)
		}
		facts, err := newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets)(ctx, fx.leaf)
		if err != nil || facts.HarnessPID != strconv.Itoa(fx.harness) || facts.PanePID != strconv.Itoa(fx.root) || facts.Label != "lane-a" {
			t.Fatalf("facts=%+v err=%v", facts, err)
		}
	})
	t.Run("harness nested under a harness pane root", func(t *testing.T) {
		fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a", shape: "nested-root-harness"})
		if facts, err := newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets)(ctx, fx.leaf); !errors.Is(err, ErrBindTicket) || facts != (BindFacts{}) {
			t.Fatalf("nested harnesses accepted: facts=%+v err=%v", facts, err)
		}
	})
	t.Run("unsafe ptrace scope", func(t *testing.T) {
		fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
		if err := os.WriteFile(ptraceScopePath, []byte("0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := newBindProver(scriptedTmux("4242", paneOf(fx)), fx.targets)(ctx, fx.leaf); !errors.Is(err, ErrBindTicket) {
			t.Fatalf("ptrace_scope 0 accepted: %v", err)
		}
	})
}

// socketHarness runs ServeBindTickets with the real prover over a real tree.
type socketHarness struct {
	dir   string
	store *BindTickets
	done  chan error
	stop  context.CancelFunc
}

func startBindServer(t *testing.T, prove func(context.Context, int) (BindFacts, error)) *socketHarness {
	t.Helper()
	dir, err := os.MkdirTemp("", "lb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ctx, cancel := context.WithCancel(context.Background())
	h := &socketHarness{dir: dir, store: &BindTickets{}, done: make(chan error, 1), stop: cancel}
	go func() { h.done <- ServeBindTickets(ctx, dir, h.store, prove, t.Logf) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Error("bind socket did not stop")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Lstat(BindSocketPath(dir)); err == nil && info.Mode()&os.ModeSocket != 0 {
			return h
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("bind socket never appeared")
	return nil
}

func (h *socketHarness) pending() int {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	return len(h.store.pending)
}

func waitForFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
			return raw
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never written", path)
	return nil
}

func waitExists(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)
}

func helperEnv(h *socketHarness, outDir string, mode string) []string {
	return []string{
		helperModeEnv + "=" + mode, "LANEOP_BIND_DIR=" + h.dir,
		"LANEOP_BIND_OUT=" + filepath.Join(outDir, "out"),
		"LANEOP_BIND_RELEASE=" + filepath.Join(outDir, "release"),
		"LANEOP_BIND_EXIT=" + filepath.Join(outDir, "exit"),
		"LANEOP_BIND_DONE=" + filepath.Join(outDir, "done"),
	}
}

func helperOptions(env []string) fixtureOptions {
	return fixtureOptions{paneLabel: "lane-a", leafBin: os.Args[0], leafArgs: "-test.run=^TestBindPeerHelper$", env: env}
}

func TestBindSocketIssuesTicketToProvenProcessOnly(t *testing.T) {
	requireProofEnvironment(t)
	requirePeerPIDFD(t)
	t.Run("live peer in a pane gets one ticket", func(t *testing.T) {
		out := t.TempDir()
		// The fixture needs the socket path and the server needs the fixture's
		// targets, so the prover reads the fixture once it is published.
		var published atomic.Pointer[paneFixture]
		prove := func(ctx context.Context, pid int) (BindFacts, error) {
			deadline := time.Now().Add(5 * time.Second)
			for published.Load() == nil && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			fx := published.Load()
			if fx == nil {
				return BindFacts{}, ErrBindTicket
			}
			return newBindProver(scriptedTmux("4242", tmuxPane{id: "%7", pid: strconv.Itoa(fx.root), session: "$2"}), fx.targets)(ctx, pid)
		}
		server := startBindServer(t, prove)
		fx := startPaneFixture(t, helperOptions(helperEnv(server, out, "connect")))
		published.Store(fx)
		raw := waitForFile(t, filepath.Join(out, "out"))
		var reply BindSocketReply
		if err := json.Unmarshal(raw, &reply); err != nil || reply.Label != "lane-a" || len(reply.Ticket) != 32 {
			t.Fatalf("reply %q: %v", raw, err)
		}
		facts, err := server.store.Consume(context.Background(), reply.Ticket, "lane-a")
		if err != nil || facts.HarnessPID != strconv.Itoa(fx.harness) || facts.PanePID != strconv.Itoa(fx.root) || facts.Pane != "%7" {
			t.Fatalf("facts=%+v err=%v", facts, err)
		}
		if _, err := server.store.Consume(context.Background(), reply.Ticket, "lane-a"); err == nil {
			t.Fatal("ticket replay accepted")
		}
		if err := os.WriteFile(filepath.Join(out, "release"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("peer outside every pane gets nothing", func(t *testing.T) {
		out := t.TempDir()
		server := startBindServer(t, newBindProver(scriptedTmux("4242", tmuxPane{id: "%7", pid: "999999", session: "$2"}), nil))
		startPaneFixture(t, helperOptions(helperEnv(server, out, "connect")))
		if raw := waitForFile(t, filepath.Join(out, "out")); !strings.HasPrefix(string(raw), "error:") || server.pending() != 0 {
			t.Fatalf("reply %q pending=%d", raw, server.pending())
		}
	})
}

func TestBindSocketRefusesKernelWithoutPeerPIDFD(t *testing.T) {
	requireProofEnvironment(t)
	saved := peerPIDFDOption
	peerPIDFDOption = func(int) (int, error) { return -1, unix.ENOPROTOOPT }
	t.Cleanup(func() { peerPIDFDOption = saved })
	out := t.TempDir()
	var proved atomic.Bool
	server := startBindServer(t, func(context.Context, int) (BindFacts, error) {
		proved.Store(true)
		return sampleBindFacts(), nil
	})
	startPaneFixture(t, helperOptions(helperEnv(server, out, "connect")))
	raw := string(waitForFile(t, filepath.Join(out, "out")))
	if !strings.HasPrefix(raw, "error:") || !strings.Contains(raw, "SO_PEERPIDFD") {
		t.Fatalf("refusal did not name the missing pidfd: %q", raw)
	}
	if proved.Load() || server.pending() != 0 {
		t.Fatalf("proof ran or ticket issued without a pidfd: proved=%v pending=%d", proved.Load(), server.pending())
	}
}

func TestBindSocketRefusesPeerThatExitsLeavingSocketBehind(t *testing.T) {
	requireProofEnvironment(t)
	requirePeerPIDFD(t)
	out := t.TempDir()
	exitFile := filepath.Join(out, "exit")
	reaped := make(chan struct{})
	server := startBindServer(t, func(ctx context.Context, pid int) (BindFacts, error) {
		// The connecting process dies while the proof runs. A forked child
		// keeps the socket open, and its pid is free to be reused.
		if err := os.WriteFile(exitFile, nil, 0600); err != nil {
			return BindFacts{}, err
		}
		select {
		case <-reaped:
		case <-time.After(10 * time.Second):
		}
		return sampleBindFacts(), nil
	})
	cmd := exec.Command(os.Args[0], "-test.run=^TestBindPeerHelper$")
	cmd.Env = append(os.Environ(), helperEnv(server, out, "retain")...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = cmd.Wait()
		close(reaped)
	}()
	waitExists(t, filepath.Join(out, "done"))
	if raw, _ := os.ReadFile(filepath.Join(out, "out")); len(raw) != 0 {
		t.Fatalf("the surviving child received %q", raw)
	}
	if server.pending() != 0 {
		t.Fatal("a ticket was issued for a peer that no longer exists")
	}
}

func TestParseProcState(t *testing.T) {
	for raw, want := range map[string]byte{
		"12 (sleep) S 1 2 3": 'S', "12 (a) b) Z 1 2": 'Z', "12 (x) R 1": 'R',
	} {
		if got, ok := parseProcState([]byte(raw)); !ok || got != want {
			t.Errorf("%q: state=%c ok=%v, want %c", raw, got, ok, want)
		}
	}
	if _, ok := parseProcState([]byte("garbage")); ok {
		t.Error("garbage parsed")
	}
	if state, ok := procStateAt(os.Getpid()); !ok || state == 'Z' {
		t.Errorf("own state=%c ok=%v", state, ok)
	}
}

// consumeCase issues a real ticket over the real socket to a peer that keeps
// its connection open, changes something about the world, and then consumes.
type consumeCase struct {
	name string
	// stubProof replaces the real prover, so only the peer identity
	// comparison can catch the change.
	stubProof bool
	change    func(t *testing.T, fx *paneFixture, tmux *mutableTmux)
	refused   bool
}

func killAndWait(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if state, ok := procStateAt(pid); !ok || state == 'Z' || state == 'X' {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("process %d did not die", pid)
}

func TestBindTicketConsumeRechecksTheWorldAfterIssue(t *testing.T) {
	requireProofEnvironment(t)
	requirePeerPIDFD(t)
	cases := []consumeCase{
		{name: "nothing changed", refused: false, change: func(*testing.T, *paneFixture, *mutableTmux) {}},
		{name: "peer exits", refused: true, change: func(t *testing.T, fx *paneFixture, _ *mutableTmux) { killAndWait(t, fx.leaf) }},
		{name: "tmux pane process replaced", refused: true, change: func(_ *testing.T, fx *paneFixture, tm *mutableTmux) {
			tm.setPanePID("%7", strconv.Itoa(fx.root+100000))
		}},
		{name: "tmux server restarted", refused: true, change: func(_ *testing.T, _ *paneFixture, tm *mutableTmux) { tm.setServerPID("4243") }},
		{name: "harness replaced and peer reparented", refused: true, change: func(t *testing.T, fx *paneFixture, _ *mutableTmux) {
			if err := syscall.Kill(fx.harness, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if identity, ok := procIdentityAt(fx.leaf); ok && identity.parent != fx.harness {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatal("peer was never reparented")
		}},
		{name: "peer identity changed under a proof that still passes", stubProof: true, refused: true, change: func(t *testing.T, fx *paneFixture, _ *mutableTmux) {
			if err := syscall.Kill(fx.harness, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if identity, ok := procIdentityAt(fx.leaf); ok && identity.parent != fx.harness {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatal("peer was never reparented")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			tmux := newMutableTmux("4242")
			var published atomic.Pointer[paneFixture]
			var real func(context.Context, int) (BindFacts, error)
			prove := func(ctx context.Context, pid int) (BindFacts, error) {
				deadline := time.Now().Add(5 * time.Second)
				for published.Load() == nil && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				fx := published.Load()
				if fx == nil {
					return BindFacts{}, ErrBindTicket
				}
				if tc.stubProof {
					return BindFacts{
						Pane: "%7", PanePID: strconv.Itoa(fx.root), SessionID: "$2", TmuxServerPID: "4242",
						HarnessType: "codex", HarnessPID: strconv.Itoa(fx.harness), HarnessStart: "91234", Label: "lane-a",
					}, nil
				}
				return real(ctx, pid)
			}
			server := startBindServer(t, prove)
			fx := startPaneFixture(t, helperOptions(helperEnv(server, out, "connect")))
			tmux.panes = []tmuxPane{{id: "%7", pid: strconv.Itoa(fx.root), session: "$2"}}
			real = newBindProver(tmux.exec, fx.targets)
			published.Store(fx)
			var reply BindSocketReply
			if err := json.Unmarshal(waitForFile(t, filepath.Join(out, "out")), &reply); err != nil || len(reply.Ticket) != 32 {
				t.Fatalf("no ticket issued: %v", err)
			}
			tc.change(t, fx, tmux)
			_, err := server.store.Consume(context.Background(), reply.Ticket, "lane-a")
			if tc.refused && err == nil {
				t.Fatal("ticket consumed after the process or pane changed")
			}
			if !tc.refused && err != nil {
				t.Fatalf("unchanged world refused: %v", err)
			}
			if _, replay := server.store.Consume(context.Background(), reply.Ticket, "lane-a"); replay == nil {
				t.Fatal("ticket usable twice")
			}
		})
	}
}

func TestPeerHoldNeverSignalsAfterClose(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	fd, err := unix.Dup(int(read.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	var probes atomic.Int32
	hold := &peerHold{pidfd: fd, pid: os.Getpid(), probe: func(int, int) bool {
		probes.Add(1)
		return true
	}}
	// While open, alive has to ask the probe.
	if !hold.alive() {
		t.Fatal("open hold reported not alive")
	}
	if probes.Load() != 1 {
		t.Fatalf("alive probed the pidfd %d time(s) while open, want 1", probes.Load())
	}
	hold.close()
	hold.close() // idempotent, never closes the number twice
	// The closed flag has to answer, not a syscall on a descriptor number
	// that may already belong to someone else.
	if hold.alive() {
		t.Fatal("closed hold reported alive")
	}
	if probes.Load() != 1 {
		t.Fatalf("alive probed the pidfd %d more time(s) after close", probes.Load()-1)
	}
	if err := unix.Fstat(fd, &unix.Stat_t{}); err == nil {
		t.Fatal("pidfd still open after close")
	}
	var released atomic.Int32
	store := &BindTickets{}
	ticket, err := store.IssueWithRelease(sampleBindFacts(), func() bool { return true }, func(context.Context) bool { return true }, func() { released.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Consume(context.Background(), ticket, "lane-a"); err != nil || released.Load() != 1 {
		t.Fatalf("consume err=%v released=%d", err, released.Load())
	}
}
