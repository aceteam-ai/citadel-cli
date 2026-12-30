package cmd

import (
	"errors"
	"fmt"
	"sync"
)

// ccSurfaceMu serializes starting and stopping the Control Center's
// permission-gated listeners (terminal, VNC, H.264), so a live toggle and the
// network-connect startup path never run startTerminalServer or
// startVNCServer at the same time (citadel-cli#1502).
var ccSurfaceMu sync.Mutex

// ccSurfaceOps are the edges ccApplyPermissionToggle drives. Production wiring
// is liveCCSurfaceOps; tests substitute fakes so no listener is bound.
type ccSurfaceOps struct {
	connected     func() bool
	orgID         func() string
	hasPasscode   func() bool
	startTerminal func(orgID string) error
	stopTerminal  func()
	startVNC      func() error
	stopVNC       func()
	startH264     func() error
	stopH264      func()
	logf          func(level, msg string)
}

func liveCCSurfaceOps(activityFn func(level, msg string)) ccSurfaceOps {
	return ccSurfaceOps{
		connected:   isConnectedFn,
		orgID:       getOrgIDFromConfig,
		hasPasscode: func() bool { return loadNodePermissions().HasPasscode() },
		startTerminal: func(orgID string) error {
			return startTerminalServer(orgID, activityFn)
		},
		stopTerminal: stopTerminalServer,
		startVNC:     startVNCServer,
		stopVNC:      stopVNCServer,
		startH264:    startH264Server,
		stopH264:     stopH264Server,
		logf:         activityFn,
	}
}

// Apply states reported to the Control Center activity log.
const (
	ccApplyLive           = "applied live"
	ccApplyWhenConnected  = "applies when the network connects"
	ccApplyRestartPending = "restart pending"
)

// ccApplyPermissionToggle makes a saved Built-in Services toggle take effect
// in this Control Center process (citadel-cli#1502). It decides, per surface:
//
//   - Shell and Files: their job handlers read the permission per job, so the
//     saved file is already in effect.
//   - Console: start or stop the terminal listener. While the network is not
//     connected it is started by ccOnNetworkConnect instead.
//   - Desktop: start or stop the VNC listener and, where the node can encode,
//     the H.264 stream. Desktop jobs already read the permission per job.
//
// Every other toggle is still applied only at the next start.
func ccApplyPermissionToggle(ops ccSurfaceOps, name string, enabled bool) (string, error) {
	switch name {
	case "Shell", "Files", "Browser":
		return ccApplyLive, nil
	case "Console":
		ccSurfaceMu.Lock()
		defer ccSurfaceMu.Unlock()
		if !enabled {
			ops.stopTerminal()
			return ccApplyLive, nil
		}
		if !ops.connected() {
			return ccApplyWhenConnected, nil
		}
		orgID := ops.orgID()
		if orgID == "" {
			return "", errors.New("no organization is configured for this node")
		}
		if err := ops.startTerminal(orgID); err != nil {
			return "", fmt.Errorf("terminal server failed: %w", err)
		}
		if !ops.hasPasscode() {
			return ccApplyLive + "; set a node passcode before connecting", nil
		}
		return ccApplyLive, nil
	case "Desktop":
		ccSurfaceMu.Lock()
		defer ccSurfaceMu.Unlock()
		if !enabled {
			ops.stopH264()
			ops.stopVNC()
			return ccApplyLive, nil
		}
		if !ops.connected() {
			return ccApplyWhenConnected, nil
		}
		if err := ops.startVNC(); err != nil {
			return "", fmt.Errorf("VNC server failed: %w", err)
		}
		if err := ops.startH264(); err != nil && ops.logf != nil {
			ops.logf("info", fmt.Sprintf("H.264 stream unavailable (using VNC only): %v", err))
		}
		return ccApplyLive, nil
	default:
		return ccApplyRestartPending, nil
	}
}
