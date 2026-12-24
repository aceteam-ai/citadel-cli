package cmd

import (
	"errors"
	"strings"
	"testing"
)

type fakeSurfaces struct {
	connected   bool
	orgID       string
	passcode    bool
	terminalErr error
	vncErr      error
	h264Err     error
	calls       []string
	logs        []string
}

func (f *fakeSurfaces) ops() ccSurfaceOps {
	return ccSurfaceOps{
		connected:   func() bool { return f.connected },
		orgID:       func() string { return f.orgID },
		hasPasscode: func() bool { return f.passcode },
		startTerminal: func(orgID string) error {
			f.calls = append(f.calls, "startTerminal:"+orgID)
			return f.terminalErr
		},
		stopTerminal: func() { f.calls = append(f.calls, "stopTerminal") },
		startVNC: func() error {
			f.calls = append(f.calls, "startVNC")
			return f.vncErr
		},
		stopVNC: func() { f.calls = append(f.calls, "stopVNC") },
		startH264: func() error {
			f.calls = append(f.calls, "startH264")
			return f.h264Err
		},
		stopH264: func() { f.calls = append(f.calls, "stopH264") },
		logf:     func(level, msg string) { f.logs = append(f.logs, msg) },
	}
}

func (f *fakeSurfaces) callString() string { return strings.Join(f.calls, ",") }

// TestApplyConsoleStartsTerminalLive pins the #1502 acceptance on the node
// side: enabling Console while connected starts the terminal listener in
// this process, so `citadel ssh` works without a restart.
func TestApplyConsoleStartsTerminalLive(t *testing.T) {
	f := &fakeSurfaces{connected: true, orgID: "org-a", passcode: true}
	state, err := ccApplyPermissionToggle(f.ops(), "Console", true)
	if err != nil || state != ccApplyLive {
		t.Fatalf("state=%q err=%v", state, err)
	}
	if f.callString() != "startTerminal:org-a" {
		t.Fatalf("calls = %q", f.callString())
	}
}

func TestApplyConsoleWithoutPasscodeSaysSo(t *testing.T) {
	f := &fakeSurfaces{connected: true, orgID: "org-a"}
	state, err := ccApplyPermissionToggle(f.ops(), "Console", true)
	if err != nil || !strings.Contains(state, "passcode") || !strings.HasPrefix(state, ccApplyLive) {
		t.Fatalf("state=%q err=%v", state, err)
	}
}

func TestApplyConsoleDisableStopsTerminal(t *testing.T) {
	f := &fakeSurfaces{connected: true, orgID: "org-a"}
	state, err := ccApplyPermissionToggle(f.ops(), "Console", false)
	if err != nil || state != ccApplyLive || f.callString() != "stopTerminal" {
		t.Fatalf("state=%q err=%v calls=%q", state, err, f.callString())
	}
}

// A disconnected node starts nothing: ccOnNetworkConnect starts the listener
// once the network is up, and the log says so rather than "applied live".
func TestApplyConsoleWhileDisconnectedDefersToConnect(t *testing.T) {
	f := &fakeSurfaces{orgID: "org-a", passcode: true}
	state, err := ccApplyPermissionToggle(f.ops(), "Console", true)
	if err != nil || state != ccApplyWhenConnected || len(f.calls) != 0 {
		t.Fatalf("state=%q err=%v calls=%q", state, err, f.callString())
	}
}

func TestApplyConsoleFailureIsReported(t *testing.T) {
	f := &fakeSurfaces{connected: true, orgID: "org-a", terminalErr: errors.New("port in use")}
	if _, err := ccApplyPermissionToggle(f.ops(), "Console", true); err == nil || !strings.Contains(err.Error(), "port in use") {
		t.Fatalf("err = %v", err)
	}
	f = &fakeSurfaces{connected: true}
	if _, err := ccApplyPermissionToggle(f.ops(), "Console", true); err == nil || len(f.calls) != 0 {
		t.Fatalf("no org: err=%v calls=%q", err, f.callString())
	}
}

func TestApplyDesktopStartsAndStopsListeners(t *testing.T) {
	f := &fakeSurfaces{connected: true, h264Err: errors.New("no ffmpeg")}
	state, err := ccApplyPermissionToggle(f.ops(), "Desktop", true)
	if err != nil || state != ccApplyLive || f.callString() != "startVNC,startH264" {
		t.Fatalf("state=%q err=%v calls=%q", state, err, f.callString())
	}
	if len(f.logs) != 1 || !strings.Contains(f.logs[0], "VNC only") {
		t.Fatalf("logs = %v", f.logs)
	}

	f = &fakeSurfaces{connected: true}
	if _, err := ccApplyPermissionToggle(f.ops(), "Desktop", false); err != nil || f.callString() != "stopH264,stopVNC" {
		t.Fatalf("disable: err=%v calls=%q", err, f.callString())
	}

	f = &fakeSurfaces{connected: true, vncErr: errors.New("no display")}
	if _, err := ccApplyPermissionToggle(f.ops(), "Desktop", true); err == nil || f.callString() != "startVNC" {
		t.Fatalf("vnc failure: err=%v calls=%q", err, f.callString())
	}
}

// Shell and Files job handlers read the permission per job, so the saved
// file is already in effect; nothing is started. Other toggles stay honest.
func TestApplyPerJobAndOtherToggles(t *testing.T) {
	for _, name := range []string{"Shell", "Files"} {
		f := &fakeSurfaces{connected: true}
		if state, err := ccApplyPermissionToggle(f.ops(), name, true); err != nil || state != ccApplyLive || len(f.calls) != 0 {
			t.Fatalf("%s: state=%q err=%v calls=%q", name, state, err, f.callString())
		}
	}
	f := &fakeSurfaces{connected: true}
	if state, err := ccApplyPermissionToggle(f.ops(), "SSH", true); err != nil || state != ccApplyRestartPending || len(f.calls) != 0 {
		t.Fatalf("SSH: state=%q err=%v calls=%q", state, err, f.callString())
	}
}
