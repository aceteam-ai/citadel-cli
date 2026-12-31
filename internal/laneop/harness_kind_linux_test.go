//go:build linux

package laneop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// kindProc is a real process whose executable the test controls.
type kindProc struct {
	pid      int
	cmd      *exec.Cmd
	identity BoundIdentity
}

func copySh(t *testing.T, path string) {
	t.Helper()
	shell, err := exec.LookPath("sh")
	if err != nil {
		unavailable(t, "no sh")
	}
	body, err := os.ReadFile(shell)
	if err != nil {
		unavailable(t, "cannot read sh")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o700); err != nil {
		t.Fatal(err)
	}
}

func startKindProc(t *testing.T, name string, args ...string) kindProc {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	waitForImage(t, cmd.Process.Pid, cmd.Path, cmd.Args)
	identity, ok := procIdentityAt(cmd.Process.Pid)
	if !ok {
		t.Fatal("no process identity")
	}
	return kindProc{pid: cmd.Process.Pid, cmd: cmd, identity: BoundIdentity{HarnessPID: strconv.Itoa(cmd.Process.Pid), HarnessStart: identity.start}}
}

// waitForImage waits until /proc shows pid running exe with exactly argv,
// owned by this user. cmd.Start can return before the child's execve is
// visible there: /proc/<pid>/exe and cmdline may still name the forked test
// binary, and for a moment the new image is not yet dumpable, so /proc/<pid>
// is owned by root. A resolve in that window identifies nothing, which made
// TestSendKindRecordRefusesAnExecIntoAnotherImage fail "before the exec" now
// and then (issue #2601). The argv in cmdline is written last of the three,
// so seeing it with the right exe and owner means the exec has finished.
func waitForImage(t *testing.T, pid int, exe string, argv []string) {
	t.Helper()
	want, err := filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	proc := "/proc/" + strconv.Itoa(pid)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		owner, ok := procOwner("/proc", pid)
		got, exeErr := os.Readlink(proc + "/exe")
		cmdline, cmdErr := os.ReadFile(proc + "/cmdline")
		if ok && owner == uid && exeErr == nil && got == want && cmdErr == nil &&
			string(cmdline) == strings.Join(argv, "\x00")+"\x00" {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("process %d never finished its exec of %s", pid, exe)
}

func nativeTarget(t *testing.T, path string) installedHarness {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return installedHarness{path: path, info: info}
}

func scriptTarget(t *testing.T, script, interpreter string) installedHarness {
	t.Helper()
	target := nativeTarget(t, script)
	target.interpreter = interpreter
	info, err := os.Stat(interpreter)
	if err != nil {
		t.Fatal(err)
	}
	target.interpreterInfo = info
	return target
}

func testKindResolver(startup, repin map[string][]installedHarness, dir string) *kindResolver {
	r := &kindResolver{startup: startup, identityAt: procIdentityAt, store: newKindStore(dir)}
	if repin != nil {
		r.repin = func() map[string][]installedHarness { return repin }
	}
	return r
}

func TestSendHarnessKindResolverOnRealProcessTree(t *testing.T) {
	requireProofEnvironment(t)
	ctx := context.Background()
	fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
	identity, ok := procIdentityAt(fx.harness)
	if !ok {
		t.Fatal("no harness identity")
	}
	bound := BoundIdentity{TmuxServerPID: "4242", HarnessPID: strconv.Itoa(fx.harness), HarnessStart: identity.start}
	pinned := fx.targets["codex"]
	other := otherInstall(t, pinned[0])

	for _, kind := range []string{"qwen", "codex", "claude-code"} {
		if got := testKindResolver(map[string][]installedHarness{kind: pinned}, nil, "").resolve(ctx, bound); got != kind {
			t.Fatalf("pinned as %s, resolved %q", kind, got)
		}
	}
	t.Run("a process that matches no pinned install has no kind", func(t *testing.T) {
		if got := testKindResolver(map[string][]installedHarness{"qwen": {other}}, nil, "").resolve(ctx, bound); got != "" {
			t.Fatalf("a different executable resolved as %q", got)
		}
		if got := testKindResolver(map[string][]installedHarness{"qwen": nil}, nil, "").resolve(ctx, bound); got != "" {
			t.Fatalf("an uninstalled kind resolved as %q", got)
		}
	})
	t.Run("a process matching two kinds has no kind", func(t *testing.T) {
		both := map[string][]installedHarness{"qwen": pinned, "codex": pinned}
		if got := testKindResolver(both, nil, "").resolve(ctx, bound); got != "" {
			t.Fatalf("ambiguous process resolved as %q", got)
		}
		// The ambiguity check spans the startup pins and the fresh ones.
		if got := testKindResolver(map[string][]installedHarness{"codex": pinned}, map[string][]installedHarness{"qwen": pinned}, "").resolve(ctx, bound); got != "" {
			t.Fatalf("a kind that differs between the two pin sets resolved as %q", got)
		}
	})
	t.Run("a stale or malformed identity has no kind", func(t *testing.T) {
		resolver := testKindResolver(map[string][]installedHarness{"qwen": pinned}, nil, "")
		restarted := bound
		restarted.HarnessStart = "1" + bound.HarnessStart
		malformed := bound
		malformed.HarnessPID = "0"
		for name, id := range map[string]BoundIdentity{"restarted": restarted, "malformed": malformed, "zero": {}} {
			if got := resolver.resolve(ctx, id); got != "" {
				t.Fatalf("%s identity resolved as %q", name, got)
			}
		}
	})
}

// The identity is read again after the scan: a process that changes while it
// is being identified is not given a kind.
func TestSendHarnessKindRechecksIdentityAfterTheScan(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "claude")
	copySh(t, node)
	proc := startKindProc(t, node, "-c", "sleep 300 & wait")
	pins := map[string][]installedHarness{"claude-code": {nativeTarget(t, node)}}
	var changed atomic.Bool
	resolver := testKindResolver(pins, nil, "")
	resolver.identityAt = func(pid int) (procIdentity, bool) {
		identity, ok := procIdentityAt(pid)
		if changed.Load() {
			identity.parent++
		}
		return identity, ok
	}
	// The pin lookup runs between the two identity reads.
	resolver.repin = func() map[string][]installedHarness { changed.Store(true); return pins }
	if got := resolver.resolve(context.Background(), proc.identity); got != "" {
		t.Fatalf("a process that changed during the scan resolved as %q", got)
	}
	changed.Store(false)
	resolver.repin = func() map[string][]installedHarness { return pins }
	if got := resolver.resolve(context.Background(), proc.identity); got != "claude-code" {
		t.Fatalf("control: stable process resolved as %q", got)
	}
}

// A script entrypoint is replaced in place by an update while the old process
// keeps running. The old script is gone from its path, so only the installs as
// they are now identify it; the startup pins alone refuse.
func TestSendKindAfterScriptReplacedInPlace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	node, script := filepath.Join(dir, "node"), filepath.Join(dir, "cli.js")
	copySh(t, node)
	if err := os.WriteFile(script, []byte("sleep 300 & wait\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	proc := startKindProc(t, node, script)
	startup := map[string][]installedHarness{"claude-code": {scriptTarget(t, script, node)}}
	if got := testKindResolver(startup, nil, "").resolve(ctx, proc.identity); got != "claude-code" {
		t.Fatalf("before the update: %q", got)
	}
	replacement := script + ".new"
	if err := os.WriteFile(replacement, []byte("sleep 300 & wait # v2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, script); err != nil {
		t.Fatal(err)
	}
	fresh := map[string][]installedHarness{"claude-code": {scriptTarget(t, script, node)}}

	if got := testKindResolver(startup, nil, "").resolve(ctx, proc.identity); got != "" {
		t.Fatalf("the stale startup pin alone resolved %q", got)
	}
	t.Run("the installs as they are now identify it without a restart", func(t *testing.T) {
		if got := testKindResolver(startup, fresh, "").resolve(ctx, proc.identity); got != "claude-code" {
			t.Fatalf("after the update: %q", got)
		}
	})
	t.Run("a restarted worker pins the new script", func(t *testing.T) {
		if got := testKindResolver(fresh, nil, "").resolve(ctx, proc.identity); got != "claude-code" {
			t.Fatalf("after the restart: %q", got)
		}
	})
}

// A versioned install: a launcher symlink is repointed to a new version and
// the old version is removed while the old process keeps running. The recorded
// identification is what keeps the lane sending.
func TestSendKindAfterVersionedLauncherRepointed(t *testing.T) {
	ctx := context.Background()
	dir, ledger := t.TempDir(), t.TempDir()
	v1, v2 := filepath.Join(dir, "versions", "1", "claude"), filepath.Join(dir, "versions", "2", "claude")
	launcher := filepath.Join(dir, "bin", "claude")
	copySh(t, v1)
	copySh(t, v2)
	if err := os.MkdirAll(filepath.Dir(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, launcher); err != nil {
		t.Fatal(err)
	}
	proc := startKindProc(t, launcher, "-c", "sleep 300 & wait")
	pinsV1 := map[string][]installedHarness{"claude-code": {nativeTarget(t, v1)}}
	// One long-lived worker with no persistence: only its in-memory record.
	running := testKindResolver(pinsV1, nil, "")
	if got := running.resolve(ctx, proc.identity); got != "claude-code" {
		t.Fatalf("before the update: %q", got)
	}
	if got := testKindResolver(pinsV1, nil, ledger).resolve(ctx, proc.identity); got != "claude-code" {
		t.Fatalf("before the update, persisting: %q", got)
	}
	info, err := os.Stat(filepath.Join(ledger, harnessKindsFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record file: %v %v", info, err)
	}

	// Update: repoint the launcher, then garbage-collect the old version.
	if err := os.Remove(launcher); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v2, launcher); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(v1)); err != nil {
		t.Fatal(err)
	}
	pinsV2 := map[string][]installedHarness{"claude-code": {nativeTarget(t, v2)}}

	t.Run("the same worker keeps sending without a restart", func(t *testing.T) {
		running.repin = func() map[string][]installedHarness { return pinsV2 }
		if got := running.resolve(ctx, proc.identity); got != "claude-code" {
			t.Fatalf("after the update: %q", got)
		}
	})
	t.Run("a restarted worker keeps sending from the persisted record", func(t *testing.T) {
		if got := testKindResolver(pinsV2, pinsV2, ledger).resolve(ctx, proc.identity); got != "claude-code" {
			t.Fatalf("after the restart: %q", got)
		}
	})
	t.Run("a process never identified before its version vanished refuses", func(t *testing.T) {
		if got := testKindResolver(pinsV2, pinsV2, t.TempDir()).resolve(ctx, proc.identity); got != "" {
			t.Fatalf("an unrecorded process on a removed version resolved %q", got)
		}
	})
	t.Run("a damaged record file is a miss, not a refusal of its own", func(t *testing.T) {
		damaged := t.TempDir()
		if err := os.WriteFile(filepath.Join(damaged, harnessKindsFileName), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := testKindResolver(pinsV2, pinsV2, damaged).resolve(ctx, proc.identity); got != "" {
			t.Fatalf("damaged file resolved %q", got)
		}
	})
}

// A harness the bind proof identifies is recorded, so a lane bound before its
// harness updates keeps sending after the old version is removed.
func TestBindRecordsTheProvenHarnessKind(t *testing.T) {
	ctx := context.Background()
	dir, ledger := t.TempDir(), t.TempDir()
	v1 := filepath.Join(dir, "versions", "1", "codex")
	copySh(t, v1)
	proc := startKindProc(t, v1, "-c", "sleep 300 & wait")
	pins := map[string][]installedHarness{"codex": {nativeTarget(t, v1)}}
	prove := func(context.Context, int) (BindFacts, error) {
		return BindFacts{HarnessType: "codex", HarnessPID: proc.identity.HarnessPID, HarnessStart: proc.identity.HarnessStart}, nil
	}
	if _, err := recordKinds(prove, testKindResolver(pins, nil, ledger).resolve)(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(v1)); err != nil {
		t.Fatal(err)
	}
	if got := testKindResolver(nil, nil, ledger).resolve(ctx, proc.identity); got != "codex" {
		t.Fatalf("a lane bound before the update resolved %q", got)
	}
}

// A record accepts only the incarnation it was made for. An exec keeps the pid
// and start time, so the executable and script are compared too.
func TestSendKindRecordRefusesAnExecIntoAnotherImage(t *testing.T) {
	ctx := context.Background()
	t.Run("another executable", func(t *testing.T) {
		dir := t.TempDir()
		a, b, fifo := filepath.Join(dir, "codex"), filepath.Join(dir, "other"), filepath.Join(dir, "go")
		copySh(t, a)
		copySh(t, b)
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		proc := startKindProc(t, a, "-c", `read _ < "$1"; exec "$2" -c "sleep 300 & wait"`, "x", fifo, b)
		pins := map[string][]installedHarness{"codex": {nativeTarget(t, a)}}
		resolver := testKindResolver(pins, pins, t.TempDir())
		if got := resolver.resolve(ctx, proc.identity); got != "codex" {
			t.Fatalf("before the exec: %q", got)
		}
		if err := os.WriteFile(fifo, []byte("go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForImage(t, proc.pid, b, []string{b, "-c", "sleep 300 & wait"})
		if got := resolver.resolve(ctx, proc.identity); got != "" {
			t.Fatalf("a process that exec'd into another executable kept kind %q", got)
		}
	})
	t.Run("another script", func(t *testing.T) {
		dir := t.TempDir()
		node, script, other, fifo := filepath.Join(dir, "node"), filepath.Join(dir, "cli.js"), filepath.Join(dir, "other.js"), filepath.Join(dir, "go")
		copySh(t, node)
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(script, []byte(`read _ < "`+fifo+`"; exec "`+node+`" "`+other+`"`+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(other, []byte("sleep 300 & wait\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		proc := startKindProc(t, node, script)
		pins := map[string][]installedHarness{"claude-code": {scriptTarget(t, script, node)}}
		resolver := testKindResolver(pins, pins, t.TempDir())
		if got := resolver.resolve(ctx, proc.identity); got != "claude-code" {
			t.Fatalf("before the exec: %q", got)
		}
		if err := os.WriteFile(fifo, []byte("go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitForImage(t, proc.pid, node, []string{node, other})
		if got := resolver.resolve(ctx, proc.identity); got != "" {
			t.Fatalf("a process that exec'd into another script kept kind %q", got)
		}
	})
}

func TestSendKindRecordsArePrunedWithTheirProcess(t *testing.T) {
	dir, ledger := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "codex")
	copySh(t, path)
	pins := map[string][]installedHarness{"codex": {nativeTarget(t, path)}}
	gone := startKindProc(t, path, "-c", "sleep 300 & wait")
	live := startKindProc(t, path, "-c", "sleep 300 & wait")
	resolver := testKindResolver(pins, nil, ledger)
	if resolver.resolve(context.Background(), gone.identity) != "codex" {
		t.Fatal("first process not identified")
	}
	_ = syscall.Kill(-gone.pid, syscall.SIGKILL)
	_ = gone.cmd.Wait()
	if resolver.resolve(context.Background(), live.identity) != "codex" {
		t.Fatal("second process not identified")
	}
	var pids []string
	for _, record := range newKindStore(ledger).readFile() {
		pids = append(pids, record.PID)
	}
	if len(pids) != 1 || pids[0] != live.identity.HarnessPID {
		t.Fatalf("records %v, want only the live process %s", pids, live.identity.HarnessPID)
	}
}
