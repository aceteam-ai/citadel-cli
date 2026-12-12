//go:build !windows

package cmd

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	streamserve "github.com/aceteam-ai/citadel-cli/internal/stream/serve"
)

func runStreamsPermission(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	c := newPermissionStreamsCommand(func() string { return dir })
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func TestStreamsPermissionIsOffByDefaultAndLocallyToggled(t *testing.T) {
	dir := t.TempDir()
	if streamsAllowedIn(dir) {
		t.Fatal("Streams on without any permission file")
	}
	if _, err := runStreamsPermission(t, dir, "enable"); err != nil {
		t.Fatal(err)
	}
	if !streamsAllowedIn(dir) {
		t.Fatal("enable did not turn Streams on")
	}
	// The whole-policy Control Center save must not undo a local enable.
	if err := savePermissionsChecked(dir, config.DefaultPermissions()); err != nil {
		t.Fatal(err)
	}
	if !streamsAllowedIn(dir) {
		t.Fatal("a stale Control Center save dropped Streams")
	}
	if _, err := runStreamsPermission(t, dir, "disable"); err != nil {
		t.Fatal(err)
	}
	if streamsAllowedIn(dir) {
		t.Fatal("disable did not turn Streams off")
	}
	if err := os.WriteFile(filepath.Join(dir, "permissions.yaml"), []byte("streams: true\nfiles: [broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if streamsAllowedIn(dir) {
		t.Fatal("a damaged permissions file allowed Streams")
	}
}

func TestStreamsPermissionRefusedOnSetupPosturePC(t *testing.T) {
	dir := t.TempDir()
	p := config.DefaultPermissions()
	p.SetupPosture = config.SetupPostureCobrowseOnly
	p.Streams = true
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	if streamsAllowedIn(dir) {
		t.Fatal("Streams allowed on a co-browse-only PC")
	}
	if _, err := runStreamsPermission(t, dir, "enable"); err == nil {
		t.Fatal("enable accepted on a co-browse-only PC")
	}
}

func TestStreamsAllowlistEditsValidateAndPersist(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range [][]string{{"allow-path", "relative/path"}, {"allow-path", "/var/log/../etc"}, {"allow-bind", "not-an-ip"}, {"allow-source", "10.0.0.1"}, {"bogus", "x"}, {"enable", "x"}} {
		if _, err := runStreamsPermission(t, dir, bad...); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	for _, good := range [][]string{{"allow-path", "/var/log/synthetic/"}, {"allow-path", "/var/log/synthetic/"}, {"allow-bind", "192.0.2.10"}, {"allow-source", "192.0.2.0/24"}} {
		if _, err := runStreamsPermission(t, dir, good...); err != nil {
			t.Fatalf("%v: %v", good, err)
		}
	}
	s, err := config.LoadStreamSettingsStrict(dir)
	if err != nil || len(s.AllowedPaths) != 1 || s.SyslogBinds[0] != "192.0.2.10" || s.SyslogSources[0] != "192.0.2.0/24" {
		t.Fatalf("settings not saved: %+v %v", s, err)
	}
	if _, err := runStreamsPermission(t, dir, "remove-path", "/var/log/synthetic/"); err != nil {
		t.Fatal(err)
	}
	out, err := runStreamsPermission(t, dir, "status")
	if err != nil || !strings.Contains(out, "Streams: "+enabledLabel(false)) || !strings.Contains(out, "Allowed paths: none") {
		t.Fatalf("status: %q %v", out, err)
	}
}

func TestStreamServeRefusesWhileStreamsIsOff(t *testing.T) {
	err := runStreamServe(context.Background(), t.TempDir(), streamserve.Identity{}, false)
	if err == nil || !strings.Contains(err.Error(), "Streams permission is off") {
		t.Fatalf("serve ran with Streams off: %v", err)
	}
}

func TestStreamSupervisorStopsTheHostWithinOneCheck(t *testing.T) {
	var want atomic.Bool
	want.Store(true)
	var started atomic.Int32
	interval := 100 * time.Millisecond
	pidFile := filepath.Join(t.TempDir(), "pid")
	s := &streamSupervisor{
		interval:  interval,
		stopGrace: 2 * time.Second,
		want:      want.Load,
		command: func() *exec.Cmd {
			started.Add(1)
			return exec.Command("sh", "-c", `echo $$ > "$1"; exec sleep 60`, "sh", pidFile)
		},
		logf: func(string, ...any) {},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.run(ctx); close(done) }()
	var pid int
	waitUntil(t, 2*time.Second, func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil || !bytes.HasSuffix(data, []byte("\n")) {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	})
	want.Store(false)
	off := time.Now()
	waitUntil(t, 3*time.Second, func() bool { return syscall.Kill(pid, 0) != nil })
	if took := time.Since(off); took > interval+time.Second {
		t.Fatalf("host stopped %s after Streams was disabled", took)
	}
	time.Sleep(3 * interval)
	if started.Load() != 1 {
		t.Fatalf("supervisor restarted a host Streams no longer allows: %d starts", started.Load())
	}
	cancel()
	<-done
}

func TestStreamSupervisorRestartsAnExitedHostWithBackoff(t *testing.T) {
	var starts []time.Time
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	s := &streamSupervisor{
		interval:  50 * time.Millisecond,
		stopGrace: time.Second,
		want:      func() bool { return true },
		command: func() *exec.Cmd {
			<-mu
			starts = append(starts, time.Now())
			mu <- struct{}{}
			return exec.Command("true")
		},
		logf: func(string, ...any) {},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.run(ctx); close(done) }()
	waitUntil(t, 15*time.Second, func() bool { <-mu; n := len(starts); mu <- struct{}{}; return n >= 3 })
	cancel()
	<-done
	if gap := starts[1].Sub(starts[0]); gap < streamMinBackoff {
		t.Fatalf("restarted after %s, before the minimum backoff", gap)
	}
	if gap := starts[2].Sub(starts[1]); gap < 2*streamMinBackoff {
		t.Fatalf("backoff did not grow: %s", gap)
	}
}

func TestStreamMemoryCeilingExitsAboveTheLimit(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hit := make(chan struct{})
	go enforceStreamMemoryCeiling(ctx, 1, func() { close(hit) })
	select {
	case <-hit:
	case <-time.After(3 * streamMemoryCheck):
		t.Fatal("memory ceiling never enforced")
	}
}

func waitUntil(t *testing.T, limit time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
