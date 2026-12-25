//go:build linux

package jobs

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

// requireShellContainment pins the real cgroup containment for one test. A
// machine without a delegated cgroup skips; CI runs these as root with
// CITADEL_REQUIRE_SHELL_CONTAINMENT set, where a skip would hide a regression.
func requireShellContainment(t *testing.T) {
	t.Helper()
	c, err := openShellContainment()
	if err != nil {
		if os.Getenv("CITADEL_REQUIRE_SHELL_CONTAINMENT") != "" {
			t.Fatalf("shell containment is required here: %v", err)
		}
		t.Skipf("no shell containment on this machine: %v", err)
	}
	if err := c.close(); err != nil {
		t.Fatalf("close unused containment: %v", err)
	}
	orig := newShellContainment
	newShellContainment = openShellContainment
	t.Cleanup(func() { newShellContainment = orig })
}

// escapeCommand starts a child in a new session and one orphaned by a double
// fork, both with their output closed, and records their pids.
func escapeCommand(dir string) string {
	child := func(name string) string {
		return "setsid sh -c 'echo $$ > " + dir + "/" + name + ".tmp; mv " + dir + "/" + name + ".tmp " + dir + "/" + name +
			"; exec sleep 300' </dev/null >/dev/null 2>&1 &"
	}
	return child("session") + " (" + child("orphan") + " ) ; " +
		"while [ ! -e " + dir + "/session ] || [ ! -e " + dir + "/orphan ]; do sleep 0.05; done; "
}

func escapedPIDs(t *testing.T, dir string) []int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var pids []int
	for _, name := range []string{"session", "orphan"} {
		for {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err == nil {
				pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
				if err != nil {
					t.Fatal(err)
				}
				pids = append(pids, pid)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s child did not start", name)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return pids
}

func assertProcessesGone(t *testing.T, pids []int) {
	t.Helper()
	for _, pid := range pids {
		// An unreaped zombie still answers signal 0, so read its state.
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			continue
		}
		if fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:])); fields[0] != "Z" && fields[0] != "X" {
			t.Errorf("process %d still runs in state %s", pid, fields[0])
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func TestShellContainment_NothingSurvivesTheJob(t *testing.T) {
	requireShellContainment(t)
	for _, tc := range []struct {
		name, tail string
		stop       func(enabled *atomic.Bool, cancel context.CancelFunc)
		reason     string
	}{
		{"revoked", "sleep 300", func(e *atomic.Bool, _ context.CancelFunc) { e.Store(false) }, ReasonPermissionRevoked},
		{"cancelled", "sleep 300", func(_ *atomic.Bool, c context.CancelFunc) { c() }, ""},
		{"finished", "echo done", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var enabled atomic.Bool
			enabled.Store(true)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := &ShellCommandHandler{Enabled: enabled.Load, HasPasscode: passcodeIsSet, VerifyPasscode: allowPasscode}
			type result struct {
				out []byte
				err error
			}
			done := make(chan result, 1)
			go func() {
				out, err := h.Execute(JobContext{Ctx: ctx}, &nexus.Job{ID: "contain", Type: "SHELL_COMMAND",
					Payload: map[string]string{"command": escapeCommand(dir) + tc.tail}})
				done <- result{out, err}
			}()
			pids := escapedPIDs(t, dir)
			if tc.stop != nil {
				tc.stop(&enabled, cancel)
			}
			var got result
			select {
			case got = <-done:
			case <-time.After(60 * time.Second):
				t.Fatal("job did not end")
			}
			assertProcessesGone(t, pids)
			switch {
			case tc.reason != "":
				if r := refusalReason(t, got.err); r != tc.reason {
					t.Fatalf("reason = %q, want %q", r, tc.reason)
				}
			case tc.stop != nil:
				if got.err == nil {
					t.Fatal("cancelled job reported success")
				}
			case got.err != nil || string(got.out) != "done\n":
				t.Fatalf("finished job = %q, %v", got.out, got.err)
			}
		})
	}
}

// A revoke while only a background child still holds the output pipe is not
// seen by exec, which stops watching once the shell exits.
func TestShellContainment_RevokeDuringOutputDrain(t *testing.T) {
	requireShellContainment(t)
	dir := t.TempDir()
	var enabled atomic.Bool
	enabled.Store(true)
	h := &ShellCommandHandler{Enabled: enabled.Load, HasPasscode: passcodeIsSet, VerifyPasscode: allowPasscode}
	done := make(chan error, 1)
	go func() {
		_, err := runShell(t, h, "setsid sleep 300 & echo $! > "+dir+"/pid.tmp; mv "+dir+"/pid.tmp "+dir+"/session; cp "+dir+"/session "+dir+"/orphan")
		done <- err
	}()
	pids := escapedPIDs(t, dir)
	enabled.Store(false)
	select {
	case err := <-done:
		if r := refusalReason(t, err); r != ReasonPermissionRevoked {
			t.Fatalf("reason = %q, want %q", r, ReasonPermissionRevoked)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("job did not end")
	}
	assertProcessesGone(t, pids)
}

func TestShellContainment_RemovesNestedCgroups(t *testing.T) {
	requireShellContainment(t)
	c, err := openShellContainment()
	if err != nil {
		t.Fatal(err)
	}
	path := c.(*shellCgroup).path
	if err := os.MkdirAll(filepath.Join(path, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("job cgroup was left behind: %v", err)
	}
	if err := c.kill(); err != nil {
		t.Fatalf("kill after close: %v", err)
	}
}

func TestOpenShellCgroupRefusesWhatItCannotContain(t *testing.T) {
	root := t.TempDir() // an ordinary directory: no cgroup.kill appears in a new child
	if err := os.WriteFile(filepath.Join(root, "cgroup.procs"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "undelegated"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, self := range map[string]string{
		"cgroup v1 only":        "4:memory:/system.slice/citadel.service\n",
		"outside the namespace": "0::/../../other\n",
		"no process list":       "0::/undelegated\n",
		"no cgroup.kill":        "0::/\n",
		"unreadable":            "",
	} {
		if c, err := openShellCgroup(root, self); err == nil {
			t.Errorf("%s: got containment %q, want refusal", name, c.path)
		}
	}
	left, err := filepath.Glob(filepath.Join(root, "citadel-shell-*"))
	if err != nil || len(left) != 0 {
		t.Fatalf("refusal left directories behind: %v, %v", left, err)
	}
}
