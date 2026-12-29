// cmd/app.go
// Modular app catalog commands for deploying developer tools on Citadel nodes.
package cmd

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"text/tabwriter"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/apps"
	internalServices "github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

var appCmd = &cobra.Command{
	Use:     "app",
	Aliases: []string{"apps"},
	Short:   "Manage developer tool apps on this node",
	Long: `Install, manage, and remove developer tool applications on your Citadel node.

Apps run as Docker containers and are accessible via your browser. Data is
persisted in ~/.citadel/apps/<name>/data/ so it survives restarts.

Available apps: code-server, jupyter, filebrowser, ollama-webui`,
}

var appListCmd = &cobra.Command{
	Use:   "list",
	Short: "Show available apps with install status",
	RunE:  runAppList,
}

var appInstallCmd = &cobra.Command{
	Use:   "install <name>",
	Short: "Deploy an app on this node",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppInstall,
}

var appStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show running apps and their ports",
	RunE:  runAppStatus,
}

var appStopCmd = &cobra.Command{
	Use:   "stop <name>",
	Short: "Stop a running app",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppStop,
}

var appStartCmd = &cobra.Command{
	Use:   "start <name>",
	Short: "Start a previously stopped app",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppStart,
}

var appUninstallKeepData bool
var appHostNetwork bool
var appCommandRunner = func() apps.CommandRunner { return apps.ExecRunner{} }
var appNativeOllama = webUIUsesNativeOllama

var appUninstallCmd = &cobra.Command{
	Use:   "uninstall <name>",
	Short: "Remove an app, its container, and data",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppUninstall,
}

func init() {
	rootCmd.AddCommand(appCmd)
	appCmd.AddCommand(appListCmd)
	appCmd.AddCommand(appInstallCmd)
	appCmd.AddCommand(appStatusCmd)
	appCmd.AddCommand(appStopCmd)
	appCmd.AddCommand(appStartCmd)
	appCmd.AddCommand(appUninstallCmd)

	appUninstallCmd.Flags().BoolVar(&appUninstallKeepData, "keep-data", false,
		"Preserve the app's data directory instead of deleting it")
	appInstallCmd.Flags().BoolVar(&appHostNetwork, "host-network", false,
		"Opt in to host networking for a native Linux Ollama web UI; it shares the host network namespace and can reach other loopback-only services (use citadel-managed Ollama to avoid this)")
}

// webUIStartupRecoveryTimeout bounds node-startup recovery of an interrupted
// web UI install. Recovery never pulls at startup; this also covers a docker
// command that hangs.
const webUIStartupRecoveryTimeout = 2 * time.Minute

// reconcileInstalledWebUI is best effort during node startup. An app migration
// failure must not prevent the node from serving its other jobs.
func reconcileInstalledWebUI(ctx context.Context) {
	runner := appCommandRunner()
	state, err := apps.LoadState()
	if err != nil {
		Log("web UI migration: could not load app state: %v", err)
		return
	}
	if _, installed := state.Get("ollama-webui"); !installed {
		return
	}
	native := appNativeOllama()
	recoverCtx, cancel := context.WithTimeout(ctx, webUIStartupRecoveryTimeout)
	notice, err := apps.RecoverPendingWebUI(recoverCtx, runner, state, apps.PendingRecoveryOptions{Native: native})
	cancel()
	if err != nil {
		Log("web UI recovery: %v", err)
		return
	}
	if notice != "" {
		Log("%s", notice)
	}
	if notice, err := apps.NativeWebUIStatusNotice(ctx, runner, state, native); err == nil && notice != "" {
		Log("%s", notice)
		if installed, _ := state.Get("ollama-webui"); !installed.HostNetwork {
			return
		}
	}
	if err := reconcileWebUIWithStatus(ctx, runner, state, native); err != nil {
		Log("web UI migration: %v", err)
		return
	}
}

func webUIUsesNativeOllama() bool {
	return webUIUsesNativeOllamaWith(
		func() bool { return apps.ComposeOllamaAvailable(context.Background(), apps.ExecRunner{}) },
		func() bool { return internalServices.IsNativeServiceServing("ollama") },
	)
}

func webUIUsesNativeOllamaWith(composeAvailable, nativeServing func() bool) bool {
	manifest, _, err := findAndReadManifest()
	if err == nil && manifest != nil {
		for _, service := range manifest.Services {
			if service.Name == "ollama" {
				return determineServiceType(service) == internalServices.ServiceTypeNative
			}
		}
	}
	if composeAvailable() {
		return false
	}
	return nativeServing()
}

func requireNativeWebUIOptIn(native, opted, persisted bool) error {
	if native && runtime.GOOS == "linux" && !opted && !persisted {
		return fmt.Errorf("native Linux Ollama web UI requires explicit --host-network: it shares the host network namespace and can reach other loopback-only services; use citadel-managed Ollama instead")
	}
	return nil
}

func saveHostNetworkOptIn(state *apps.State, previous apps.InstalledApp) error {
	updated := previous
	updated.HostNetwork = true
	state.Set(updated)
	if err := state.Save(); err != nil {
		state.Set(previous)
		return fmt.Errorf("could not save web UI host-network choice: %w", err)
	}
	return nil
}

func reconcileWebUIWithStatus(ctx context.Context, runner apps.CommandRunner, state *apps.State, native bool) error {
	err := apps.ReconcileOllamaWebUI(ctx, runner, state, native)
	latest, loadErr := apps.LoadState()
	if loadErr != nil {
		return fmt.Errorf("could not reload web UI state: %w", loadErr)
	}
	installed, ok := latest.Get("ollama-webui")
	if !ok {
		return err
	}
	message := ""
	if err != nil {
		message = err.Error()
	}
	if installed.NetworkError != message {
		installed.NetworkError = message
		latest.Set(installed)
		if saveErr := latest.Save(); saveErr != nil {
			if err != nil {
				return fmt.Errorf("%w; could not save web UI status: %v", err, saveErr)
			}
			return fmt.Errorf("could not save web UI status: %w", saveErr)
		}
	}
	// The status save used a separate snapshot. Refresh this app and its
	// save baseline together so a later migration does not see our own status
	// update as a conflicting writer.
	if refreshErr := state.RefreshApp("ollama-webui"); refreshErr != nil {
		if err != nil {
			return fmt.Errorf("%w; could not refresh web UI status: %v", err, refreshErr)
		}
		return fmt.Errorf("could not refresh web UI status: %w", refreshErr)
	}
	return err
}

// installAppWithRecord persists the chosen port and network mode before a
// host-network container starts. An interrupted run leaves an inspectable
// pending record rather than an unrecorded host-network container.
func installAppWithRecord(ctx context.Context, runner apps.CommandRunner, state *apps.State, manifest apps.AppManifest, hostPort int, dataDir string, hostNetwork bool) error {
	name := manifest.Name
	container := apps.ContainerName(name)
	pending := apps.InstalledApp{Name: name, Image: manifest.Image, HostPort: hostPort, HostNetwork: hostNetwork}
	if name == "ollama-webui" && hostNetwork {
		attempt, err := apps.NewPendingAttempt()
		if err != nil {
			return err
		}
		manifest = apps.PendingWebUIManifest(attempt)
		pending.Image = manifest.Image
		pending.PendingAttempt = attempt
	}
	if hostNetwork {
		state.Set(pending)
		if err := state.Save(); err != nil {
			state.Remove(name)
			return fmt.Errorf("failed to save pending app state: %w", err)
		}
	}
	dropPending := func(cause error) error {
		state.Remove(name)
		if saveErr := state.Save(); saveErr != nil {
			state.Set(pending)
			return fmt.Errorf("%w; pending app state could not be removed: %v", cause, saveErr)
		}
		return cause
	}
	containerID, err := apps.Install(ctx, runner, manifest, hostPort, dataDir)
	if err != nil {
		if apps.ContainerNameConflict(err) {
			// The name was taken before this run, so the container is not ours
			// and the pending record must not point recovery or uninstall at it.
			cause := fmt.Errorf("failed to start container: %s", apps.ConflictGuidance(name))
			if hostNetwork {
				return dropPending(cause)
			}
			return cause
		}
		if hostNetwork {
			// docker run may create the named container before returning an error.
			// Keep the record whenever a container may exist so recovery can inspect it.
			output, inspectErr := runner.Run(ctx, "docker", "inspect", "--format", "{{.Id}}", container)
			if !apps.ContainerAbsent(output, inspectErr) {
				return fmt.Errorf("failed to start container: %w; pending app state remains for recovery: run citadel app start %s", err, name)
			}
			return dropPending(fmt.Errorf("failed to start container: %w", err))
		}
		return fmt.Errorf("failed to start container: %w", err)
	}
	pending.ContainerID = containerID
	state.Set(pending)
	if err := state.Save(); err != nil {
		if !hostNetwork {
			// Nothing for this app reached disk, so there is no pending record:
			// the only leftover can be the container itself.
			state.Remove(name)
			if output, removeErr := runner.Run(ctx, "docker", "rm", "-f", container); removeErr != nil && !apps.ContainerAbsent(output, removeErr) {
				return fmt.Errorf("failed to save app state: %w; container %s is running but not recorded in app state and could not be removed (%v); "+
					"remove it with: docker rm -f %s, then run citadel app install %s again (app data is kept)", err, container, removeErr, container, name)
			}
			return fmt.Errorf("failed to save app state: %w; the new container was removed, run citadel app install %s again", err, name)
		}
		pending.ContainerID = ""
		state.Set(pending)
		if _, removeErr := runner.Run(ctx, "docker", "rm", "-f", container); removeErr != nil {
			return fmt.Errorf("failed to save app state: %w; container removal failed: %v; pending record remains and container %s carries this install's label, "+
				"so citadel app start %s adopts it", err, removeErr, container, name)
		}
		state.Remove(name)
		if cleanupErr := state.Save(); cleanupErr != nil {
			state.Set(pending)
			return fmt.Errorf("failed to save app state: %w; container removed but pending record remains: %v", err, cleanupErr)
		}
		return fmt.Errorf("failed to save app state: %w; container and pending record removed", err)
	}
	return nil
}

// runAppList shows the catalog with install status.
func runAppList(cmd *cobra.Command, args []string) error {
	state, err := apps.LoadState()
	if err != nil {
		return fmt.Errorf("failed to load app state: %w", err)
	}

	ctx := context.Background()
	runner := appCommandRunner()

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	defer w.Flush()

	bold := color.New(color.Bold)
	bold.Fprintf(w, "NAME\tDESCRIPTION\tSTATUS\tPORT\n")

	for _, name := range apps.List() {
		manifest, _ := apps.Lookup(name)
		installed, isInstalled := state.Get(name)

		statusStr := color.New(color.FgWhite).Sprint("available")
		portStr := "-"

		if isInstalled {
			dockerStatus := apps.ContainerStatus(ctx, runner, name)
			switch dockerStatus {
			case "running":
				statusStr = color.New(color.FgGreen).Sprint("running")
			case "exited":
				statusStr = color.New(color.FgYellow).Sprint("stopped")
			default:
				statusStr = color.New(color.FgRed).Sprint(dockerStatus)
			}
			portStr = fmt.Sprintf("%d", installed.HostPort)
		}

		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", name, manifest.Description, statusStr, portStr)
	}

	return nil
}

// runAppInstall deploys an app.
func runAppInstall(cmd *cobra.Command, args []string) error {
	if override := resolveNodeDirOverride(); override != "" {
		return fmt.Errorf("app install does not support --node-dir/CITADEL_NODE_DIR")
	}
	appName := args[0]
	if appHostNetwork && appName != "ollama-webui" {
		return fmt.Errorf("--host-network is only available for ollama-webui")
	}

	manifest, ok := apps.Lookup(appName)
	if !ok {
		return fmt.Errorf("unknown app: %s\nRun 'citadel app list' to see available apps", appName)
	}
	nativeWebUI := appName == "ollama-webui" && appNativeOllama()
	if appName == "ollama-webui" {
		manifest = apps.OllamaWebUIManifest(nativeWebUI)
	}
	if appHostNetwork && (!nativeWebUI || runtime.GOOS != "linux") {
		return fmt.Errorf("--host-network requires native Ollama on Linux")
	}

	ctx := context.Background()
	runner := appCommandRunner()

	// Check Docker availability.
	if err := apps.DockerAvailable(ctx, runner); err != nil {
		return err
	}

	// Load state.
	state, err := apps.LoadState()
	if err != nil {
		return fmt.Errorf("failed to load app state: %w", err)
	}

	// Check if already installed.
	if existing, installed := state.Get(appName); installed {
		if appName == "ollama-webui" {
			if existing.ContainerID == "" {
				notice, err := apps.RecoverPendingWebUI(ctx, runner, state, apps.PendingRecoveryOptions{Native: nativeWebUI, AllowPull: true})
				if err != nil {
					return err
				}
				if notice != "" {
					fmt.Println(notice)
				}
				existing, _ = state.Get(appName)
			}
			previous := existing
			if err := requireNativeWebUIOptIn(nativeWebUI, appHostNetwork, existing.HostNetwork); err != nil {
				return err
			}
			if appHostNetwork {
				if err := saveHostNetworkOptIn(state, previous); err != nil {
					return err
				}
			}
			if err := reconcileWebUIWithStatus(ctx, runner, state, nativeWebUI); err != nil {
				return fmt.Errorf("could not reconcile web UI: %w", err)
			}
		}
		status := apps.ContainerStatus(ctx, runner, appName)
		if status == "running" {
			if appHostNetwork {
				if err := state.Save(); err != nil {
					return err
				}
			}
			fmt.Printf("App %s is already installed and running.\n", appName)
			return nil
		}
		// Exists but not running — start it.
		fmt.Printf("App %s is installed but not running. Starting...\n", appName)
		if err := apps.Start(ctx, runner, appName); err != nil {
			return fmt.Errorf("failed to start app: %w", err)
		}
		if appName == "ollama-webui" {
			if err := reconcileWebUIWithStatus(ctx, runner, state, nativeWebUI); err != nil {
				return fmt.Errorf("could not reconcile web UI: %w", err)
			}
		}
		if appHostNetwork {
			if err := state.Save(); err != nil {
				return err
			}
		}
		fmt.Printf("Started %s.\n", appName)
		return nil
	}
	if err := requireNativeWebUIOptIn(nativeWebUI, appHostNetwork, false); err != nil {
		return err
	}

	// Allocate a host port.
	hostPort, err := state.AllocatePort()
	if err != nil {
		return fmt.Errorf("failed to allocate port: %w", err)
	}

	// Create data directory.
	dataDir, err := apps.AppDataDir(appName)
	if err != nil {
		return fmt.Errorf("failed to determine data directory: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return fmt.Errorf("failed to create data directory: %w", err)
	}

	// Create sub-directories for volumes.
	for _, vol := range manifest.Volumes {
		if vol.HostPath != "" {
			subDir := dataDir + "/" + vol.HostPath
			if err := os.MkdirAll(subDir, 0755); err != nil {
				return fmt.Errorf("failed to create volume directory %s: %w", subDir, err)
			}
		}
	}

	// Generate and inject auth password for apps that need it.
	generatedPassword := ""
	if apps.NeedsPassword(appName) {
		pw, err := apps.GeneratePassword(16)
		if err != nil {
			return fmt.Errorf("failed to generate password: %w", err)
		}
		generatedPassword = pw
		switch appName {
		case "code-server":
			manifest.Env["PASSWORD"] = pw
		case "filebrowser":
			manifest.Env["FB_PASSWORD"] = pw
			manifest.Env["FB_USERNAME"] = "admin"
		}
	}

	fmt.Printf("Installing %s...\n", appName)
	fmt.Printf("  Image: %s\n", manifest.Image)
	fmt.Printf("  Port:  localhost:%d\n", hostPort)
	fmt.Printf("  Data:  %s\n", dataDir)

	// Pull image with a timeout.
	fmt.Printf("  Pulling image...\n")
	pullCtx, pullCancel := context.WithTimeout(ctx, 10*time.Minute)
	defer pullCancel()
	if _, err := runner.Run(pullCtx, "docker", "pull", manifest.Image); err != nil {
		return fmt.Errorf("failed to pull image %s: %w", manifest.Image, err)
	}

	if err := installAppWithRecord(ctx, runner, state, manifest, hostPort, dataDir, appHostNetwork); err != nil {
		return err
	}

	// Wait for health check.
	fmt.Printf("  Waiting for app to be ready...")
	healthCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	if err := apps.WaitHealthy(healthCtx, manifest, hostPort); err != nil {
		fmt.Printf(" timeout\n")
		fmt.Printf("  Warning: %v\n", err)
		fmt.Printf("  The app may still be starting. Check with 'citadel app status'.\n")
	} else {
		fmt.Printf(" ready!\n")
	}

	fmt.Printf("\nApp %s is now available at http://localhost:%d\n", appName, hostPort)
	if generatedPassword != "" {
		fmt.Printf("  Password: %s\n", generatedPassword)
	}
	return nil
}

// runAppStatus shows running apps and their ports.
func runAppStatus(cmd *cobra.Command, args []string) error {
	state, err := apps.LoadState()
	if err != nil {
		return fmt.Errorf("failed to load app state: %w", err)
	}

	if len(state.Apps) == 0 {
		fmt.Println("No apps installed. Run 'citadel app list' to see available apps.")
		return nil
	}

	ctx := context.Background()
	runner := appCommandRunner()

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	defer w.Flush()

	bold := color.New(color.Bold)
	bold.Fprintf(w, "NAME\tSTATUS\tPORT\tURL\n")

	for _, name := range apps.List() {
		installed, ok := state.Get(name)
		if !ok {
			continue
		}

		dockerStatus := apps.ContainerStatus(ctx, runner, name)
		var statusStr string
		switch dockerStatus {
		case "running":
			statusStr = color.New(color.FgGreen).Sprint("running")
		case "exited":
			statusStr = color.New(color.FgYellow).Sprint("stopped")
		default:
			statusStr = color.New(color.FgRed).Sprint(dockerStatus)
		}

		url := fmt.Sprintf("http://localhost:%d", installed.HostPort)
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", name, statusStr, installed.HostPort, url)
	}
	if _, installed := state.Get("ollama-webui"); installed {
		if notice, err := apps.NativeWebUIStatusNotice(ctx, runner, state, appNativeOllama()); err == nil && notice != "" {
			fmt.Fprintln(w, notice)
		}
	}

	return nil
}

// runAppStop stops a running app.
func runAppStop(cmd *cobra.Command, args []string) error {
	appName := args[0]

	state, err := apps.LoadState()
	if err != nil {
		return fmt.Errorf("failed to load app state: %w", err)
	}

	if _, ok := state.Get(appName); !ok {
		return fmt.Errorf("app %s is not installed", appName)
	}

	ctx := context.Background()
	runner := apps.ExecRunner{}

	fmt.Printf("Stopping %s...\n", appName)
	if err := apps.Stop(ctx, runner, appName); err != nil {
		return fmt.Errorf("failed to stop app: %w", err)
	}

	fmt.Printf("Stopped %s.\n", appName)
	return nil
}

// runAppStart starts a previously stopped app.
func runAppStart(cmd *cobra.Command, args []string) error {
	if override := resolveNodeDirOverride(); override != "" {
		return fmt.Errorf("app start does not support --node-dir/CITADEL_NODE_DIR")
	}
	appName := args[0]

	state, err := apps.LoadState()
	if err != nil {
		return fmt.Errorf("failed to load app state: %w", err)
	}

	installed, ok := state.Get(appName)
	if !ok {
		return fmt.Errorf("app %s is not installed. Run 'citadel app install %s' first", appName, appName)
	}

	ctx := context.Background()
	runner := appCommandRunner()
	nativeWebUI := appName == "ollama-webui" && appNativeOllama()
	if err := requireNativeWebUIOptIn(nativeWebUI, false, installed.HostNetwork); err != nil {
		return err
	}
	recovered := appName == "ollama-webui" && installed.ContainerID == ""
	if recovered {
		notice, err := apps.RecoverPendingWebUI(ctx, runner, state, apps.PendingRecoveryOptions{Native: nativeWebUI, AllowPull: true})
		if err != nil {
			return err
		}
		if notice != "" {
			fmt.Println(notice)
		}
	}

	fmt.Printf("Starting %s...\n", appName)
	if !recovered || apps.ContainerStatus(ctx, runner, appName) != "running" {
		if err := apps.Start(ctx, runner, appName); err != nil {
			return fmt.Errorf("failed to start app: %w", err)
		}
	}
	if appName == "ollama-webui" {
		if err := reconcileWebUIWithStatus(ctx, runner, state, nativeWebUI); err != nil {
			return fmt.Errorf("could not reconcile web UI: %w", err)
		}
	}

	fmt.Printf("Started %s.\n", appName)
	return nil
}

// runAppUninstall removes an app container, state, and data.
func runAppUninstall(cmd *cobra.Command, args []string) error {
	appName := args[0]

	state, err := apps.LoadState()
	if err != nil {
		return fmt.Errorf("failed to load app state: %w", err)
	}

	if _, ok := state.Get(appName); !ok {
		return fmt.Errorf("app %s is not installed", appName)
	}

	ctx := context.Background()
	runner := appCommandRunner()

	fmt.Printf("Uninstalling %s...\n", appName)
	if err := apps.Uninstall(ctx, runner, appName); err != nil {
		return fmt.Errorf("failed to remove container: %w", err)
	}

	// Remove from state.
	state.Remove(appName)
	if err := state.Save(); err != nil {
		return fmt.Errorf("failed to save state: %w", err)
	}

	// Remove data directory unless --keep-data is set.
	appDir, _ := apps.AppDir(appName)
	if appUninstallKeepData {
		fmt.Printf("Uninstalled %s. Data preserved at %s.\n", appName, appDir)
	} else {
		if err := os.RemoveAll(appDir); err != nil {
			fmt.Printf("Warning: failed to remove data directory %s: %v\n", appDir, err)
		} else {
			fmt.Printf("Uninstalled %s and removed data at %s.\n", appName, appDir)
		}
	}
	return nil
}
