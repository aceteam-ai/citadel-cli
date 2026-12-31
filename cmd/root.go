// cmd/root.go
/*
Copyright © 2025 AceTeam <dev@aceteam.ai>
*/
package cmd

import (
	"fmt"
	"os"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/catrust"
	"github.com/aceteam-ai/citadel-cli/internal/clilog"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/aceteam-ai/citadel-cli/internal/tmux"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// getEnvOrDefault returns the value of an environment variable or a default value
func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

var cfgFile string
var nexusURL string
var authServiceURL string
var caCertPath string
var debugMode bool
var noColorGlobal bool

// noAutoUpdate, when set via the --no-auto-update persistent flag (or the
// CITADEL_NO_AUTO_UPDATE env var), opts this invocation out of every automatic
// update check and install. It exists so a hand-copied dev/test binary is not
// silently replaced by a release before it can be exercised. Explicit
// `citadel update` is unaffected.
var noAutoUpdate bool

// noMouse, when set, disables terminal mouse reporting in the control center for
// the current session, overriding the persisted preference. Users set it to keep
// their terminal's native drag-to-copy working.
var noMouse bool

// debugToStderr forces debug console output to stderr instead of stdout.
// Set by commands that use stdout as a transport (e.g., MCP).
var debugToStderr bool

// deferredUpdateNotification stores update info when TUI will handle the display
var deferredUpdateNotification string

// Log writes a message to the date-based log file and optionally to the console
// if debug mode is enabled. It always persists to file (see internal/clilog),
// but only prints to console with --debug.
func Log(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)

	// Always persist to the dated, append-only log file.
	clilog.Write("", msg)

	// Print to console only if debug mode is enabled.
	if debugMode {
		timeStr := time.Now().Format("15:04:05")
		if debugToStderr {
			fmt.Fprintf(os.Stderr, "[%s] [CITADEL] %s\n", timeStr, msg)
		} else {
			fmt.Printf("[%s] [CITADEL] %s\n", timeStr, msg)
		}
	}
}

// Debug is an alias for Log (for backward compatibility).
// It always logs to file, and prints to console only if --debug is enabled.
func Debug(format string, args ...interface{}) {
	Log(format, args...)
}

func invocationSummary(cmd *cobra.Command, args []string) string {
	fullCmd := "citadel"
	if cmd.Name() != "citadel" {
		fullCmd += " " + cmd.Name()
	}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if f.Name != "debug" {
			fullCmd += " --" + f.Name
		}
	})
	if len(args) > 0 {
		fullCmd += fmt.Sprintf(" (%d positional arguments)", len(args))
	}
	return fullCmd
}

// Only the root-owned firewall setup leaves can run before node startup.
func isSandboxFirewallCommand(cmd *cobra.Command) bool {
	switch cmd.CommandPath() {
	case "citadel sandbox-firewall install", "citadel sandbox-firewall apply":
		return true
	default:
		return false
	}
}

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "citadel",
	Short: "Citadel is the agent for the AceTeam Sovereign Compute Fabric",
	Long: `Connect your hardware to AceTeam with a single command.

Just run 'citadel' — it handles login, network connection, and launches the
control center. All other subcommands are for scripting and advanced use.`,
	Version: Version,
	Run:     runRootCitadel,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		// Offline pack evaluation must not install CA trust, repair/update a
		// binary, touch node state, or contact the fabric before reading files.
		// Keep this exact leaf exception narrow: stream serve still inherits
		// the ordinary agent initialization. Covered by stream command tests.
		if cmd.CommandPath() == "citadel stream eval" {
			return
		}
		if cmd.CommandPath() == "citadel session attach" {
			// Explicit read-only viewing skips mutating agent startup only.
			return
		}
		// A run profile (the hpc profile, aceteam#12715) is selected and
		// validated right after the two exact-leaf exemptions above (which do
		// no startup work) and before every other startup step, so no path
		// under it reads host config, repairs or checks for an update, or
		// contacts the fabric with host state.
		if handled, err := applyRunProfile(cmd, args); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(2)
		} else if handled {
			return
		}
		// Read-only housekeeping consumes supplied metadata or an explicit
		// journal selection. Keep profile admission above it; no node startup.
		if isHousekeepingReadOnlyCommand(cmd) {
			return
		}
		// Explicit owner-only seat metadata and the read-only harness listing
		// must not bootstrap CA trust, read device credentials, repair an update
		// or start the updater/logging. This follows profile admission so HPC's
		// positive list stays closed.
		if isHarnessLocalCLI(cmd) {
			return
		}
		// A capped local test run reads no node state and contacts nothing
		// (citadel-cli#1785); it also follows profile admission.
		if isTestrunCommand(cmd) {
			return
		}
		// The CI runner supervisor runs as the dedicated CI account, and its
		// provision/firewall leaves run as root from a unit or an operator.
		// None of them may install CA trust, repair or check for an update, or
		// touch node state (citadel-cli#1536).
		if isCIRunnerCommand(cmd) {
			return
		}
		// The root-owned sandbox firewall setup must work before node startup.
		if isSandboxFirewallCommand(cmd) {
			return
		}
		// The workspace helper runs inside an isolated container and has no
		// node identity or startup state. Its only transport is a mounted
		// owner-only socket to the node's held egress guard. Profile admission
		// above this guard still applies to the helper.
		if isWorkspaceProxyShimCommand(cmd) {
			return
		}
		// The desktop tray polls this read-only state, also in local mode.
		if isWorkerStateCommand(cmd) {
			return
		}
		// The extraction plan only reads the tree it is given: no node startup,
		// no update check, nothing written. Profile admission stays above it.
		if isExtractPlanCommand(cmd) {
			return
		}
		// MCP command uses stdout as JSON-RPC transport -- any non-protocol
		// output there corrupts the stream. Redirect debug to stderr FIRST,
		// before any Log()/Debug() call in this function -- including
		// RecoverInterruptedSwap() below (citadel#934: it used to run before
		// this check, so its Debug()/Log() calls could land on stdout and
		// corrupt the JSON-RPC stream under `--debug citadel mcp`).
		if cmd.Name() == "mcp" || isMemoryHookCommand(cmd) || isLaneBindCommand(cmd) || isLaneACPRunCommand(cmd) {
			debugToStderr = true
		}

		// Private control-plane trust must be installed before the updater,
		// device auth, or Tailscale performs the process's first TLS root load.
		// Go caches that pool, so doing this later cannot repair userspace tsnet.
		// Local commands skip startup network work: no CA trust preparation,
		// interrupted-update repair, or root update check. The setup owner runs
		// its daily signed release check; model commands download on request.
		// The hpc login-node commands (launch, setup) only write a batch script
		// or a virtualenv; like local mode they skip CA trust and update checks.
		if isLocalModeCommand(cmd) || isHPCLoginCommand(cmd.CommandPath()) || isExplorerSetupLaunch(cmd, args) {
			if cmd == localSetupCmd && localSetupAppHosted {
				debugToStderr = true
			}
			network.SetLogf(Debug)
			if noColorGlobal || os.Getenv("NO_COLOR") != "" {
				color.NoColor = true
			}
			Log("command: %s", invocationSummary(cmd, args))
			return
		}

		if err := preparePrivateCATrust(cmd); err != nil {
			fmt.Fprintf(os.Stderr, "Error: configure private CA trust: %v\n", err)
			os.Exit(1)
		}

		// citadel#926: repair a Windows binary swap interrupted mid-update
		// (a kill between atomicReplaceWindows's two renames can leave no
		// binary at all at the running executable's path). Runs before
		// anything else (other than the debugToStderr routing above) so a
		// self-healed binary is what serves the rest of this invocation.
		// No-op on every other OS and when nothing needs recovering;
		// best-effort -- a failure here must never block the command the
		// user actually asked for.
		if recovered, err := update.RecoverInterruptedSwap(); err != nil {
			Debug("interrupted update recovery check failed: %v", err)
		} else if recovered {
			Log("recovered from an interrupted update")
		}

		// --runtime overrides container-runtime auto-detection (#636). Export it
		// so the catalog selector sees it without threading a flag through the
		// 13 call sites that resolve a runtime.
		if containerRuntimeFlag != "" {
			os.Setenv(catalog.RuntimeOverrideEnv, containerRuntimeFlag)
		}

		// Route the network engine's diagnostics into the CLI log for EVERY
		// command, not just the two that remembered to ask (#662).
		//
		// internal/network's logf defaults to a no-op, so a command that skipped
		// this discarded backend-state transitions, control-plane auth results
		// and route/DNS reconfiguration -- the exact lines that turn "Error:
		// timeout waiting for network connection" into a diagnosis. In #643 that
		// opaque line was a node parked in NeedsLogin, and `Switching ipn state
		// NoState -> NeedsLogin` had been generated and thrown away the whole
		// time.
		//
		// Wired here rather than per-command because a checklist of 18 bring-up
		// sites cannot hold: a missing call is invisible until someone is already
		// debugging a production problem with no output to read. PersistentPreRun
		// runs before any command's Run, so this precedes every Connect /
		// EnsureConnected / VerifyOrReconnect. Note for future commands: if you
		// ever give a subcommand its OWN PersistentPreRun, cobra runs only the
		// closest one in the chain and this wiring is lost -- call
		// rootCmd.PersistentPreRun from it.
		//
		// Debug routes to the dated log file always and to the console only under
		// --debug, so this costs nothing at the terminal.
		network.SetLogf(Debug)
		tmux.SetLogf(Debug)

		// Handle global --no-color flag and NO_COLOR env var
		if noColorGlobal || os.Getenv("NO_COLOR") != "" {
			color.NoColor = true
		}

		// Always log the command (Log() handles console output based on --debug)
		Log("command: %s", invocationSummary(cmd, args))

		// Check for updates (skip for update/version/help commands). A bare
		// non-interactive invocation has a stable one-line status contract; a
		// cached update banner before that line would corrupt pipes and scripts.
		cmdName := cmd.Name()
		parentName := ""
		if cmd.Parent() != nil {
			parentName = cmd.Parent().Name()
		}
		bareNonInteractive := cmdName == "citadel" && len(args) == 0 && !bareInvocationIsInteractive()
		skipUpdateCheck := bareNonInteractive ||
			cmdName == "update" || parentName == "update" ||
			cmdName == "version" || cmdName == "help" ||
			isMemoryHookCommand(cmd) || isLaneBindCommand(cmd) || isLaneACPRunCommand(cmd) ||
			autoUpdateOptedOut()

		// Detect if we're about to launch TUI control center
		// In this case, suppress stdout printing and defer to TUI activity log
		isTUIContext := cmdName == "citadel" && len(args) == 0 && bareInvocationIsInteractive()

		// MCP uses stdout as transport -- suppress update print to stdout.
		if cmdName == "mcp" || isMemoryHookCommand(cmd) {
			isTUIContext = true
		}

		if !skipUpdateCheck {
			checkForUpdateOnStartupFn(isTUIContext)
		}
	},
}

// isLocalModeCommand reports whether cmd is `citadel local` or one of its
// subcommands.
func isLocalModeCommand(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == "local" && c.Parent() != nil && c.Parent().Parent() == nil {
			return true
		}
	}
	return false
}

// isExplorerSetupLaunch is a bare `citadel` started by a double-click, which
// opens the local setup page and so is a local-mode invocation.
func isExplorerSetupLaunch(cmd *cobra.Command, args []string) bool {
	return cmd.Parent() == nil && len(args) == 0 && launchedFromExplorer()
}

func isMemoryHookCommand(cmd *cobra.Command) bool {
	if cmd == nil || (cmd.Name() != "recall" && cmd.Name() != "capture") {
		return false
	}
	return cmd.Parent() != nil && cmd.Parent().Name() == "memory"
}

// isLaneACPRunCommand: stdout is the event stream, and a session must not be
// interrupted by a startup update check.
func isLaneACPRunCommand(cmd *cobra.Command) bool {
	return cmd != nil && cmd.CommandPath() == "citadel lane acp-run"
}

func isLaneBindCommand(cmd *cobra.Command) bool {
	return cmd != nil && cmd.CommandPath() == "citadel lane bind"
}

// checkForUpdateOnStartupFn lets the root invocation path be tested without
// reading or writing the real update cache. Production always uses the real
// checker; tests replace it only to prove a bare status invocation suppresses
// the checker before it could print a cached banner.
var checkForUpdateOnStartupFn = checkForUpdateOnStartup

// autoUpdateOptedOut reports whether the user has opted out of automatic update
// checks/installs for this invocation, via the --no-auto-update persistent flag
// or a truthy CITADEL_NO_AUTO_UPDATE env var. It gates the notify-only startup
// check (skipUpdateCheck) as well as the auto-install paths.
func autoUpdateOptedOut() bool {
	return noAutoUpdate || update.IsTruthy(os.Getenv("CITADEL_NO_AUTO_UPDATE"))
}

// autoUpdateAllowed reports whether an automatic update *install* should run for
// this process: false when the user opted out (--no-auto-update /
// CITADEL_NO_AUTO_UPDATE) or when the running binary is a locally-built dev
// build rather than a real release tag. Explicit `citadel update` bypasses this.
func autoUpdateAllowed() bool {
	return update.ShouldAutoInstall(Version, noAutoUpdate, os.Getenv("CITADEL_NO_AUTO_UPDATE"))
}

// checkForUpdateOnStartup shows cached update notification and triggers background check.
// Non-blocking: shows cached result immediately, runs network check in background.
// When silent=true, the notification is stored in deferredUpdateNotification for TUI display
// instead of printing directly to stdout (which would corrupt the TUI).
func checkForUpdateOnStartup(silent bool) {
	state, err := update.LoadState()
	if err != nil {
		return
	}

	// Show cached update notification only if the cached version is strictly newer (semver).
	// A simple != check would incorrectly suggest a downgrade when the cached value is older
	// than the running binary (e.g. binary updated but cached state is stale).
	if state.AvailableUpdate != "" {
		newer, err := update.IsNewerVersion(Version, state.AvailableUpdate)
		if err == nil && newer {
			if silent {
				deferredUpdateNotification = state.AvailableUpdate
			} else {
				fmt.Printf("\n📦 Update available: %s → %s (run '%s')\n\n", Version, state.AvailableUpdate, update.ManualUpdateCommandFor(update.CurrentBinaryIsHomebrewManaged()))
			}
		}
	}

	// Run background check if needed (non-blocking)
	if update.ShouldCheck(state) {
		go func() {
			client := update.NewClientWithTimeout(Version, 5*time.Second)
			release, err := client.CheckForUpdate()

			// Re-read under the cross-process transaction after the network call;
			// a preference may have changed while the check was in flight.
			_ = update.MutateState(func(state *update.State) {
				update.UpdateLastCheck(state)
				if err == nil && release != nil {
					state.AvailableUpdate = release.TagName
				} else if err == nil {
					state.AvailableUpdate = ""
				}
			})
		}()
	}
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	hideAdvancedCommands()
	if err := hpcEarlyRefusal(rootCmd, os.Args[1:], os.Getenv); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(2)
	}
	// Started by the Windows Service Control Manager: run the command under
	// an SCM handler so the service reaches RUNNING and Stop/Shutdown take the
	// graceful shutdown path (citadel-cli#1579). Any other launch runs as before.
	if handled, code := service.RunAsWindowsService(executeRootCommand); handled {
		os.Exit(code)
	}
	if code := executeRootCommand(); code != 0 {
		os.Exit(code)
	}
}

// executeRootCommand runs the cobra root command and returns its exit code.
func executeRootCommand() int {
	if err := rootCmd.Execute(); err != nil {
		return 1
	}
	return 0
}

// GetRootCmd returns the root command for documentation generation.
func GetRootCmd() *cobra.Command {
	return rootCmd
}

var containerRuntimeFlag string

func init() {
	// cobra's Windows preExecHook exits with "This is a command line tool" when
	// the process was started by Explorer, before any of our code runs. The
	// Explorer launch is handled by runRootCitadel (guided setup), so disable it.
	cobra.MousetrapHelpText = ""

	// Here you will define your flags and configuration settings.
	// Cobra supports persistent flags, which, if defined here,
	// will be global for your application.

	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "", "config file (default is $HOME/.citadel-cli.yaml)")
	rootCmd.PersistentFlags().StringVar(&nexusURL, "nexus", "https://nexus.aceteam.ai", "The URL of the AceTeam Nexus server")
	rootCmd.PersistentFlags().StringVar(&serverURLFlag, "server", "", "AceTeam control-plane URL or host (or CITADEL_SERVER)")
	rootCmd.PersistentFlags().StringVar(&authServiceURL, "auth-service", getEnvOrDefault("CITADEL_AUTH_HOST", defaultControlPlaneServer), "Compatibility alias for --server")
	rootCmd.PersistentFlags().StringVar(&caCertPath, "ca-cert", getEnvOrDefault(catrust.EnvCACert, ""), "Trust this private CA for a self-hosted auth service and Nexus (Linux)")
	rootCmd.PersistentFlags().BoolVar(&debugMode, "debug", false, "Enable debug output")
	rootCmd.PersistentFlags().BoolVar(&noColorGlobal, "no-color", false, "Disable colorized output")
	rootCmd.PersistentFlags().StringVar(&containerRuntimeFlag, "runtime", "", "Container runtime for module containers: docker or podman (default: auto-detect)")
	rootCmd.PersistentFlags().BoolVar(&noAutoUpdate, "no-auto-update", false, "Disable automatic update checks and installs for this run (or set CITADEL_NO_AUTO_UPDATE=1)")
	rootCmd.Flags().BoolVar(&noMouse, "no-mouse", false, "Disable control-center mouse control (keeps terminal drag-to-copy)")

	// Hide persistent flags that are only for dev/scripting
	rootCmd.PersistentFlags().MarkHidden("config")
	rootCmd.PersistentFlags().MarkHidden("nexus")
	rootCmd.PersistentFlags().MarkHidden("auth-service")
}

// hideAdvancedCommands marks dev/scripting commands as hidden from default help.
// Call this after all init() functions have registered their commands.
func hideAdvancedCommands() {
	visible := map[string]bool{
		"status":  true,
		"whoami":  true,
		"update":  true,
		"version": true,
		"help":    true,
		"mcp":     true,
	}
	for _, cmd := range rootCmd.Commands() {
		if !visible[cmd.Name()] {
			cmd.Hidden = true
		}
	}
}
