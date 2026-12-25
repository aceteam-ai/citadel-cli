package cmd

// Boot-persistence offer after a fresh enroll from bare `citadel` (#1119, S4
// of #1109). A unit that restarts a worker is a durable side effect, so the
// offer is always explicit: it is asked once, right after the enrollment this
// invocation performed, and the default answer is no. Only the user-scoped
// unit is ever installed from here (it needs no elevation). A system-scoped
// unit, and every Windows service, is printed as the exact command to run
// from an elevated shell; this process never prompts for or requests
// elevation itself.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

type persistenceOfferAction string

const (
	// persistenceSkip: nothing to offer (no worker credentials, or a managed
	// unit is already installed).
	persistenceSkip persistenceOfferAction = "skip"
	// persistenceAskUserUnit: ask, and on yes install the user-scoped unit.
	persistenceAskUserUnit persistenceOfferAction = "ask-user-unit"
	// persistencePrintCommand: print the elevated command, install nothing.
	persistencePrintCommand persistenceOfferAction = "print-command"
)

// persistenceOffer is the outcome of decidePersistenceOffer.
type persistenceOffer struct {
	action persistenceOfferAction
	// command is the elevated install command to print (print-command), or the
	// boot-time alternative shown alongside a login-time user unit.
	command string
	// survives describes what the user-scoped unit survives, so the question
	// names exactly what is being installed.
	survives string
}

// decidePersistenceOffer is the pure decision. It needs platform worker
// credentials: the unit runs `citadel work`, which cannot serve on a
// mesh-only node, and a restarting unit with nothing to run would only loop.
func decidePersistenceOffer(goos string, isRoot bool, tier enrollmentTier, installed bool, systemCommand string) persistenceOffer {
	if tier != enrollmentPlatform || installed {
		return persistenceOffer{action: persistenceSkip}
	}
	switch goos {
	case "linux":
		if isRoot {
			// Root has no per-user manager here (see resolveUserModeFor), so
			// the only unit is the system one: print it, never install it
			// from an interactive offer.
			return persistenceOffer{action: persistencePrintCommand, command: systemCommand}
		}
		return persistenceOffer{
			action:   persistenceAskUserUnit,
			survives: "a systemd user service with linger enabled; it starts at boot and keeps running after you log out",
		}
	case "darwin":
		if isRoot {
			return persistenceOffer{action: persistencePrintCommand, command: systemCommand}
		}
		return persistenceOffer{
			action:   persistenceAskUserUnit,
			survives: "a launchd agent; it starts when you log in, not at boot",
			command:  systemCommand,
		}
	case "windows":
		return persistenceOffer{action: persistencePrintCommand, command: systemCommand}
	default:
		return persistenceOffer{action: persistenceSkip}
	}
}

// systemInstallCommandFor is the exact elevated command for the
// system-scoped unit on goos. exe is the running binary's absolute path.
func systemInstallCommandFor(goos, exe string) string {
	if goos == "windows" {
		if exe == "" {
			exe = "citadel.exe"
		}
		return fmt.Sprintf(`"%s" service install   (from a terminal opened with "Run as administrator")`, exe)
	}
	return service.RootRemediationCommand("service install --system")
}

// persistenceAnswerIsYes reads one line and accepts only an explicit yes.
// End of input, an empty line or anything else is no.
func persistenceAnswerIsYes(r io.Reader) bool {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

var (
	persistenceGOOSFn                = func() string { return runtime.GOOS }
	persistenceIsRootFn              = platform.IsRoot
	persistenceInstalledFn           = managedPersistenceInstalled
	persistenceSystemCmdFn           = func(goos string) string { exe, _ := os.Executable(); return systemInstallCommandFor(goos, exe) }
	persistenceInstallFn             = installUserPersistenceUnit
	persistenceWaitLockFn            = waitForWorkerLock
	persistenceStdin       io.Reader = os.Stdin
	persistenceStdout      io.Writer = os.Stdout
	bareOfferPersistenceFn           = offerBootPersistence
	persistenceLockWait              = 15 * time.Second
)

// managedPersistenceInstalled reports whether any citadel-managed boot unit
// already exists. Linux scans every managed unit family on disk (including
// the fleet worker unit); other platforms ask their Manager.
func managedPersistenceInstalled() bool {
	if runtime.GOOS == "linux" {
		_, found := service.InstalledManagedUnit()
		return found
	}
	st, err := newServiceManagerFn().Status()
	return err == nil && st != nil && st.Installed
}

// installUserPersistenceUnit installs and starts the user-scoped unit with the
// same config and competing-unit refusal as a user-scope `citadel service install`.
func installUserPersistenceUnit() error {
	cfg, err := service.DefaultConfig()
	if err != nil {
		return err
	}
	cfg.UserMode = true
	if unit, competing := competingManagedUnit(cfg, activeManagedUnitFn); competing {
		return competingManagedUnitError(unit)
	}
	return newServiceManagerFn().Install(cfg)
}

// waitForWorkerLock waits, bounded, for the freshly started service worker to
// take the worker lock, so the session that follows sees it as held and does
// not race it for the lock.
func waitForWorkerLock(timeout time.Duration) bool {
	stateDir := network.GetStateDir()
	deadline := time.Now().Add(timeout)
	for {
		if held, _ := worklock.IsHeld(stateDir); held {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// offerBootPersistence runs the offer for a node this invocation just
// enrolled. It never installs without an explicit yes and never elevates.
func offerBootPersistence(tier enrollmentTier) {
	goos := persistenceGOOSFn()
	offer := decidePersistenceOffer(goos, persistenceIsRootFn(), tier, persistenceInstalledFn(), persistenceSystemCmdFn(goos))
	out := persistenceStdout
	switch offer.action {
	case persistenceSkip:
		return
	case persistencePrintCommand:
		fmt.Fprintln(out, "\nThis node is not set to come back online after a reboot.")
		fmt.Fprintln(out, "To install the system service (starts at boot), run:")
		fmt.Fprintf(out, "  %s\n", offer.command)
		return
	case persistenceAskUserUnit:
		fmt.Fprintln(out, "\nKeep this node online after this terminal closes?")
		fmt.Fprintf(out, "This installs %s.\n", offer.survives)
		if offer.command != "" {
			fmt.Fprintf(out, "For a service that starts at boot instead, run: %s\n", offer.command)
		}
		fmt.Fprint(out, "Install it now? [y/N]: ")
		if !persistenceAnswerIsYes(persistenceStdin) {
			fmt.Fprintln(out, "Not installed. Install later with: citadel service install")
			return
		}
		if err := persistenceInstallFn(); err != nil {
			fmt.Fprintf(out, "Could not install the service: %v\n", err)
			fmt.Fprintln(out, "Install later with: citadel service install")
			return
		}
		if !persistenceWaitLockFn(persistenceLockWait) {
			fmt.Fprintln(out, "The service is installed but its worker has not started yet; check it with: citadel service status")
		}
	}
}
