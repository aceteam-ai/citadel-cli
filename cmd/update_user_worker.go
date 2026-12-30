// cmd/update_user_worker.go
//
// `citadel update install` and the Windows per-user worker (citadel-cli#1900).
// A standard user's worker runs under the in-binary supervisor started by
// `citadel work --background` (citadel-cli#1867 C3), not under a service, so the
// service discovery in resolveManagedServiceRestartTarget never finds it. This
// file finds that supervisor through its lock and, for --restart, asks it to
// restart the worker by writing a restart request named for its PID. The
// supervisor stops the worker gracefully and hands over to a fresh supervisor
// started from the updated binary: the same handover the worker's own update
// restart code uses, with no `worker stop` then `work --background` race.
package cmd

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/service"
)

// userSupervisorOwnedByMe reports whether pid runs as the current user. A test
// seam; production reads the process token (Windows only, see
// update_user_worker_windows.go). An error means the owner could not be read.
var userSupervisorOwnedByMe = processRunsAsCurrentUser

// Timing of a restart request. Package vars so tests do not wait for real.
var (
	// userSupervisorAckTimeout bounds the wait for the supervisor to take the
	// request (it polls every supervisorStopPoll).
	userSupervisorAckTimeout = 15 * time.Second
	// userSupervisorHandoverTimeout covers the worker's graceful stop (up to
	// two stop graces with a kill), the handover and a margin.
	userSupervisorHandoverTimeout = 2*service.DefaultSupervisorStopGrace + service.DefaultHandoverTimeout + 15*time.Second
	userSupervisorRestartPoll     = 250 * time.Millisecond
)

// userWorkerRestartCmd is the manual restart for the per-user worker. It names
// two commands rather than joining them with a shell operator, which Windows
// PowerShell 5 does not accept.
const userWorkerRestartCmd = "citadel worker stop, then citadel work --background"

// resolveUserSupervisorTarget looks for this user's per-user supervisor. decided
// is false when none holds the lock (or this user has no usable node dir), and
// the caller then looks for a service instead. When a lock holder exists but is
// not verified as this user's process, the result carries a DiscoveryErr and is
// never a restart target.
func resolveUserSupervisorTarget() (target managedServiceTarget, found, decided bool) {
	nodeDir, err := userWorkerNodeDir()
	if err != nil {
		return managedServiceTarget{}, false, false
	}
	lockPath := service.SupervisorLockPath(nodeDir)
	held, pid := userSupervisorHeld(lockPath)
	if !held || pid <= 0 {
		return managedServiceTarget{}, false, false
	}
	if err := verifyUserSupervisor(pid); err != nil {
		return managedServiceTarget{DiscoveryErr: err}, false, true
	}
	return managedServiceTarget{
		Description: fmt.Sprintf("per-user background worker, supervisor PID %d", pid),
		RestartCmd:  userWorkerRestartCmd,
		UserWorker:  true,
		Restart: func() error {
			// The in-flight drain runs first and can take a while: check again
			// that the same supervisor, still ours, holds the lock.
			if held, cur := userSupervisorHeld(lockPath); !held || cur != pid {
				return fmt.Errorf("the background worker's supervisor changed (was PID %d); nothing was restarted", pid)
			}
			if err := verifyUserSupervisor(pid); err != nil {
				return err
			}
			return requestUserSupervisorRestart(nodeDir, lockPath, pid)
		},
	}, true, true
}

// verifyUserSupervisor refuses a lock holder that is not this user's process,
// and one whose owner cannot be read.
func verifyUserSupervisor(pid int) error {
	owned, err := userSupervisorOwnedByMe(pid)
	if err != nil {
		return fmt.Errorf("could not verify the owner of the background worker's supervisor (PID %d): %w", pid, err)
	}
	if !owned {
		return fmt.Errorf("the background worker's supervisor (PID %d) runs as another user; it is not restarted from this account", pid)
	}
	return nil
}

// requestUserSupervisorRestart writes the restart request for supervisor pid,
// waits for the supervisor to take it (it deletes the file), then waits for the
// handover to a fresh supervisor. A request nobody takes is withdrawn, so a
// later supervisor with a reused PID cannot act on it.
func requestUserSupervisorRestart(nodeDir, lockPath string, pid int) error {
	reqPath := service.SupervisorRestartPath(nodeDir, pid)
	body := fmt.Sprintf("restart requested by PID %d\n", os.Getpid())
	if err := os.WriteFile(reqPath, []byte(body), 0o600); err != nil {
		return fmt.Errorf("request restart: %w", err)
	}
	ackBy := time.Now().Add(userSupervisorAckTimeout)
	for {
		if _, err := os.Stat(reqPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		if held, cur := userSupervisorHeld(lockPath); !held || cur != pid {
			if _, err := os.Stat(reqPath); errors.Is(err, os.ErrNotExist) {
				break // taken just before the lock moved
			}
			_ = os.Remove(reqPath)
			return fmt.Errorf("the background worker's supervisor (PID %d) exited before taking the restart request; start it with 'citadel work --background'", pid)
		}
		if !time.Now().Before(ackBy) {
			_ = os.Remove(reqPath)
			return fmt.Errorf("the background worker's supervisor (PID %d) did not take the restart request (it may predate restart requests); restart it manually: %s", pid, userWorkerRestartCmd)
		}
		time.Sleep(userSupervisorRestartPoll)
	}
	doneBy := time.Now().Add(userSupervisorHandoverTimeout)
	for {
		held, cur := userSupervisorHeld(lockPath)
		if held && cur != pid {
			return nil // a fresh supervisor from the updated binary took over
		}
		if !time.Now().Before(doneBy) {
			if held {
				// The handover did not complete, so the old supervisor kept the
				// lock and relaunched the worker itself from the updated path.
				return nil
			}
			return fmt.Errorf("the background worker stopped during the restart and did not come back; start it with 'citadel work --background'")
		}
		time.Sleep(userSupervisorRestartPoll)
	}
}
