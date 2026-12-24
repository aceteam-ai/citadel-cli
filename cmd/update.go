// cmd/update.go
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/aceteam-ai/citadel-cli/internal/tui/whimsy"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/spf13/cobra"
)

var updateCmd = &cobra.Command{
	Use:   "update",
	Short: "Manage Citadel CLI updates",
	Long: `Check for, install, and manage Citadel CLI updates.

The auto-update feature periodically checks for new versions and can
install them with a single command. A previous version is always kept
for rollback if needed.

Examples:
  citadel update check      # Check for available updates
  citadel update install    # Download and install the latest version
  citadel update status     # Show update status and versions
  citadel update rollback   # Restore the previous version
  citadel update enable     # Enable auto-update checks
  citadel update disable    # Disable auto-update checks`,
	Run: func(cmd *cobra.Command, args []string) {
		// Default behavior: show status
		showUpdateStatus()
	},
}

var updateCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Check for available updates",
	Long:  `Checks GitHub releases for a newer version of Citadel CLI.`,
	Run: func(cmd *cobra.Command, args []string) {
		checkForUpdate()
	},
}

// updateInstallRestart is the --restart flag on `citadel update install`. It
// is opt-in and defaults to false: an interactive CLI invocation must never
// restart a managed service out from under an operator without being asked
// to (see the warn-vs-restart split in installUpdate).
var updateInstallRestart bool

// updateInstallRestartIfUpdated is the --restart-if-updated flag (citadel-cli#1576).
// It restarts the managed service only when this invocation replaced the
// binary, so an hourly root timer can run it without restarting an
// already-current worker every hour (unlike --restart, which also restarts
// on a no-op so a worker left on an older image can be brought current).
var updateInstallRestartIfUpdated bool

// installRestartRequested decides whether `citadel update install` restarts
// the managed service. applied is true only when this invocation swapped the
// binary (update.Applied); a no-op or a swap done by another process is not.
func installRestartRequested(restart, restartIfUpdated, applied bool) bool {
	return restart || (restartIfUpdated && applied)
}

// rematerializeManagedUnitsFn is the managed-unit refresh, as a package var so
// refreshManagedServiceUnits is unit-testable with a recorder (mirrors the
// activeManagedUnitFn seam in cmd/service_cmd.go). Production wiring is
// service.RematerializeManagedUnits.
var rematerializeManagedUnitsFn = service.RematerializeManagedUnits

var (
	newUpdateAttemptFn = update.NewUpdateAttempt
	applyReleaseFn     = update.ApplyRelease
	downloadReleaseFn  = func(client *update.Client, release *update.Release, destination string) error {
		return client.DownloadAndVerify(release, destination)
	}
)

var updateInstallCmd = &cobra.Command{
	SilenceUsage:  true,
	SilenceErrors: true,
	Use:           "install",
	Short:         "Download and install the latest version",
	Long: `Downloads the latest version from GitHub, verifies the checksum,
backs up the current version, and installs the new binary.

The downloaded executable is inspected without running it and must match this
platform and release. Transaction failures roll back to the previous version;
startup/runtime health is verified only after the next launch.

If citadel is running as a managed service (systemd/launchd/Windows
service), swapping the binary on disk does NOT restart the already-running
process -- it keeps executing the old code until something restarts it.
This command detects that and warns loudly by default; pass
--restart to have it restart the managed service for you, or
--restart-if-updated to restart it only when this run installed a new
binary (for unattended timers: an already-current node is not restarted).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if updateInstallRestart && updateInstallRestartIfUpdated {
			return fmt.Errorf("--restart and --restart-if-updated cannot be used together")
		}
		return installUpdate()
	},
}

var updateRollbackCmd = &cobra.Command{
	Use:   "rollback",
	Short: "Restore the previous version",
	Long:  `Restores the previously installed version of Citadel CLI.`,
	Run: func(cmd *cobra.Command, args []string) {
		rollbackUpdate()
	},
}

var updateStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show update status and version information",
	Long:  `Displays the current version, previous version, and update settings.`,
	Run: func(cmd *cobra.Command, args []string) {
		showUpdateStatus()
	},
}

var updateEnableCmd = &cobra.Command{
	Use:   "enable",
	Short: "Enable automatic updates",
	Long: `Enables automatic updates. A running 'citadel work' agent periodically
checks for a newer release and installs it (draining in-flight jobs first).
The setting is persisted and re-read each cycle, so it takes effect on a
running agent without a restart.`,
	Run: func(cmd *cobra.Command, args []string) {
		setAutoUpdate(true)
	},
}

var updateDisableCmd = &cobra.Command{
	Use:   "disable",
	Short: "Disable automatic updates",
	Long: `Disables automatic updates. Takes effect on a running 'citadel work'
agent within one check interval, without a restart.`,
	Run: func(cmd *cobra.Command, args []string) {
		setAutoUpdate(false)
	},
}

func init() {
	updateInstallCmd.Flags().BoolVar(&updateInstallRestart, "restart", false,
		fmt.Sprintf("Restart the managed citadel service (if any) after installing, so the new binary actually runs. "+
			"Before restarting, waits up to %s for the running worker's in-flight jobs to finish (best-effort, "+
			"via GET /worker) -- restarts anyway once that elapses. If /worker is unreachable "+
			"(an older worker predating the route, or no status listener at all) the wait is skipped entirely "+
			"and this restarts immediately. Unlike the automatic AGENT_UPDATE/auto-updater "+
			"paths, this is not a hard drain: it does not stop new jobs from being picked up while waiting.",
			managedServiceDrainTimeout))
	updateInstallCmd.Flags().BoolVar(&updateInstallRestartIfUpdated, "restart-if-updated", false,
		"Like --restart, but restart the managed service only when this run installed a new binary. "+
			"Nothing is restarted when already on the latest version, so an unattended timer can run it hourly.")

	rootCmd.AddCommand(updateCmd)
	updateCmd.AddCommand(updateCheckCmd)
	updateCmd.AddCommand(updateInstallCmd)
	updateCmd.AddCommand(updateRollbackCmd)
	updateCmd.AddCommand(updateStatusCmd)
	updateCmd.AddCommand(updateEnableCmd)
	updateCmd.AddCommand(updateDisableCmd)
}

func checkForUpdate() {
	spinner := whimsy.NewSimpleSpinner(whimsy.ProcessingMessages)
	spinner.Start()

	client := update.NewClient(Version)
	release, err := client.CheckForUpdate()
	if err != nil {
		spinner.StopWithError(fmt.Sprintf("Error checking for updates: %v", err))
		os.Exit(1)
	}

	// Update last check time
	_ = update.MutateState(update.UpdateLastCheck)

	if release == nil {
		spinner.StopWithSuccess(fmt.Sprintf("You are running the latest version (%s)", Version))
		return
	}

	spinner.Stop()
	fmt.Printf("\nUpdate available: %s -> %s\n", Version, release.TagName)
	fmt.Printf("Release: %s\n", release.Name)
	fmt.Printf("URL: %s\n", release.HTMLURL)
	fmt.Printf("\nRun '%s' to update.\n", update.ManualUpdateCommandFor(update.CurrentBinaryIsHomebrewManaged()))
}

func installUpdate() error {
	// Observe the unit's account after every successful returning path, also
	// when already latest. Never mistake this CLI's sudo privileges for the
	// worker's ability to update its binary later.
	defer func() {
		checks, note := currentManagedUpdateDiagnostics()
		reportManualManagedUpdateDiagnostics(os.Stderr, checks, note, updateInstallRestart || updateInstallRestartIfUpdated)
	}()
	// citadel#926: self-heal before attempting a new swap, in case a prior
	// update was interrupted mid-swap (also checked in PersistentPreRun, but
	// checked again here so `citadel update install` is a reliable manual
	// recovery action on its own).
	if recovered, err := update.RecoverInterruptedSwap(); err != nil {
		fmt.Printf("Warning: interrupted update recovery check failed: %v\n", err)
	} else if recovered {
		fmt.Println("Recovered from an interrupted update before installing.")
	}

	// Check for updates
	checkSpinner := whimsy.NewSimpleSpinner(whimsy.ProcessingMessages)
	checkSpinner.Start()

	client := update.NewClient(Version)
	release, err := client.CheckForUpdate()
	if err != nil {
		checkSpinner.StopWithError(fmt.Sprintf("Error checking for updates: %v", err))
		return err
	}

	if release == nil {
		checkSpinner.StopWithSuccess(fmt.Sprintf("You are running the latest version (%s)", Version))
		// citadel-cli#1266: the managed-unit refresh must run even when no binary
		// update is needed. Otherwise `sudo citadel update install` on an
		// already-latest node exits here without ever re-materializing the unit,
		// so a node deployed by a pre-#444 binary never gets the restart-storm
		// hardening. RematerializeManagedUnits is idempotent (a unit already
		// current is a clean no-op), so running it here is safe on every call.
		// An explicit restart request still applies when this CLI is current:
		// a separately running worker can remain on an older process image.
		_, err := finishManualNoOp(update.ApplyResult{Disposition: update.AlreadyCurrent}, os.Stdout, installRestartRequested(updateInstallRestart, updateInstallRestartIfUpdated, false), func() error { return warnOrRestartManagedService(true) })
		return err
	}

	checkSpinner.StopWithSuccess(fmt.Sprintf("Update available: %s -> %s", Version, release.TagName))

	// Homebrew-managed nodes (macOS) update through `brew upgrade`, not an
	// in-place swap that would corrupt Homebrew's Cellar receipt
	// (citadel-cli#1043). Detect early -- before downloading an asset we would
	// never apply -- and print brew guidance instead. ApplyUpdate enforces the
	// same rule as a backstop.
	if update.CurrentBinaryIsHomebrewManaged() {
		fmt.Println()
		fmt.Println("citadel is installed via Homebrew. Update it through Homebrew so its")
		fmt.Println("Cellar receipt stays consistent (an in-place binary swap would corrupt it):")
		fmt.Println()
		fmt.Printf("  %s      # updates to %s\n", update.HomebrewUpdateCommand, release.TagName)
		fmt.Println()
		fmt.Println("If a managed launchd service is running, restart it afterward to load the")
		fmt.Println("new binary:  citadel service stop && citadel service start")
		return nil
	}

	// Download update
	dlSpinner := whimsy.NewSimpleSpinner(whimsy.DownloadMessages)
	dlSpinner.Start()

	var installSpinner *whimsy.SimpleSpinner
	applyResult, err := downloadAndApplyManual(client, release, func() {
		dlSpinner.StopWithSuccess("Downloaded and verified checksum")
		installSpinner = whimsy.NewSimpleSpinner(whimsy.ProvisioningMessages)
		installSpinner.Start()
	})
	if err != nil {
		if installSpinner != nil {
			installSpinner.StopWithError(fmt.Sprintf("Error installing update: %v", err))
		} else {
			dlSpinner.StopWithError(fmt.Sprintf("Error downloading update: %v", err))
		}
		return err
	}

	if handled, restartErr := finishManualNoOp(applyResult, os.Stdout, installRestartRequested(updateInstallRestart, updateInstallRestartIfUpdated, false), func() error { return warnOrRestartManagedService(true) }); handled {
		installSpinner.StopWithSuccess(fmt.Sprintf("You are running the latest version (%s)", applyResult.InstalledAfter))
		return restartErr
	}

	// Update state
	_ = update.MutateState(func(state *update.State) {
		update.RecordUpdate(state, applyResult.InstalledBefore, applyResult.InstalledAfter)
		update.UpdateLastCheck(state)
	})

	installSpinner.StopWithSuccess(fmt.Sprintf("Successfully updated to %s", release.TagName))
	fmt.Println("Previous version saved for rollback.")

	// Re-materialize managed systemd unit files so template/hardening changes in
	// the new binary (e.g. the #444 crash-restart-storm hardening) actually reach
	// this already-deployed node. The binary swap above replaces only the binary;
	// the on-disk unit was written once at install time and is otherwise never
	// refreshed on a version change (#426 does the same for compose files).
	// Idempotent: a unit already carrying the hardening is left untouched.
	refreshManagedServiceUnits(os.Stdout)

	fmt.Println("\nRun 'citadel version' to verify.")

	// The binary on disk is now the new version, but a managed service's
	// already-running process has NOT been restarted -- it is still executing
	// the old code (citadel#454). RematerializeManagedUnits above deliberately
	// never restarts anything ("the update flow handles restart on its own
	// terms"); this is that "own terms" for the manual CLI path: warn loudly by
	// default, or restart when the operator explicitly opted in via --restart.
	printManualUserWorkerUpdateNotice(os.Stdout, runtime.GOOS)
	return warnOrRestartManagedService(installRestartRequested(updateInstallRestart, updateInstallRestartIfUpdated, true))
}

// A manual binary replacement does not restart a separate per-user worker.
// Keep this conditional guidance read-only: don't probe or stop the worker.
// Windows needs none: warnOrRestartManagedService finds the per-user supervisor
// there and warns, or restarts it with --restart (citadel-cli#1900).
func printManualUserWorkerUpdateNotice(out io.Writer, goos string) {
	if goos != "darwin" {
		return
	}
	fmt.Fprintln(out, "If a per-user background worker is running, it keeps the OLD version until it restarts.")
	fmt.Fprintln(out, "When its current tasks finish, run 'citadel worker stop', then 'citadel worker start', or sign out and back in.")
}

func finishManualNoOp(result update.ApplyResult, out io.Writer, doRestart bool, restart func() error) (bool, error) {
	if result.Disposition == update.Applied {
		return false, nil
	}
	refreshManagedServiceUnits(out)
	if doRestart {
		return true, restart()
	}
	return true, nil
}

// downloadAndApplyManual is returning so its deferred private-attempt cleanup
// always completes before the Cobra wrapper can call os.Exit.
func downloadAndApplyManual(client *update.Client, release *update.Release, onDownloaded func()) (update.ApplyResult, error) {
	if capability := manualUpdateCapabilityFn(); capability.State != update.SelfUpdateAvailable {
		return update.ApplyResult{}, fmt.Errorf("update preflight refused before download: %s", capability.Message())
	}
	attempt, err := newUpdateAttemptFn()
	if err != nil {
		return update.ApplyResult{}, fmt.Errorf("create private update attempt: %w", err)
	}
	defer attempt.Cleanup()
	if err := downloadReleaseFn(client, release, attempt.Candidate); err != nil {
		return update.ApplyResult{}, err
	}
	if onDownloaded != nil {
		onDownloaded()
	}
	return applyReleaseFn(context.Background(), attempt.Candidate, "", release.TagName, update.Latest)
}

var manualUpdateCapabilityFn = update.InspectSelfUpdateCapability

// refreshManagedServiceUnits runs the idempotent managed-unit refresh and
// reports the result to out. It is the single call site for the unit-refresh,
// shared by both branches of `citadel update install` (post-install AND the
// already-latest early return, citadel-cli#1266) and the `citadel service
// refresh-unit` command. The per-unit progress lines are prefixed "   - " to
// nest them under the enclosing step.
//
// Returns (rewritten, reported): rewritten is the number of units rewritten,
// and reported is whether the refresh emitted ANY output at all (a rewrite, a
// needs-root remediation, a not-managed note, or an error). A fully-current node
// produces neither a rewrite nor a log line, so both are zero/false -- which lets
// the dedicated refresh-unit command print an explicit "nothing to do" line
// rather than exiting silently (and looking broken), while the update-install
// path keeps its existing silence on no-change.
func refreshManagedServiceUnits(out io.Writer) (rewritten int, reported bool) {
	paths, err := rematerializeManagedUnitsFn(func(format string, args ...any) {
		reported = true
		fmt.Fprintf(out, "   - "+format+"\n", args...)
	})
	if err != nil {
		fmt.Fprintf(out, "Warning: could not refresh managed service unit(s): %v\n", err)
		return 0, true
	}
	if len(paths) > 0 {
		fmt.Fprintf(out, "Refreshed managed service unit(s): %s\n", strings.Join(paths, ", "))
		fmt.Fprintln(out, "The new restart policy applies on the next service restart.")
	}
	return len(paths), reported
}

func rollbackUpdate() {
	// citadel#926: self-heal before attempting a rollback swap, for the same
	// reason as installUpdate above.
	if recovered, err := update.RecoverInterruptedSwap(); err != nil {
		fmt.Printf("Warning: interrupted update recovery check failed: %v\n", err)
	} else if recovered {
		fmt.Println("Recovered from an interrupted update before rolling back.")
	}

	if !update.HasPreviousVersion() {
		fmt.Fprintln(os.Stderr, "No previous version available for rollback.")
		os.Exit(1)
	}

	// Show what we're rolling back to
	prevInfo, _ := update.GetPreviousVersionInfo()
	if prevInfo != "" {
		fmt.Printf("Rolling back to: %s", strings.TrimSpace(prevInfo))
	} else {
		fmt.Println("Rolling back to previous version...")
	}

	if err := update.Rollback(); err != nil {
		fmt.Fprintf(os.Stderr, "Error rolling back: %v\n", err)
		os.Exit(1)
	}

	// Update state
	_ = update.MutateState(func(state *update.State) {
		if state.PreviousVersion != "" {
			state.CurrentVersion, state.PreviousVersion = state.PreviousVersion, state.CurrentVersion
		}
	})

	fmt.Println("\nRollback complete.")
	fmt.Println("Run 'citadel version' to verify.")
}

func showUpdateStatus() {
	state, err := loadUpdateStateForStatus(os.Stderr)
	if err != nil {
		os.Exit(1)
	}

	fmt.Println("Citadel CLI Update Status")
	fmt.Println("-------------------------")
	fmt.Printf("Current version:  %s\n", Version)

	if state.PreviousVersion != "" {
		fmt.Printf("Previous version: %s\n", state.PreviousVersion)
	} else {
		fmt.Printf("Previous version: (none)\n")
	}

	if !state.LastCheck.IsZero() {
		fmt.Printf("Last check:       %s\n", state.LastCheck.Format(time.RFC3339))
	} else {
		fmt.Printf("Last check:       (never)\n")
	}

	if !state.LastUpdate.IsZero() {
		fmt.Printf("Last update:      %s\n", state.LastUpdate.Format(time.RFC3339))
	}

	fmt.Printf("Auto-update:      %v\n", state.AutoUpdate)
	fmt.Printf("Channel:          %s\n", state.Channel)

	// Check for available update
	fmt.Println("\nChecking for updates...")
	client := update.NewClient(Version)
	release, err := client.CheckForUpdate()
	if err != nil {
		fmt.Printf("Update check:     failed (%v)\n", err)
	} else if release == nil {
		fmt.Println("Update check:     up to date")
	} else {
		fmt.Printf("Update available: %s\n", release.TagName)
		fmt.Printf("\nRun '%s' to update.\n", update.ManualUpdateCommandFor(update.CurrentBinaryIsHomebrewManaged()))
	}
}

// Keep the error path testable without invoking os.Exit or a release lookup.
func loadUpdateStateForStatus(errOut io.Writer) (*update.State, error) {
	state, err := update.LoadState()
	if err != nil {
		fmt.Fprintf(errOut, "Error loading update state: %v\n", err)
		fmt.Fprintln(errOut, "Repair malformed state with 'citadel update enable' or 'citadel update disable'. Unreadable state requires correcting file access first.")
	}
	return state, err
}

func setAutoUpdate(enabled bool) {
	if err := update.SetAutoUpdate(enabled); err != nil {
		fmt.Fprintf(os.Stderr, "Error saving update state: %v\n", err)
		os.Exit(1)
	}

	if enabled {
		fmt.Println("Automatic updates enabled.")
		fmt.Println("A running 'citadel work' agent will periodically check for and install newer releases.")
	} else {
		fmt.Println("Automatic updates disabled.")
		fmt.Println("Run 'citadel update check' / 'citadel update install' to update manually.")
	}
}

// managedServiceTarget describes a detected managed citadel service whose
// running process has not yet picked up a just-installed binary, plus how to
// restart it.
type managedServiceTarget struct {
	DiscoveryErr error
	Description  string
	RestartCmd   string
	Restart      func() error
	// UserWorker marks the Windows per-user background worker (a supervisor,
	// not a service), so messages use its wording (citadel-cli#1900).
	UserWorker bool
}

// resolveManagedServiceRestartTarget decides whether citadel is currently
// running as a managed service that needs restarting to load a just-installed
// binary. Linux discovers active units by their literal effective ExecStart
// and resolved binary path, without relying on the unit name. Exactly one
// verified match is required and is checked again after the job drain. Other
// platforms use the existing launchd/SCM Manager status abstraction.
//
// Deliberately NOT used: this process's own environment (CITADEL_SERVICE,
// INVOCATION_ID -- see managedByServiceManager in cmd/agent_tools.go). Those
// answer "is *this* process running under a service manager", which is the
// right question for the AGENT_UPDATE handler (it runs inside the worker it
// restarts) but the wrong one here: `citadel update install` run manually
// (e.g. an operator's plain SSH shell) is a different, unrelated process from
// the managed worker, so its own env says nothing about whether a managed
// worker exists on this host -- checking it would make the detection silently
// never fire in exactly the scenario citadel#454 reported.
func resolveManagedServiceRestartTarget() (managedServiceTarget, bool) {
	if runtime.GOOS == "linux" {
		return resolveManagedWorkersTarget(update.GetCurrentBinaryPath, service.DiscoverActiveWorkers)
	}
	// A standard Windows user's worker runs under the per-user supervisor, which
	// no service manager knows about (citadel-cli#1900).
	if runtime.GOOS == "windows" {
		if target, found, decided := resolveUserSupervisorTarget(); decided {
			return target, found
		}
	}

	mgr := service.NewManager()
	st, err := mgr.Status()
	if err != nil {
		return managedServiceTarget{DiscoveryErr: err}, false
	}
	return managedServiceTargetFromManagerStatus(st, mgr)
}

func resolveManagedWorkersTarget(executable func() (string, error), discover func(string) ([]service.ManagedWorker, error)) (managedServiceTarget, bool) {
	path, err := executable()
	if err != nil {
		return managedServiceTarget{DiscoveryErr: err}, false
	}
	refresh := func() ([]service.ManagedWorker, error) { return discover(path) }
	workers, err := refresh()
	if err != nil {
		return managedServiceTarget{DiscoveryErr: err}, false
	}
	return managedServiceTargetFromWorkers(workers, refresh, func(unit service.ManagedUnit) error { return unit.Restart() })
}

func managedServiceTargetFromWorkers(workers []service.ManagedWorker, refresh func() ([]service.ManagedWorker, error), restart func(service.ManagedUnit) error) (managedServiceTarget, bool) {
	if len(workers) == 0 {
		return managedServiceTarget{}, false
	}
	if len(workers) != 1 {
		return managedServiceTarget{DiscoveryErr: fmt.Errorf("multiple active managed workers use this executable")}, false
	}
	worker := workers[0]
	return managedServiceTarget{
		Description: worker.Unit.Description(), RestartCmd: worker.Unit.RestartCommand(),
		Restart: func() error {
			// The in-flight-job drain can take minutes. Revalidate the target
			// after it, rather than restarting a stale or now-ambiguous unit.
			fresh, err := refresh()
			if err != nil || len(fresh) != 1 || fresh[0] != worker {
				return fmt.Errorf("managed worker changed or could not be reverified; no service was restarted")
			}
			return restart(worker.Unit)
		},
	}, true
}

// managedServiceTargetFromManagerStatus is the pure decision given a
// service.ServiceStatus, split out from resolveManagedServiceRestartTarget so
// it can be unit-tested without shelling out to systemctl/launchctl/sc. A
// service that is installed but not currently running has no live process to
// be split-brained with, so it is not a restart target.
func managedServiceTargetFromManagerStatus(st *service.ServiceStatus, mgr service.Manager) (managedServiceTarget, bool) {
	if st == nil || !st.Installed || !st.Running {
		return managedServiceTarget{}, false
	}
	return managedServiceTarget{
		Description: "citadel service",
		// service.Manager doesn't expose a single Restart(); the CLI's own
		// stop+start subcommands are the existing, exact equivalent and are
		// valid on every platform this Manager backs.
		RestartCmd: "citadel service stop && citadel service start",
		Restart: func() error {
			if err := mgr.Stop(); err != nil {
				return err
			}
			return mgr.Start()
		},
	}, true
}

// formatManagedServiceWarning renders the loud, hard-to-miss warning printed
// when a managed service was detected but --restart was not passed.
func formatManagedServiceWarning(target managedServiceTarget) string {
	var b strings.Builder
	sep := strings.Repeat("=", 70)
	fmt.Fprintln(&b, sep)
	if target.UserWorker {
		fmt.Fprintf(&b, "WARNING: citadel is running as a background worker (%s).\n", target.Description)
	} else {
		fmt.Fprintf(&b, "WARNING: citadel is running as a managed service (%s).\n", target.Description)
	}
	fmt.Fprintln(&b, "The binary on disk was updated, but the RUNNING process was NOT")
	fmt.Fprintln(&b, "restarted -- it is still executing the OLD code until you restart it.")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "  Restart now:  %s\n", target.RestartCmd)
	fmt.Fprintln(&b, "  Or next time: citadel update install --restart")
	fmt.Fprint(&b, sep)
	return b.String()
}

// runManagedServiceGate implements the warn-vs-restart decision and all of its
// I/O, with the target resolver, drain step, and output streams injected so it
// is unit-testable without touching systemctl/launchctl/sc, os.Stdout/Stderr,
// or a live worker's /worker endpoint.
//
// drain runs only on the doRestart==true, found==true path, immediately before
// target.Restart() -- see drainManagedServiceBeforeRestart for what it does
// (citadel#887's best-effort in-flight wait). A nil drain skips the wait
// entirely (used by callers/tests that don't exercise it), which is
// byte-identical to the pre-#887 immediate-restart behavior.
func runManagedServiceGate(doRestart bool, resolve func() (managedServiceTarget, bool), drain func(out io.Writer), out, errOut io.Writer) int {
	target, found := resolve()
	if target.DiscoveryErr != nil {
		if doRestart && managedRestartGOOS == "windows" {
			fmt.Fprintf(errOut, "Could not verify a restart target: %v; nothing was restarted. Restart the worker manually: %s.\n", target.DiscoveryErr, userWorkerRestartCmd)
			return 1
		}
		if doRestart {
			fmt.Fprintf(errOut, "Could not verify a managed restart target: discovery failed: %v; no service was restarted. Inspect its unit and restart the worker manually.\n", target.DiscoveryErr)
			return 1
		}
		fmt.Fprintf(errOut, "Warning: managed worker discovery failed: %v. The binary was replaced, but a running worker may still be on the old binary; inspect and restart it manually.\n", target.DiscoveryErr)
		return 0
	}

	if !found {
		if doRestart && managedRestartGOOS == "windows" {
			fmt.Fprintln(errOut, "No running Citadel background worker or service was found for this user; nothing was restarted. Start the worker with 'citadel work --background'.")
			return 1
		}
		if doRestart {
			fmt.Fprintln(errOut, "Could not verify a unique active managed Citadel worker; no service was restarted. Verify its service unit and restart the worker manually.")
			return 1
		}
		return 0
	}

	if !doRestart {
		fmt.Fprintln(out)
		fmt.Fprintln(out, formatManagedServiceWarning(target))
		return 0
	}

	if drain != nil {
		drain(out)
	}

	if target.UserWorker {
		fmt.Fprintf(out, "\nRestarting the background worker (%s) to load the new binary...\n", target.Description)
	} else {
		fmt.Fprintf(out, "\nRestarting managed service (%s) to load the new binary...\n", target.Description)
	}
	if err := target.Restart(); err != nil {
		fmt.Fprintf(errOut, "Error restarting service: %v\n", err)
		fmt.Fprintf(out, "Restart it manually: %s\n", target.RestartCmd)
		return 1
	}
	if target.UserWorker {
		fmt.Fprintln(out, "Background worker restarted; the new binary is now running.")
	} else {
		fmt.Fprintln(out, "Service restarted; the new binary is now running.")
	}
	return 0
}

// managedRestartGOOS picks the platform wording of runManagedServiceGate's
// refusals. A test seam over runtime.GOOS.
var managedRestartGOOS = runtime.GOOS

// managedServiceDrainTimeout bounds how long drainManagedServiceBeforeRestart
// will wait for the running worker's in-flight job count to reach zero before
// giving up and restarting anyway. Package var so tests can shrink it rather
// than sleep for real.
var managedServiceDrainTimeout = 30 * time.Second

// managedServiceDrainPollInterval is how often drainManagedServiceBeforeRestart
// re-polls /worker while waiting.
var managedServiceDrainPollInterval = 2 * time.Second

// workerInFlightFetcher fetches the current in-flight job count from the
// running worker. ok=false means "could not determine" -- unreachable (no
// status listener, connection refused), a 404 (an older worker predating the
// /worker route), or any other probe failure -- and callers must treat that
// as "skip the wait", never as "in_flight is 0".
type workerInFlightFetcher func() (inFlight int64, ok bool)

// fetchWorkerInFlight GETs baseURL+"/worker" and extracts worker.in_flight.
// Split out from defaultWorkerInFlightFetcher (which resolves baseURL via
// resolveStatusPort()) so it is testable against an httptest.Server directly,
// without needing to fake gateway-facts.json resolution.
//
// It reuses the same route/shape probeWorkerPubSubTransport (cmd/status.go)
// already reads (citadel#735): GET /worker serves an in-memory
// WorkerLiveness snapshot and shells out to nothing, so this is cheap enough
// to poll on a short interval without adding load to a busy node.
func fetchWorkerInFlight(baseURL string) (int64, bool) {
	body, err := httpGetBodyErr(&http.Client{Timeout: pubSubProbeCheapTimeout}, baseURL+"/worker")
	if err != nil {
		// Covers: connection refused (no status listener -- e.g. --status-port 0),
		// a 404 (an older worker predating the /worker route), a timeout, and any
		// other non-2xx. None of these distinguish "definitely zero in-flight" from
		// "we simply could not ask" -- the caller must degrade, not block.
		return 0, false
	}
	var payload struct {
		Worker *struct {
			InFlight int64 `json:"in_flight"`
		} `json:"worker"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Worker == nil {
		return 0, false
	}
	return payload.Worker.InFlight, true
}

// defaultWorkerInFlightFetcher is the production workerInFlightFetcher: it
// resolves the local status server's port the same way probeWorkerPubSubTransport
// does (resolveStatusPort, cmd/work_attach.go) and reads /worker over loopback.
func defaultWorkerInFlightFetcher() (int64, bool) {
	port := resolveStatusPort()
	if port <= 0 {
		return 0, false
	}
	return fetchWorkerInFlight(fmt.Sprintf("http://127.0.0.1:%d", port))
}

// drainManagedServiceBeforeRestart is the best-effort wait for the managed
// worker's in-flight job count to reach zero before an operator's --restart
// cuts it off (citadel#887, a follow-up to citadel#454/#886).
//
// GET /worker (citadel#735) is what makes this tractable at all from a
// separate, short-lived CLI process: it serves the running worker's own
// WorkerState.InFlight from an in-memory snapshot, so `citadel update install
// --restart` can now observe roughly what the AGENT_UPDATE/auto-updater paths
// already drain for internally. It is still NOT a hard gate, on purpose:
//   - fetch returning ok=false (no status listener, an older worker with no
//     /worker route, a timeout, ...) is NOT evidence of zero in-flight jobs --
//     it is "could not determine", so this returns immediately and lets the
//     restart proceed exactly as it did before #887. Blocking on an unreadable
//     signal would be worse than the abrupt-restart status quo: an operator
//     running --restart on a node with no status server enabled would get a
//     command that hangs for the full timeout every single time, forever, for
//     no benefit.
//   - if in-flight jobs never reach zero within timeout, this restarts anyway
//     (an operator who passed --restart wants the new binary running; refusing
//     forever because a long job never finishes would defeat that ask).
//
// out is written to for progress so the wait is observable without a
// --verbose flag; pass io.Discard to suppress it (there is no nil-writer
// special case, matching every other I/O injection point in this file).
func drainManagedServiceBeforeRestart(fetch workerInFlightFetcher, timeout, pollInterval time.Duration, out io.Writer) {
	deadline := time.Now().Add(timeout)
	for {
		inFlight, ok := fetch()
		if !ok {
			fmt.Fprintln(out, "Could not read the in-flight job count from the running worker "+
				"(no /worker route, or nothing listening on the status port); restarting without waiting.")
			return
		}
		if inFlight == 0 {
			return
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(out, "Timed out after %s waiting for %d in-flight job(s) to finish; restarting anyway.\n",
				timeout, inFlight)
			return
		}
		fmt.Fprintf(out, "Waiting for %d in-flight job(s) to finish before restarting (up to %s)...\n",
			inFlight, timeout)
		time.Sleep(pollInterval)
	}
}

// warnOrRestartManagedService is the manual-CLI-path counterpart to the
// AGENT_UPDATE job handler's self-restart (internal/worker/agent_update.go)
// and the AutoUpdater (internal/update/autoupdater.go) -- both of those
// already drain, wait for idle, and syscall.Exec-restart on their own. This
// closes the one remaining gap: `citadel update install` run by hand
// (citadel#454). doRestart mirrors updateInstallRestart's default-false,
// opt-in-only contract; it is a parameter (not a direct flag read) so this
// function is unit-testable.
//
// The drain closure wires defaultWorkerInFlightFetcher into
// drainManagedServiceBeforeRestart (citadel#887) with the package-level
// timeout/poll-interval vars above; runManagedServiceGate only invokes it on
// the doRestart==true, found==true path.
func warnOrRestartManagedService(doRestart bool) error {
	drain := func(out io.Writer) {
		drainManagedServiceBeforeRestart(defaultWorkerInFlightFetcher, managedServiceDrainTimeout, managedServiceDrainPollInterval, out)
	}
	code := runManagedServiceGate(doRestart, resolveManagedServiceRestartTarget, drain, os.Stdout, os.Stderr)
	if code != 0 {
		return fmt.Errorf("managed service restart refused or failed (exit %d)", code)
	}
	return nil
}

func reportManualManagedUpdateDiagnostics(out io.Writer, checks []service.WorkerUpdateDiagnostic, note string, explicit bool) {
	if !explicit {
		note = ""
	}
	reportManagedUpdateWarnings(out, checks, note)
}

func reportManagedUpdateWarnings(out io.Writer, checks []service.WorkerUpdateDiagnostic, note string) {
	if note != "" {
		fmt.Fprintf(out, "Worker update permissions unverified: %s\n", note)
	}
	for _, check := range checks {
		if check.AutoUpdateDisabled {
			fmt.Fprintf(out, "[INFO] Worker update policy: %s runs as %q; binary owner %q, install directory %q: %s\n", check.Unit, check.WorkerUser, check.BinaryOwner, check.Directory, check.Detail)
		} else if check.Warning {
			fmt.Fprintf(out, "Worker update capability: %s runs as %q; binary owner %q, install directory %q: %s\n", check.Unit, check.WorkerUser, check.BinaryOwner, check.Directory, check.Detail)
		}
	}
}

// CheckForUpdateInBackground performs a background update check during citadel work
// This is called from work.go and should not block
func CheckForUpdateInBackground() {
	state, err := update.LoadState()
	if err != nil || !update.ShouldCheck(state) {
		return
	}

	client := update.NewClient(Version)
	release, err := client.CheckForUpdate()

	// Update last check time regardless of result
	_ = update.MutateState(update.UpdateLastCheck)

	if err != nil || release == nil {
		return
	}

	// Notify user (don't auto-install)
	fmt.Printf("   - Update available: %s (run '%s')\n", release.TagName, update.ManualUpdateCommandFor(update.CurrentBinaryIsHomebrewManaged()))
}
