//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Intentional restarts and systemd's restart backoff (citadel-cli#1557).
//
// The managed units carry RestartSteps/RestartMaxDelaySec (#444), so each
// automatic restart waits longer than the last, up to the 300s cap. systemd
// clears that step counter (NRestarts) only on an explicit start or a
// reset-failed: an exit-to-restart never clears it. A worker that restarts
// itself on purpose (remote worker-restart, the worker-control restart job)
// used to climb the same ladder as a crash, so after a handful of lifetime
// restarts every later one sat out the full cap.
//
// ResetOwnRestartCounter runs `systemctl reset-failed` on this process's own
// unit just before such an exit. systemctl(1) documents that reset-failed also
// resets the restart counter of a service unit and the start rate limit, and it
// applies to an active unit, so the restart that follows uses the base
// RestartSec. Crash paths never call it, so a real crash loop still climbs to
// the cap and still trips StartLimitBurst.

var (
	readOwnCgroup        = func() ([]byte, error) { return os.ReadFile("/proc/self/cgroup") }
	restartCounterEUID   = os.Geteuid
	runResetFailed       = func(cmd *exec.Cmd) error { return cmd.Run() }
	resetFailedTimeout   = 5 * time.Second
	errNoOwnServiceUnit  = errors.New("process is not in a systemd service unit")
	errSystemUnitNonRoot = errors.New("non-root process in a system unit cannot reset its restart counter")
)

// ResetOwnRestartCounter clears the systemd restart counter of the service
// unit this process runs in. It returns an error, and changes nothing, when the
// process is not in a systemd service, when it is a non-root process in a
// system unit (that would need the manager's authorization), or when
// systemctl fails. Callers log the error and exit anyway: the restart still
// happens, only with the older backoff.
func ResetOwnRestartCounter(ctx context.Context) error {
	if strings.TrimSpace(os.Getenv("INVOCATION_ID")) == "" {
		return errNoOwnServiceUnit
	}
	content, err := readOwnCgroup()
	if err != nil {
		return fmt.Errorf("read own cgroup: %w", err)
	}
	unit, userMode, ok := ownServiceUnit(string(content))
	if !ok {
		return errNoOwnServiceUnit
	}
	if !userMode && restartCounterEUID() != 0 {
		return errSystemUnitNonRoot
	}
	ctx, cancel := context.WithTimeout(ctx, resetFailedTimeout)
	defer cancel()
	args := append(systemctlArgs(userMode), "reset-failed", "--", unit)
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	if err := runResetFailed(cmd); err != nil {
		return fmt.Errorf("systemctl reset-failed %s: %w", unit, err)
	}
	return nil
}

// ownServiceUnit returns the *.service unit that owns the process described by
// a /proc/self/cgroup content, and whether it lives under a per-user manager.
// It walks from the leaf and stops at the first unit segment, so a process in
// a scope (a terminal, a transient session) has no service unit, and the
// user@<uid>.service manager above a user unit is never taken for the unit
// itself. A unit name must be plain unit-safe ASCII before it reaches argv.
func ownServiceUnit(content string) (unit string, userMode bool, ok bool) {
	path := ""
	for _, line := range strings.Split(content, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		// The unified (v2) hierarchy is authoritative; a hybrid host's
		// name=systemd line carries the same path.
		if parts[0] == "0" && parts[1] == "" {
			path = parts[2]
			break
		}
		if parts[1] == "name=systemd" && path == "" {
			path = parts[2]
		}
	}
	if path == "" {
		return "", false, false
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	idx := -1
	for i := len(segs) - 1; i >= 0; i-- {
		seg := segs[i]
		if strings.HasSuffix(seg, ".scope") {
			return "", false, false
		}
		if strings.HasSuffix(seg, ".service") {
			idx = i
			break
		}
	}
	if idx < 0 || !validUnitName(segs[idx]) {
		return "", false, false
	}
	for _, seg := range segs[:idx] {
		if strings.HasPrefix(seg, "user@") && strings.HasSuffix(seg, ".service") {
			userMode = true
		}
	}
	return segs[idx], userMode, true
}

func validUnitName(name string) bool {
	if name == "" || len(name) > 255 || strings.HasPrefix(name, "-") {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.' || r == '@' || r == ':' || r == '\\':
		default:
			return false
		}
	}
	return true
}
