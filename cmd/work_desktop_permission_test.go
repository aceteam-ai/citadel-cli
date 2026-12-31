package cmd

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/heartbeat"
)

func TestPrepareDesktopVNCReadiness(t *testing.T) {
	var starts, physical int
	start := func() error { starts++; return nil }
	ensure := func() error { physical++; return nil }
	state, err := prepareDesktopVNC(false, false, start, ensure)
	if err == nil || state.State != "no_display" || starts != 0 || physical != 0 {
		t.Fatalf("off on headless: state=%+v err=%v starts=%d physical=%d", state, err, starts, physical)
	}
	state, err = prepareDesktopVNC(false, true, start, ensure)
	if err != nil || state.State != "ready" || starts != 1 || physical != 0 {
		t.Fatalf("virtual on: state=%+v err=%v starts=%d physical=%d", state, err, starts, physical)
	}
	state, err = prepareDesktopVNC(true, false, start, ensure)
	if err != nil || state.State != "ready" || physical != 1 {
		t.Fatalf("physical on: state=%+v err=%v physical=%d", state, err, physical)
	}
	state, err = prepareDesktopVNC(false, true, func() error { return errors.New("Xvfb missing") }, ensure)
	if err == nil || state.State != "unavailable" || state.Reason != "Xvfb is not installed" {
		t.Fatalf("missing Xvfb: state=%+v err=%v", state, err)
	}
}

func TestWorkDesktopVirtualReconcileAndHeartbeat(t *testing.T) {
	var applied atomic.Bool
	var readiness atomic.Pointer[heartbeat.DesktopReadiness]
	virtual := false
	starts, stops := 0, 0
	bridgeStarted := make(chan struct{}, 1)
	w := &workDesktopPermissionWatcher{
		allowed: func() bool { return true }, applied: &applied, statusAvailable: true,
		reconcileKey: func() string {
			if virtual {
				return "on"
			}
			return "off"
		},
		ensureVNC: func() error {
			state, err := prepareDesktopVNC(false, virtual, func() error { starts++; return nil }, nil)
			readiness.Store(state)
			return err
		},
		stopVNC: func() { stops++ }, readiness: &readiness,
		startBridge: func(ctx context.Context, ready func()) error {
			ready()
			bridgeStarted <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		},
	}
	t.Cleanup(w.stop)
	w.tick(context.Background())
	if got := readiness.Load(); got == nil || got.State != "no_display" || applied.Load() {
		t.Fatalf("off readiness=%+v applied=%v", got, applied.Load())
	}
	virtual = true
	w.tick(context.Background())
	<-bridgeStarted
	if starts != 1 || !applied.Load() || readiness.Load().State != "ready" {
		t.Fatalf("on: starts=%d applied=%v readiness=%+v", starts, applied.Load(), readiness.Load())
	}
	virtual = false
	w.tick(context.Background())
	if stops == 0 || applied.Load() || readiness.Load().State != "no_display" {
		t.Fatalf("off transition: stops=%d applied=%v readiness=%+v", stops, applied.Load(), readiness.Load())
	}
}

func TestWorkDesktopPermissionWatcherAppliesLive(t *testing.T) {
	dir := t.TempDir()
	p := config.DefaultPermissions()
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	allowed := func() bool {
		current, err := config.LoadPermissionsStrict(dir)
		return err == nil && current.Desktop
	}
	var applied atomic.Bool
	var ensures, starts, stops atomic.Int32
	started := make(chan struct{}, 2)
	w := &workDesktopPermissionWatcher{
		allowed: allowed, applied: &applied, statusAvailable: true,
		ensureVNC: func() error { ensures.Add(1); return nil },
		startBridge: func(ctx context.Context, ready func()) error {
			starts.Add(1)
			ready()
			started <- struct{}{}
			<-ctx.Done()
			stops.Add(1)
			return ctx.Err()
		},
	}
	t.Cleanup(w.stop)
	ctx := context.Background()
	w.tick(ctx)
	if w.appliedDesktop() || starts.Load() != 0 {
		t.Fatal("Desktop started while disabled")
	}
	deadline := time.Now().Add(time.Hour)
	if err := p.SetSurface("desktop", true, &deadline); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	w.tick(ctx)
	<-started
	w.tick(ctx)
	if !w.appliedDesktop() || starts.Load() != 1 || ensures.Load() != 1 {
		t.Fatalf("on transition: applied=%v starts=%d ensures=%d", w.appliedDesktop(), starts.Load(), ensures.Load())
	}
	if err := p.SetSurface("desktop", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	if w.appliedDesktop() {
		t.Fatal("off transition still reported as applied")
	}
	w.tick(ctx)
	if stops.Load() != 1 || applied.Load() {
		t.Fatalf("bridge not stopped: stops=%d applied=%v", stops.Load(), applied.Load())
	}
	if err := p.SetSurface("desktop", true, &deadline); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	w.tick(ctx)
	<-started
	if starts.Load() != 2 || !w.appliedDesktop() {
		t.Fatal("Desktop did not restart on a new grant")
	}
	state := permissionsToHeartbeatWithAppliedLiveDesktop(p, config.DefaultPermissions(), w.appliedDesktop())
	if state.Applied == nil || !state.Applied.Desktop {
		t.Fatal("heartbeat missed the live Desktop listener")
	}
	w.stop()
	state = permissionsToHeartbeatWithAppliedLiveDesktop(p, config.DefaultPermissions(), w.appliedDesktop())
	if state.Applied.Desktop {
		t.Fatal("heartbeat claimed a stopped Desktop listener")
	}
}

func TestWorkDesktopPermissionWatcherFailsClosedOnStartError(t *testing.T) {
	var applied atomic.Bool
	var attempts atomic.Int32
	w := &workDesktopPermissionWatcher{
		allowed: func() bool { return true }, applied: &applied,
		ensureVNC:   func() error { return errors.New("unavailable") },
		startBridge: func(context.Context, func()) error { attempts.Add(1); return nil },
	}
	w.tick(context.Background())
	if attempts.Load() != 0 || w.appliedDesktop() {
		t.Fatal("failed VNC preparation was reported as applied")
	}
}
