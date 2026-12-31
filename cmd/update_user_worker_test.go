package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/service"
)

// The tests in this file are named TestSupervisedByUserSupervisor* so the
// windows-latest per-user worker step runs them (citadel-cli#1900).

type fakeUserSupervisor struct {
	nodeDir string
	pid     atomic.Int64 // 0 means the lock is free
	owned   bool
	ownErr  error
}

// install points the per-user supervisor seams at f for the test.
func (f *fakeUserSupervisor) install(t *testing.T) {
	t.Helper()
	oldDir, oldHeld, oldOwned := userWorkerNodeDir, userSupervisorHeld, userSupervisorOwnedByMe
	oldAck, oldHandover, oldPoll := userSupervisorAckTimeout, userSupervisorHandoverTimeout, userSupervisorRestartPoll
	t.Cleanup(func() {
		userWorkerNodeDir, userSupervisorHeld, userSupervisorOwnedByMe = oldDir, oldHeld, oldOwned
		userSupervisorAckTimeout, userSupervisorHandoverTimeout, userSupervisorRestartPoll = oldAck, oldHandover, oldPoll
	})
	userWorkerNodeDir = func() (string, error) { return f.nodeDir, nil }
	lockPath := service.SupervisorLockPath(f.nodeDir)
	userSupervisorHeld = func(path string) (bool, int) {
		if path != lockPath {
			t.Errorf("probed lock %q, want %q", path, lockPath)
		}
		pid := int(f.pid.Load())
		return pid > 0, pid
	}
	userSupervisorOwnedByMe = func(int) (bool, error) { return f.owned, f.ownErr }
	userSupervisorAckTimeout = 2 * time.Second
	userSupervisorHandoverTimeout = 2 * time.Second
	userSupervisorRestartPoll = 5 * time.Millisecond
}

// serve acts as the live supervisor: it takes one restart request with the
// production watcher and then hands over to successor.
func (f *fakeUserSupervisor) serve(t *testing.T, pid, successor int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	requests := make(chan struct{}, 1)
	go watchRestartFile(ctx, service.SupervisorRestartPath(f.nodeDir, pid), 5*time.Millisecond, requests)
	go func() {
		select {
		case <-requests:
			f.pid.Store(int64(successor))
		case <-ctx.Done():
		}
	}()
}

func resolvedUserSupervisor() (managedServiceTarget, bool) {
	target, found, _ := resolveUserSupervisorTarget()
	return target, found
}

func TestSupervisedByUserSupervisorUpdateRestartSameUser(t *testing.T) {
	f := &fakeUserSupervisor{nodeDir: t.TempDir(), owned: true}
	f.pid.Store(100)
	f.install(t)
	f.serve(t, 100, 200)

	target, found, decided := resolveUserSupervisorTarget()
	if !decided || !found || target.DiscoveryErr != nil || !target.UserWorker {
		t.Fatalf("target=%+v found=%v decided=%v", target, found, decided)
	}
	var out, errOut bytes.Buffer
	if code := runManagedServiceGate(true, func() (managedServiceTarget, bool) { return target, found }, nil, &out, &errOut); code != 0 {
		t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "Background worker restarted") {
		t.Fatal(out.String())
	}
	if got := f.pid.Load(); got != 200 {
		t.Fatalf("lock holder = %d, want the successor", got)
	}
	if _, err := os.Stat(service.SupervisorRestartPath(f.nodeDir, 100)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restart request left behind: %v", err)
	}
}

func TestSupervisedByUserSupervisorUpdateRefusesAnotherUser(t *testing.T) {
	for name, f := range map[string]*fakeUserSupervisor{
		"another user":     {owned: false},
		"unreadable owner": {ownErr: errors.New("access denied")},
	} {
		t.Run(name, func(t *testing.T) {
			f.nodeDir = t.TempDir()
			f.pid.Store(100)
			f.install(t)
			target, found, decided := resolveUserSupervisorTarget()
			if !decided || found || target.DiscoveryErr == nil || target.Restart != nil {
				t.Fatalf("target=%+v found=%v decided=%v, want a refusal", target, found, decided)
			}
			oldGOOS := managedRestartGOOS
			managedRestartGOOS = "windows"
			t.Cleanup(func() { managedRestartGOOS = oldGOOS })
			var out, errOut bytes.Buffer
			if code := runManagedServiceGate(true, resolvedUserSupervisor, nil, &out, &errOut); code != 1 {
				t.Fatalf("code=%d, want a refusal", code)
			}
			if !strings.Contains(errOut.String(), "nothing was restarted") || strings.Contains(errOut.String(), "unit") {
				t.Fatal(errOut.String())
			}
			if _, err := os.Stat(service.SupervisorRestartPath(f.nodeDir, 100)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a restart request was written for an unverified supervisor: %v", err)
			}
		})
	}
}

// The owner is checked again after the drain, right before the request.
func TestSupervisedByUserSupervisorUpdateRechecksBeforeRequest(t *testing.T) {
	f := &fakeUserSupervisor{nodeDir: t.TempDir(), owned: true}
	f.pid.Store(100)
	f.install(t)
	target, found, _ := resolveUserSupervisorTarget()
	if !found {
		t.Fatal("not found")
	}
	f.pid.Store(300) // another supervisor took the lock meanwhile
	if err := target.Restart(); err == nil {
		t.Fatal("restarted a supervisor that changed")
	}
	if _, err := os.Stat(service.SupervisorRestartPath(f.nodeDir, 100)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("request written: %v", err)
	}
}

func TestSupervisedByUserSupervisorUpdateNoSupervisor(t *testing.T) {
	f := &fakeUserSupervisor{nodeDir: t.TempDir(), owned: true}
	f.install(t)
	if _, found, decided := resolveUserSupervisorTarget(); found || decided {
		t.Fatalf("found=%v decided=%v with no supervisor", found, decided)
	}
	oldGOOS := managedRestartGOOS
	managedRestartGOOS = "windows"
	t.Cleanup(func() { managedRestartGOOS = oldGOOS })
	var out, errOut bytes.Buffer
	none := func() (managedServiceTarget, bool) { return managedServiceTarget{}, false }
	if code := runManagedServiceGate(true, none, nil, &out, &errOut); code != 1 {
		t.Fatalf("code=%d", code)
	}
	if !strings.Contains(errOut.String(), "citadel work --background") || strings.Contains(errOut.String(), "service unit") {
		t.Fatal(errOut.String())
	}
	errOut.Reset()
	if code := runManagedServiceGate(false, none, nil, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("code=%d err=%s", code, errOut.String())
	}
}

func TestSupervisedByUserSupervisorUpdateWarnsWithoutRestart(t *testing.T) {
	f := &fakeUserSupervisor{nodeDir: t.TempDir(), owned: true}
	f.pid.Store(100)
	f.install(t)
	var out, errOut bytes.Buffer
	if code := runManagedServiceGate(false, resolvedUserSupervisor, nil, &out, &errOut); code != 0 {
		t.Fatalf("code=%d", code)
	}
	msg := out.String()
	for _, want := range []string{"background worker", "citadel worker stop, then citadel work --background", "citadel update install --restart"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("warning missing %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "managed service") {
		t.Fatal(msg)
	}
	if _, err := os.Stat(service.SupervisorRestartPath(f.nodeDir, 100)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a warning wrote a restart request: %v", err)
	}
}

// A supervisor that never takes the request (an older binary) fails the
// restart, and the request is withdrawn.
func TestSupervisedByUserSupervisorUpdateRequestNotTaken(t *testing.T) {
	f := &fakeUserSupervisor{nodeDir: t.TempDir(), owned: true}
	f.pid.Store(100)
	f.install(t)
	userSupervisorAckTimeout = 50 * time.Millisecond
	target, found, _ := resolveUserSupervisorTarget()
	if !found {
		t.Fatal("not found")
	}
	err := target.Restart()
	if err == nil || !strings.Contains(err.Error(), "did not take") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(service.SupervisorRestartPath(f.nodeDir, 100)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("request not withdrawn: %v", err)
	}
}

func TestSupervisedByUserSupervisorWatchRestartFile(t *testing.T) {
	path := service.SupervisorRestartPath(t.TempDir(), 7)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := make(chan struct{}, 1)
	go watchRestartFile(ctx, path, 5*time.Millisecond, requests)
	for i := range 2 {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-requests:
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d not delivered", i)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("request %d not consumed: %v", i, err)
		}
	}
	select {
	case <-requests:
		t.Fatal("one file delivered more than one request")
	case <-time.After(30 * time.Millisecond):
	}
}
