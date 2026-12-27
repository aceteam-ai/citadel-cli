// cmd/init.go
package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/nodesession"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/platformhttp"
	"github.com/aceteam-ai/citadel-cli/internal/tui"
	"github.com/aceteam-ai/citadel-cli/internal/ui"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	authkey                string
	initService            string
	initNodeName           string
	initTest               bool
	initVerbose            bool
	initNetworkOnly        bool // Deprecated: kept for backwards compatibility
	initProvision          bool
	initCIRunner           bool // citadel-cli#1536: also provision the CI runner role
	initRelogin            bool
	initNewDevice          bool // Force fresh registration, ignoring existing machine mapping
	initExpectedOrg        string
	userAddedToDockerGroup bool // Legacy non-Linux Docker provisioning
)

// fixStatePermissionsFn is network.FixStatePermissions, indirected through a
// package var so tests can observe/stub the call without needing to run as
// root (citadel-cli#878). Real callers always get the real function; only
// tests override it.
var fixStatePermissionsFn = network.FixStatePermissions

// nodeConfigDirFn is network.GetNodeConfigDir, indirected the same way as
// fixStatePermissionsFn so a test can point saveDeviceConfigToFile/
// saveRedisURLToConfig at a temp directory instead of the real
// machine-convergent node config dir. Overriding this (rather than calling
// network.GetNodeConfigDir() directly) matters here specifically: on a real
// node, that directory can resolve outside the test's temp dir via
// /etc/citadel/config.yaml's node_config_dir (world-readable, no root
// needed to read it), so a test that didn't redirect this would write into
// this machine's real citadel-node/config.yaml.
var nodeConfigDirFn = network.GetNodeConfigDir

const podmanServiceUser = "citadel"

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Provisions a fresh server to become a Citadel Node",
	Long: `Provisions a fresh server to become a Citadel Node. This command connects
the node to the AceTeam Network.

By default, citadel init only joins the network (no sudo required). Services
can be configured via the AceTeam web management page.

Use --provision for full provisioning including rootless Podman on Linux, NVIDIA toolkit,
and system user configuration (requires sudo).`,
	Example: `  # Default: join network only (no sudo required)
  citadel init

  # Full Linux provisioning with rootless Podman and NVIDIA CDI (requires sudo)
  sudo citadel init --provision

  # Full provisioning with specific service
  sudo citadel init --provision --service vllm

  # Setup with pre-generated authkey (for CI/CD)
  citadel init --authkey <your-key>

  # Full provisioning with verbose output (for debugging)
  sudo citadel init --provision --verbose`,
	Run: func(cmd *cobra.Command, args []string) {
		if err := validateInitOrgID(initExpectedOrg); err != nil {
			fmt.Fprintf(os.Stderr, "❌ %v\n", err)
			os.Exit(1)
		}
		if initExpectedOrg != "" && authkey != "" {
			fmt.Fprintln(os.Stderr, "❌ --org requires device authorization; it cannot verify an --authkey enrollment")
			os.Exit(1)
		}
		if initExpectedOrg != "" && initRelogin && !initNewDevice {
			if current := getDeviceConfigFromFile(); current != nil && current.OrgID != "" {
				if err := checkInitOrg(initExpectedOrg, current.OrgID); err != nil {
					fmt.Fprintf(os.Stderr, "❌ %v; run 'citadel logout --yes' before changing organizations\n", err)
					os.Exit(1)
				}
			}
		}
		// E5 owns migration of existing system workers. This read-only gate must
		// precede identity, auth, network and configuration writes.
		if initProvision && platform.IsLinux() {
			ready, err := prepareLinuxPodmanProvision()
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ %v\n", err)
				os.Exit(1)
			}
			if ready {
				fmt.Println("✅ Existing rootless Citadel worker is healthy; provisioning is already complete.")
				return
			}
		}
		// Root is only required for full provisioning (--provision flag)
		// Default mode only joins the network using embedded tsnet (no root required)
		if initProvision && !isRoot() {
			if platform.IsWindows() {
				fmt.Fprintln(os.Stderr, "❌ Error: init --provision must be run as Administrator.")
				fmt.Fprintln(os.Stderr, "   Right-click Command Prompt or PowerShell and select 'Run as administrator'")
				fmt.Fprintln(os.Stderr, "   (Remove --provision to just join the network without elevation)")
			} else {
				fmt.Fprintln(os.Stderr, "❌ Error: init --provision must be run with sudo.")
				fmt.Fprintln(os.Stderr, "   (Remove --provision to just join the network without sudo)")
			}
			os.Exit(1)
		}
		if initProvision {
			fmt.Println("✅ Running with root privileges.")
		}

		// Wire up debug logging for nexus package
		nexus.DebugFunc = Debug

		Debug("auth-service configured")
		Debug("nexus configured")
		Debug("config dir: %s", platform.ConfigDir())

		// New nodes enable automatic updates once, before any network or
		// configuration work. An existing state file is never overwritten, and
		// --no-auto-update / CITADEL_AUTO_UPDATE=false persist an opt-out.
		applyInitAutoUpdateDefault()

		// Refuse an explicit --nexus that differs from the control plane this
		// node is already enrolled against (citadel-cli#1110). Moving fabrics is
		// an explicit logout+re-enroll, never a silent state-clearing churn.
		if err := refuseNexusFlagMismatch(cmd); err != nil {
			fmt.Fprintf(os.Stderr, "❌ %v\n", err)
			os.Exit(1)
		}

		// Establish the node's cryptographic identity (EC P-256 keypair) and
		// best-effort cache the fabric CA trust chain. Prerequisite for mTLS
		// self-reenrollment (P2, #4583). Fully fail-open: any error here is
		// logged at debug and init proceeds exactly as before — a node with no
		// CA/cert must pair and run identically to today.
		ensureNodeIdentity(authServiceURL)

		// Handle --relogin: force fresh authentication while preserving network identity
		// We disconnect but keep tsnet state (machine key) to preserve IP address
		if initRelogin {
			if initNewDevice {
				fmt.Println("Relogin will request a fresh device registration; approve it in the intended organization.")
			} else if current := getDeviceConfigFromFile(); current != nil && current.OrgID != "" {
				fmt.Printf("Relogin keeps the existing registration with organization %s. To move organizations, run 'citadel logout --yes' first or use --new-device.\n", current.OrgID)
			} else {
				fmt.Println("Relogin refreshes authentication while preserving this device's network identity; use logout --yes to change organizations.")
			}
			Debug("--relogin flag set, forcing fresh authentication")
			if network.IsGlobalConnected() {
				fmt.Print("Disconnecting... ")
				// Use Disconnect() instead of Logout() to preserve tsnet state (machine key)
				// This allows Headscale to recognize the same node and preserve the IP
				if err := network.Disconnect(); err != nil {
					fmt.Printf("warning: %v\n", err)
				} else {
					fmt.Println("done")
				}
			}
			// Clear saved config to force fresh auth (but NOT network state)
			clearSavedConfig()
			Debug("cleared saved config (network state preserved for IP retention)")
		}

		// Never trust a saved credential the server has rejected, and never
		// reuse one for --new-device (citadel-cli#2431): either way, discard it
		// and go straight to device authorization.
		credState := savedCredentialNone
		if authkey == "" && !initNewDevice && !initRelogin {
			credState = checkSavedDeviceCredential(context.Background(), getDeviceConfigFromFile(), authServiceURL, probeDeviceCredential)
		}
		forceSignIn, reauthReason := initReauthDecision(authkey != "", initNewDevice, credState)
		// tsnet resumes saved state unless told to log in with the new key.
		replaceSavedState := false
		if forceSignIn {
			replaceSavedState = network.HasState()
			if replaceSavedState {
				if err := grantEnrollmentPrecheck(); err != nil {
					fmt.Fprintf(os.Stderr, "❌ %s, but %v\n", reauthReason, err)
					os.Exit(1)
				}
			}
			fmt.Println(reauthReason)
			if network.IsGlobalConnected() {
				_ = network.Disconnect()
			}
			clearSavedConfig()
		}

		Debug("checking network status...")
		Debug("IsGlobalConnected: %v", network.IsGlobalConnected())
		Debug("HasState: %v", network.HasState())

		choice, key, err := nexus.GetNetworkChoiceOpts(authkey, forceSignIn)
		Debug("network choice: %s", choice)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Canceled: %v\n", err)
			os.Exit(1)
		}
		if initExpectedOrg != "" && choice == nexus.NetChoiceVerified {
			if current := getDeviceConfigFromFile(); current != nil && current.OrgID != "" {
				if err := checkInitOrg(initExpectedOrg, current.OrgID); err != nil {
					fmt.Fprintf(os.Stderr, "❌ %v; run 'citadel logout --yes' before changing organizations\n", err)
					os.Exit(1)
				}
			}
		}

		// On macOS, leave a running, self-updating launchd service behind so the
		// node worker survives reboot/login (citadel-cli#1043). Registered once,
		// at the top of Run so it fires on EVERY normal-return success path
		// (network-only exits and the --provision path alike). os.Exit failure
		// paths deliberately skip it; the helper additionally refuses to install
		// when the node isn't configured to run a worker (no creds / network
		// skipped), so a KeepAlive service can never crash-loop. No-op off darwin.
		defer maybeInstallDarwinNodeService(choice)

		// If device authorization was selected, run the flow immediately
		// This shows the authorization box first, before other setup prompts
		var deviceAuthResult *DeviceAuthResult
		var earlyNetworkConnected bool
		var nodeName string // Declare early for reuse throughout init

		// citadel-cli#1080: on Linux, finish worker setup after a successful
		// enroll -- scaffold node_config_dir + a minimal manifest so
		// whoami/status stop warning, then enable/start the worker so a single
		// `citadel init` yields a serving node (the RM-01/Jetson demo path).
		// Mirrors maybeInstallDarwinNodeService above; no-op off Linux and
		// skipped (like the darwin hook) when the node has no worker creds, so
		// it never fires inside install.sh's `--authkey` init. Deferred via a
		// closure so nodeName is read at exit rather than here (it is "" now),
		// and only on os.Exit-free normal-return success paths.
		defer func() { maybeFinishLinuxNodeSetup(choice, nodeName) }()

		if choice == nexus.NetChoiceDevice {
			if initExpectedOrg != "" {
				fmt.Printf("Expected organization: %s. Approve the device request in that organization.\n", initExpectedOrg)
			}
			// Preflight: verify API is reachable before starting interactive auth
			Debug("checking API reachability...")
			if err := nexus.CheckAPIReachable(authServiceURL); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Cannot reach AceTeam API: %v\n", err)
				fmt.Fprintln(os.Stderr, "\nTroubleshooting:")
				fmt.Fprintln(os.Stderr, "  1. Check your internet connection")
				fmt.Fprintln(os.Stderr, "  2. Verify DNS resolution: ping aceteam.ai")
				fmt.Fprintln(os.Stderr, "  3. If behind a proxy, set HTTP_PROXY/HTTPS_PROXY")
				os.Exit(1)
			}
			Debug("API is reachable")

			Debug("starting device authorization flow...")
			deviceAuthResult, err = runDeviceAuthFlow(authServiceURL, initNewDevice)
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ %v\n", err)
				if nexus.IsNetworkError(err) {
					fmt.Fprintln(os.Stderr, "\nThe API became unreachable during authentication.")
					fmt.Fprintln(os.Stderr, "Check your network connection and try again.")
				} else {
					fmt.Fprintf(os.Stderr, "\nAlternative: Generate an authkey at %s/fabric\n", authServiceURL)
					fmt.Fprintln(os.Stderr, "Then run: citadel init --authkey <your-key>")
				}
				os.Exit(1)
			}
			if err := checkInitOrg(initExpectedOrg, deviceAuthResult.Token.OrgID); err != nil {
				fmt.Fprintf(os.Stderr, "❌ %v\n", err)
				os.Exit(1)
			}

			Debug("device auth successful")
			Debug("token response - authkey present: %t", deviceAuthResult.Token.Authkey != "")
			Debug("token response - redis_url present: %t", deviceAuthResult.Token.RedisURL != "")
			Debug("token response - device_api_token present: %t", deviceAuthResult.Token.DeviceAPIToken != "")
			Debug("token response - api_base_url present: %t", deviceAuthResult.Token.APIBaseURL != "")
			Debug("token response - nexus_url present: %t", deviceAuthResult.Token.NexusURL != "")
			Debug("token response - org_id: %s", deviceAuthResult.Token.OrgID)

			// Save device API token if provided (preferred secure mode)
			if deviceAuthResult.Token.DeviceAPIToken != "" {
				Debug("saving device API token to config...")
				if err := saveDeviceConfigToFile(deviceAuthResult.Token); err != nil {
					fmt.Fprintf(os.Stderr, "⚠️  Warning: Could not save device config: %v\n", err)
				} else {
					Debug("device API token saved successfully")
				}
			} else if deviceAuthResult.Token.RedisURL != "" {
				// Fallback: Save Redis URL to config if device_api_token not provided
				Debug("saving redis URL to config (legacy mode)...")
				if err := saveRedisURLToConfig(deviceAuthResult.Token.RedisURL); err != nil {
					fmt.Fprintf(os.Stderr, "⚠️  Warning: Could not save Redis URL to config: %v\n", err)
				} else {
					Debug("redis URL saved successfully")
				}
			} else {
				Debug("no device config in token response")
			}

			// Honor the org's authoritative nexus from the device-auth token when
			// --nexus was not explicitly set (citadel-cli#1122): a device-auth
			// enroll against a self-hosted backend must join THAT control plane,
			// not the compiled-in default. This drives both connectToNetwork's
			// ServerConfig.ControlURL and the #1110 persistence (persisted ==
			// connected). An explicit --nexus still wins.
			applyDeviceAuthNexusURL(flagChanged(cmd, "nexus"), deviceAuthResult.Token.NexusURL)

			// Immediately connect to network after device auth succeeds
			fmt.Println("\n--- 🌐 Connecting to AceTeam Network ---")

			nodeName, err = getNodeName()
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ Error getting node name: %v\n", err)
				os.Exit(1)
			}

			// Reclaim stale node with the same hostname before registering.
			// This prevents duplicate nodes in the dashboard after live ISO reboots.
			reclaimEnrollmentNodes(initNewDevice, deviceAuthResult, deviceEnrollmentHostname(deviceAuthResult, nodeName))

			fmt.Printf("Connecting as '%s'...\n", nodeName)
			if err := connectToNetworkAsOpts(nodeName, deviceEnrollmentHostname(deviceAuthResult, nodeName), deviceAuthResult.Token.Authkey, replaceSavedState); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Failed to connect to network: %v\n", err)
				os.Exit(1)
			}
			if err := completeDeviceEnrollment(deviceAuthResult); err != nil {
				_ = network.Disconnect()
				fmt.Fprintf(os.Stderr, "❌ Enrollment incomplete: %v\n", err)
				os.Exit(1)
			}
			offerSharingAfterEnrollment(context.Background(), enrollmentNodeID, deviceAuthResult.Token.OrgID)
			ip, _ := network.GetGlobalIPv4()
			printNetworkSuccessInfo(nodeName, ip)
			earlyNetworkConnected = true

			fmt.Println("\n--- Continuing with node setup ---")
		}

		// Also connect early when authkey is provided via flag
		if choice == nexus.NetChoiceAuthkey && key != "" && !earlyNetworkConnected {
			fmt.Println("\n--- 🌐 Connecting to AceTeam Network ---")

			nodeName, err = getNodeName()
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ Error getting node name: %v\n", err)
				os.Exit(1)
			}

			// Try to reclaim stale node using saved device config (if available)
			reclaimEnrollmentNodes(initNewDevice, nil, nodeName)

			fmt.Printf("Connecting as '%s'...\n", nodeName)
			if err := connectToNetwork(nodeName, key); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Failed to connect to network: %v\n", err)
				os.Exit(1)
			}
			ip, _ := network.GetGlobalIPv4()
			printNetworkSuccessInfo(nodeName, ip)
			earlyNetworkConnected = true

			fmt.Println("\n--- Continuing with node setup ---")
		}

		// Default mode: join network and exit (use --provision for full provisioning)
		if !initProvision {
			// #1017: record the machine-global state pointer on EVERY network-only
			// exit (function-scoped defer, so it fires on each return below), so a
			// later bare-systemd root worker converges on the node dir this init
			// wrote to rather than an empty /root/citadel-node. Registered only in
			// the network-only branch; the --provision path writes the pointer
			// itself via createGlobalConfig.
			defer ensureMachineStatePointerForRootWorker()

			// If we already connected early, just exit
			if earlyNetworkConnected {
				fmt.Printf("Node name: %s\n", nodeName)
				return
			}

			// If already connected via existing credentials, check if fully configured
			if choice == nexus.NetChoiceVerified {
				// Check if device config is present (API token or Redis URL)
				if !hasDeviceConfigured() {
					fmt.Println("⚠️  Device config not found. Authenticating...")
					deviceAuthResult, err = runDeviceAuthFlow(authServiceURL, initNewDevice)
					if err != nil {
						fmt.Fprintf(os.Stderr, "❌ %v\n", err)
						os.Exit(1)
					}
					if err := checkInitOrg(initExpectedOrg, deviceAuthResult.Token.OrgID); err != nil {
						fmt.Fprintf(os.Stderr, "❌ %v\n", err)
						os.Exit(1)
					}

					// Save device config from device auth response
					if deviceAuthResult.Token.DeviceAPIToken != "" {
						if err := saveDeviceConfigToFile(deviceAuthResult.Token); err != nil {
							fmt.Fprintf(os.Stderr, "⚠️  Could not save config: %v\n", err)
						}
					} else if deviceAuthResult.Token.RedisURL != "" {
						if err := saveRedisURLToConfig(deviceAuthResult.Token.RedisURL); err != nil {
							fmt.Fprintf(os.Stderr, "⚠️  Could not save config: %v\n", err)
						}
					}
					applyDeviceAuthNexusURL(flagChanged(cmd, "nexus"), deviceAuthResult.Token.NexusURL)
					nodeName, err = getNodeName()
					if err != nil {
						fmt.Fprintf(os.Stderr, "❌ Error getting node name: %v\n", err)
						os.Exit(1)
					}
					reclaimEnrollmentNodes(initNewDevice, deviceAuthResult, nodeName)
					// A fresh grant does not authorize the already-connected node
					// (e.g. --relogin reconnected from preserved state). Register
					// with the grant's key, keeping the machine key, and link that
					// registration; a saved bearer is not a completed link.
					if err := registerAndLinkGrantWith(deviceAuthResult, nodeName, grantEnrollmentPrecheck, enrollmentNodeID, network.Disconnect, connectToNetworkForceLogin, completeDeviceEnrollment); err != nil {
						fmt.Fprintf(os.Stderr, "❌ Enrollment incomplete: %v\n", err)
						os.Exit(1)
					}
				} else {
					// Do not mistake a saved bearer for a completed current-key link.
					printDeviceLinkDiagnosticContext(cmd.Context(), os.Stderr, getDeviceConfigFromFile())
				}

				// Get node name from network status
				if nodeName == "" {
					nodeName, _ = getNodeName()
				}

				// Get IP address
				ip, _ := network.GetGlobalIPv4()

				// Already connected - show brief info
				fmt.Printf("✅ Connected as %s\n", nodeName)
				if ip != "" {
					fmt.Printf("   IP: %s\n", ip)
				}
				fmt.Println("\n   Run 'citadel status' to see network details and peers.")
				fmt.Println("   To switch accounts: citadel logout && citadel init")
				return
			}

			// Get node name if not already set
			if nodeName == "" {
				nodeName, err = getNodeName()
				if err != nil {
					fmt.Fprintf(os.Stderr, "❌ Error getting node name: %v\n", err)
					os.Exit(1)
				}
			}

			// Determine authkey to use
			var authkeyToUse string
			if choice == nexus.NetChoiceDevice && deviceAuthResult != nil {
				authkeyToUse = deviceAuthResult.Token.Authkey
			} else if key != "" {
				authkeyToUse = key
			}

			if authkeyToUse != "" {
				// Reclaim stale node before registering (if we have a device API token)
				if deviceAuthResult != nil {
					reclaimEnrollmentNodes(initNewDevice, deviceAuthResult, deviceEnrollmentHostname(deviceAuthResult, nodeName))
				}

				fmt.Printf("Connecting to AceTeam Network as '%s'...\n", nodeName)
				servingName := nodeName
				if choice == nexus.NetChoiceDevice {
					servingName = deviceEnrollmentHostname(deviceAuthResult, nodeName)
				}
				if err := connectToNetworkAs(nodeName, servingName, authkeyToUse); err != nil {
					fmt.Fprintf(os.Stderr, "❌ Failed to connect to network: %v\n", err)
					os.Exit(1)
				}
				ip, _ := network.GetGlobalIPv4()
				printNetworkSuccessInfo(nodeName, ip)
			} else if choice != nexus.NetChoiceSkip {
				fmt.Println("⚠️  No authkey available. Run 'citadel login' to complete network setup.")
			}

			fmt.Printf("Node name: %s\n", nodeName)
			return
		}

		selectedService, err := getSelectedService()
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Canceled: %v\n", err)
			os.Exit(1)
		}

		// Get node name if not already set during early network connection
		if nodeName == "" {
			nodeName, err = getNodeName()
			if err != nil {
				fmt.Fprintf(os.Stderr, "❌ Error getting node name: %v\n", err)
				os.Exit(1)
			}
		}

		if !initVerbose {
			if err := checkForRunningServicesQuiet(selectedService); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Canceled: %v\n", err)
				os.Exit(1)
			}
		} else {
			if err := checkForRunningServices(selectedService); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Canceled: %v\n", err)
				os.Exit(1)
			}
		}

		originalUser := platform.GetSudoUser()
		if platform.IsLinux() {
			originalUser = podmanServiceUser
		}
		if originalUser == "" {
			fmt.Fprintln(os.Stderr, "❌ Could not determine the original user from $SUDO_USER.")
			os.Exit(1)
		}
		// Extract org-id from device auth token if available
		orgID := ""
		if deviceAuthResult != nil && deviceAuthResult.Token != nil {
			orgID = deviceAuthResult.Token.OrgID
		}
		configDir, err := generateCitadelConfig(originalUser, nodeName, selectedService, orgID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to generate configuration files: %v\n", err)
			os.Exit(1)
		}
		if err := createGlobalConfig(configDir); err != nil {
			fmt.Fprintf(os.Stderr, "❌ Failed to create global system configuration: %v\n", err)
			os.Exit(1)
		}
		if platform.IsLinux() {
			if err := ownProvisionedLinuxState(configDir); err != nil {
				fmt.Fprintf(os.Stderr, "❌ Could not hand node state to the dedicated worker: %v\n", err)
				os.Exit(1)
			}
		}

		// --- 2. Provision System ---
		if !initVerbose {
			fmt.Println("--- 🚀 Provisioning node...")
		} else {
			fmt.Println("--- 🚀 Starting Node Provisioning (verbose mode) ---")
		}

		// First ensure core dependencies are installed
		if err := ensureCoreDependencies(); err != nil {
			fmt.Fprintf(os.Stderr, "     ❌ FAILED: Core Dependencies\n        Error: %v\n", err)
			os.Exit(1)
		}

		// Build provision steps based on selected service
		// If service is "none", skip container-runtime steps.
		provisionSteps := []struct {
			name     string
			checkCmd string
			run      func() error
		}{}

		// Container runtime and GPU tooling are only needed for services.
		if selectedService != "none" {
			if platform.IsLinux() {
				provisionSteps = append(provisionSteps,
					struct {
						name     string
						checkCmd string
						run      func() error
					}{"System User", "", setupUser},
					struct {
						name     string
						checkCmd string
						run      func() error
					}{"Rootless Podman", "", installRootlessPodmanLinux},
				)
			} else {
				provisionSteps = append(provisionSteps,
					struct {
						name     string
						checkCmd string
						run      func() error
					}{"Docker", "docker", installDocker},
				)
			}
			if !platform.IsLinux() {
				provisionSteps = append(provisionSteps, struct {
					name     string
					checkCmd string
					run      func() error
				}{"System User", "", setupUser})
			}
			provisionSteps = append(provisionSteps,
				struct {
					name     string
					checkCmd string
					run      func() error
				}{"NVIDIA Container Toolkit", "nvidia-ctk", installNvidiaToolkit},
			)
			if platform.IsLinux() {
				provisionSteps = append(provisionSteps,
					struct {
						name     string
						checkCmd string
						run      func() error
					}{"NVIDIA CDI", "", configureNvidiaCDILinux},
				)
			}
		}

		// The CI runner role's one-time root step (citadel-cli#1536, D4) is
		// opt-in: CI slots run only on dedicated CI nodes.
		if initCIRunner && platform.IsLinux() {
			provisionSteps = append(provisionSteps,
				struct {
					name     string
					checkCmd string
					run      func() error
				}{"CI runner account", "", func() error {
					return provisionCIRunner(ciProvisionOptions{WorkerUser: podmanServiceUser, MaxSlots: ciDefaultMaxSlots})
				}},
			)
		}

		// Note: Network connectivity is now handled via embedded tsnet library
		// No external Tailscale installation is needed

		for _, step := range provisionSteps {
			if initVerbose {
				fmt.Printf("   - Processing step: %s\n", step.name)
			}

			if step.checkCmd != "" && isCommandAvailable(step.checkCmd) {
				if initVerbose {
					fmt.Printf("     ✅ '%s' is already installed. Skipping.\n", step.checkCmd)
				}
			} else {
				if err := step.run(); err != nil {
					if step.name == "NVIDIA Container Toolkit" {
						if initVerbose {
							fmt.Fprintf(os.Stderr, "     ⚠️  WARNING: Could not install %s. This is expected on non-GPU systems. Error: %v\n", step.name, err)
						}
					} else if platform.IsWindows() && !isCommandAvailable("winget") {
						fmt.Fprintf(os.Stderr, "     ⚠️  WARNING: Could not install %s (winget not available). Install manually.\n", step.name)
					} else {
						fmt.Fprintf(os.Stderr, "     ❌ FAILED: %s\n        Error: %v\n", step.name, err)
						os.Exit(1)
					}
				}
			}
		}
		fmt.Println("✅ System provisioning complete.")

		// Clarify what was skipped
		if selectedService == "none" {
			fmt.Println("   ℹ️  Container runtime installation was skipped (service=none).")
		}

		// --- 3. Final Handoff ---
		// Legacy non-Linux Docker installations may still require a new session.
		if !platform.IsLinux() && userAddedToDockerGroup && originalUser != "" && originalUser != "root" {
			fmt.Println("\n⚠️  IMPORTANT: For Docker permissions to apply, you must log out and log back in,")
			fmt.Printf("   or start a new login shell with: exec su -l %s\n", originalUser)
		}

		if choice == nexus.NetChoiceSkip {
			fmt.Println("\n✅ Node is provisioned. Network connection was skipped.")
			fmt.Println("   To connect to the network later, run 'citadel login' or 'citadel login --authkey <key>'")
			return
		}

		if choice == nexus.NetChoiceVerified || earlyNetworkConnected {
			fmt.Println("\n✅ Node is provisioned. Network is connected, services will start now.")
		} else {
			fmt.Println("\n✅ Node is provisioned. Now connecting to the network...")
		}

		executablePath, _ := os.Executable()

		// Join the network if we have an authkey and haven't connected early
		if !earlyNetworkConnected {
			if choice == nexus.NetChoiceDevice {
				reclaimEnrollmentNodes(initNewDevice, deviceAuthResult, deviceEnrollmentHostname(deviceAuthResult, nodeName))
				fmt.Println("--- 🌐 Joining network ---")
				if err := connectDeviceEnrollmentAsWith(deviceAuthResult, nodeName, connectToNetworkAs, completeDeviceEnrollment, network.Disconnect); err != nil {
					fmt.Fprintf(os.Stderr, "❌ Enrollment incomplete: %v\n", err)
					os.Exit(1)
				}
			} else if key != "" {
				fmt.Println("--- 🌐 Joining network ---")
				loginArgs := []string{"login", "--authkey", key, "--node-name", nodeName}
				loginCmdString := fmt.Sprintf("%s %s", executablePath, strings.Join(loginArgs, " "))
				loginCmd := exec.Command("sudo", "sh", "-c", loginCmdString)
				loginCmd.Stdout = os.Stdout
				loginCmd.Stderr = os.Stderr
				if err := loginCmd.Run(); err != nil {
					fmt.Fprintf(os.Stderr, "❌ 'citadel login' command failed: %v\n", err)
					os.Exit(1)
				}
			}
		}

		// Start services with --force to avoid interactive prompts
		runArgs := []string{"run", "--force"}

		if initTest {
			fmt.Println("--- 🚀 Starting services for testing ---")
			runCmdString := fmt.Sprintf("cd %s && %s %s", configDir, executablePath, strings.Join(runArgs, " "))
			runCmd := runAsUser(originalUser, runCmdString)
			runCmd.Stdout = os.Stdout
			runCmd.Stderr = os.Stderr
			if err := runCmd.Run(); err != nil {
				fmt.Fprintf(os.Stderr, "❌ 'citadel run' command failed during pre-test setup: %v\n", err)
				os.Exit(1)
			}

			fmt.Printf("\n--- 🔬 Running Power-On Self-Test (POST) for '%s' service ---\n", selectedService)
			testCommandString := fmt.Sprintf("cd %s && %s test --service %s", configDir, executablePath, selectedService)
			testCmd := runAsUser(originalUser, testCommandString)
			testCmd.Stdout = os.Stdout
			testCmd.Stderr = os.Stderr
			if err := testCmd.Run(); err != nil {
				os.Exit(1)
			}
		} else {
			fmt.Println("--- 🚀 Starting services ---")
			runCommandString := fmt.Sprintf("cd %s && %s %s", configDir, executablePath, strings.Join(runArgs, " "))
			runCmd := runAsUser(originalUser, runCommandString)
			runCmd.Stdout = os.Stdout
			runCmd.Stderr = os.Stderr
			if err := runCmd.Run(); err != nil {
				fmt.Fprintf(os.Stderr, "❌ 'citadel run' command failed: %v\n", err)
				os.Exit(1)
			}
		}

		fmt.Println("\n--- ✅ Initialization Complete ---")
		fmt.Println("You can run 'citadel status' at any time to check the node's health.")
		fmt.Println("Running a final status check now...")

		statusCmdString := fmt.Sprintf("%s status", executablePath)
		statusCmd := runAsUser(originalUser, statusCmdString)
		statusCmd.Stdout = os.Stdout
		statusCmd.Stderr = os.Stderr
		if err := statusCmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "\n⚠️  Could not run final status check: %v\n", err)
			// Do not exit, as the main init process was successful.
		}
	},
}

func getSelectedService() (string, error) {
	if initService == "none" {
		return "none", nil
	}
	if initService != "" {
		validServices := append(controlCenterAvailableServicesForHost(runtime.GOOS, platform.NvidiaGPUCountForCompose, externalEngineServingForChoices), "none")
		for _, s := range validServices {
			if initService == s {
				return initService, nil
			}
		}
		return "", fmt.Errorf("invalid service '%s' specified", initService)
	}

	// In non-interactive sessions (SSH, CI), default to "none" instead of
	// showing an arrow-key menu that would hang forever.
	if !tui.IsTTY() {
		fmt.Fprintln(os.Stderr, "⚠️  No TTY detected, defaulting to service=none.")
		fmt.Fprintln(os.Stderr, "   Use --service flag to specify a service in non-interactive sessions.")
		return "none", nil
	}

	selection, err := ui.AskSelect(
		"Which primary service should this node run?",
		initialServiceOptionsForHost(runtime.GOOS, platform.NvidiaGPUCountForCompose, externalEngineServingForChoices),
	)
	if err != nil {
		return "", err
	}
	return strings.Fields(selection)[0], nil
}

func initialServiceOptionsForHost(goos string, gpuCount func() int, serving func(context.Context, string, int) ([]string, bool)) []string {
	available := controlCenterAvailableServicesForHost(goos, gpuCount, serving)
	options := []string{"none (Connect to network only)"}
	for _, option := range []string{
		"vllm (High-throughput OpenAI-compatible API)",
		"ollama (General purpose, easy to use)",
		"llamacpp (Versatile GGUF server)",
		"llamampere (GGUF server for NVIDIA RTX 30 series)",
		"extraction (Entity/relation extraction, CPU-only)",
		"diffusers (Text-to-image generation, GPU)",
	} {
		if slices.Contains(available, strings.Fields(option)[0]) {
			options = append(options, option)
		}
	}
	return options
}

func getNodeName() (string, error) {
	name, generated, err := resolveNodeName(initNodeName)
	if err != nil || !generated {
		return name, err
	}
	// Offer a friendlier name when the resolved name is auto-generated.
	return offerFriendlierName(name), nil
}

// resolveNodeNameNonInteractive is getNodeName for a caller with no terminal
// (citadel-cli#1867): an explicit name, else the saved one, else a meaningful
// OS hostname, else a generated name. It never prompts and never reads the
// init command's --node-name flag.
func resolveNodeNameNonInteractive(explicit string) (string, error) {
	name, _, err := resolveNodeName(explicit)
	return name, err
}

// resolveNodeName reports the node name and whether it was generated.
func resolveNodeName(explicit string) (string, bool, error) {
	// 1. Explicit --node-name flag always wins
	if explicit != "" {
		return explicit, false, nil
	}

	// 2. Check if a hostname was previously saved to config (for re-run stability)
	if saved := getSavedHostname(); saved != "" {
		Debug("using saved hostname from config: %s", saved)
		return saved, false, nil
	}

	// 3. Use the current OS hostname if it's meaningful (user-chosen).
	//    Skip generic names from live ISOs and fresh installs.
	if current, err := os.Hostname(); err == nil && !platform.IsGenericHostname(current) {
		Debug("preserving existing OS hostname: %s", current)
		return current, false, nil
	}

	// 4. Generate a citadel-<short_id> hostname for generic/missing hostnames.
	generated, err := platform.GenerateCitadelHostname()
	if err != nil {
		return "", false, fmt.Errorf("could not generate hostname: %w", err)
	}

	Debug("generated hostname: %s", generated)
	return generated, true, nil
}

// offerFriendlierName interactively offers to replace an auto-generated
// "citadel-<id>" hostname with a friendlier user-chosen name during
// registration. It is a no-op (returns the input unchanged) when:
//   - the name is not auto-generated,
//   - no interactive terminal is attached,
//   - an explicit --node-name flag was provided, or
//   - the user declines or enters an invalid name.
func offerFriendlierName(name string) string {
	if initNodeName != "" || !platform.IsAutoGeneratedHostname(name) || !tui.IsTTY() {
		return name
	}

	fmt.Printf("\nThis node will register as the auto-generated name '%s'.\n", name)
	answer, err := ui.AskInput(
		"Enter a friendlier name (or leave blank to keep the generated one)",
		name,
		name,
	)
	if err != nil {
		Debug("friendlier-name prompt skipped: %v", err)
		return name
	}

	answer = strings.TrimSpace(answer)
	if answer == "" || answer == name {
		return name
	}
	if !platform.IsValidHostname(answer) {
		fmt.Printf("⚠️  '%s' is not a valid hostname; keeping '%s'.\n", answer, name)
		return name
	}
	return answer
}

// getSavedHostname reads a previously saved hostname from the global config file.
func getSavedHostname() string {
	globalConfigFile := filepath.Join(platform.ConfigDir(), "config.yaml")
	data, err := os.ReadFile(globalConfigFile)
	if err != nil {
		return ""
	}

	var config struct {
		Hostname string `yaml:"hostname"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return ""
	}
	return config.Hostname
}

// saveHostnameToConfig persists the generated hostname to the global config file
// so that re-runs of 'citadel init' produce the same name.
func saveHostnameToConfig(hostname string) error {
	globalConfigDir := platform.ConfigDir()
	globalConfigFile := filepath.Join(globalConfigDir, "config.yaml")
	return withNodePointerLock(globalConfigFile, func() error {
		return saveHostnameToConfigLocked(hostname, globalConfigDir, globalConfigFile)
	})
}

func saveHostnameToConfigLocked(hostname, globalConfigDir, globalConfigFile string) error {
	if err := os.MkdirAll(globalConfigDir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	var config map[string]interface{}
	data, err := os.ReadFile(globalConfigFile)
	if err == nil {
		if unmarshalErr := yaml.Unmarshal(data, &config); unmarshalErr != nil {
			config = nil
		}
	}
	if config == nil {
		config = make(map[string]interface{})
	}

	config["hostname"] = hostname

	newData, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	return os.WriteFile(globalConfigFile, newData, 0600)
}

// getOriginalHostname reads the pre-registration OS hostname previously stored
// in the global config file. Returns an empty string if none was recorded.
func getOriginalHostname() string {
	globalConfigFile := filepath.Join(platform.ConfigDir(), "config.yaml")
	data, err := os.ReadFile(globalConfigFile)
	if err != nil {
		return ""
	}

	var config struct {
		OriginalHostname string `yaml:"original_hostname"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return ""
	}
	return config.OriginalHostname
}

// saveOriginalHostnameToConfig records the original pre-registration OS hostname
// in the global config file so it can be restored later. It only writes the
// value the first time (when no original hostname has been recorded yet), so the
// genuinely original name is preserved across repeated registrations.
func saveOriginalHostnameToConfig(hostname string) error {
	if hostname == "" {
		return nil
	}
	globalConfigDir := platform.ConfigDir()
	globalConfigFile := filepath.Join(globalConfigDir, "config.yaml")
	return withNodePointerLock(globalConfigFile, func() error {
		return saveOriginalHostnameToConfigLocked(hostname, globalConfigDir, globalConfigFile)
	})
}

func saveOriginalHostnameToConfigLocked(hostname, globalConfigDir, globalConfigFile string) error {
	if existing := getOriginalHostname(); existing != "" {
		// Already recorded; never overwrite the genuine original.
		return nil
	}

	if err := os.MkdirAll(globalConfigDir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	var config map[string]interface{}
	data, err := os.ReadFile(globalConfigFile)
	if err == nil {
		if unmarshalErr := yaml.Unmarshal(data, &config); unmarshalErr != nil {
			config = nil
		}
	}
	if config == nil {
		config = make(map[string]interface{})
	}

	config["original_hostname"] = hostname

	newData, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	return os.WriteFile(globalConfigFile, newData, 0600)
}

func checkForRunningServicesQuiet(serviceToStart string) error {
	rt := catalog.SelectContainerRuntime()
	cmd := rt.EngineCommand("ps", "--filter", "name=citadel-", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		// Could not query Docker, skip check silently
		return nil
	}

	var runningServices []DockerPsResult
	decoder := json.NewDecoder(bytes.NewReader(output))
	for decoder.More() {
		var res DockerPsResult
		if err := decoder.Decode(&res); err == nil {
			if !strings.Contains(res.Name, serviceToStart) {
				runningServices = append(runningServices, res)
			}
		}
	}

	// No conflicting services - continue silently
	if len(runningServices) == 0 {
		return nil
	}

	// Found conflicting services - show warning
	fmt.Println("⚠️  Found other Citadel services running. It's recommended to run only one AI service at a time.")
	fmt.Print("Stop these services before proceeding? (y/N) ")
	var response string
	fmt.Scanln(&response)
	if strings.ToLower(strings.TrimSpace(response)) != "y" {
		return nil
	}

	// Stop services quietly
	for _, s := range runningServices {
		stopCmd := rt.EngineCommand("stop", s.Name)
		if err := stopCmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not stop %s: %v\n", s.Name, err)
		}
	}
	return nil
}

func checkForRunningServices(serviceToStart string) error {
	fmt.Println("--- 🔍 Checking for existing services ---")
	rt := catalog.SelectContainerRuntime()
	cmd := rt.EngineCommand("ps", "--filter", "name=citadel-", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		fmt.Println("     - Could not query Docker, skipping check.")
		return nil
	}

	var runningServices []DockerPsResult
	decoder := json.NewDecoder(bytes.NewReader(output))
	for decoder.More() {
		var res DockerPsResult
		if err := decoder.Decode(&res); err == nil {
			if !strings.Contains(res.Name, serviceToStart) {
				runningServices = append(runningServices, res)
			}
		}
	}

	if len(runningServices) == 0 {
		fmt.Println("     ✅ No other conflicting Citadel services are running.")
		return nil
	}

	fmt.Println("     ⚠️  Found other resource-intensive Citadel services running:")
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "     \tCONTAINER NAME\tIMAGE")
	fmt.Fprintln(w, "     \t--------------\t-----")
	for _, s := range runningServices {
		fmt.Fprintf(w, "     \t%s\t%s\n", s.Name, s.Image)
	}
	w.Flush()
	fmt.Println("     It is highly recommended to run only one AI service at a time to conserve GPU memory.")

	confirm := false
	fmt.Print("     Do you want to stop these services before proceeding? (y/N) ")
	var response string
	fmt.Scanln(&response)
	if strings.ToLower(strings.TrimSpace(response)) == "y" {
		confirm = true
	}

	if !confirm {
		fmt.Println("     - Skipping service shutdown. Proceeding with initialization.")
		return nil
	}

	fmt.Println("     - Stopping services...")
	for _, s := range runningServices {
		fmt.Printf("       - Stopping %s...\n", s.Name)
		stopCmd := rt.EngineCommand("stop", s.Name)
		if err := stopCmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "       - ⚠️  Could not stop %s: %v\n", s.Name, err)
		}
	}
	fmt.Println("     ✅ Services stopped.")
	return nil
}

func createGlobalConfig(nodeConfigDir string) error {
	if initVerbose {
		fmt.Println("--- Registering node configuration system-wide ---")
	}

	globalConfigFile := filepath.Join(platform.ConfigDir(), "config.yaml")

	// Merge-preserving write (citadel-cli#1080): keep any hostname/original_hostname
	// saveHostnameToConfig already wrote to this same file instead of clobbering it.
	if err := writeGlobalConfigFile(globalConfigFile, nodeConfigDir); err != nil {
		return err
	}

	// Record the canonical node_config_dir in the machine-global, world-readable
	// pointer file so EVERY invocation context on this machine (root-run service,
	// `sudo citadel login`, a distinct service user) resolves the same tsnet state
	// dir and reattaches to the existing node instead of registering a duplicate
	// (aceteam-ai/citadel-cli#383). Best-effort: this write targets the machine-
	// wide dir (e.g. /etc/citadel) which typically requires root; when init runs
	// non-root it is skipped and owner-home resolution covers the single-user case.
	if err := network.WriteMachineStatePointer(nodeConfigDir); err != nil {
		if initVerbose {
			fmt.Fprintf(os.Stderr, "note: could not write machine state pointer: %v\n", err)
		}
	}

	if initVerbose {
		fmt.Printf("✅ Configuration registered at %s\n", globalConfigFile)
	}
	return nil
}

// hasRedisURLConfigured checks if a Redis URL is stored in the device/org
// config. Deprecated: use hasDeviceConfigured instead. Currently unused
// (kept for API compatibility), but wired through getDeviceConfigFromFile
// like every other reader (citadel-cli#845) rather than reading
// platform.ConfigDir() directly, so it can't silently regress into the same
// invoker-scoped bug if a future caller reaches for it.
func hasRedisURLConfigured() bool {
	dc := getDeviceConfigFromFile()
	return dc != nil && dc.RedisURL != ""
}

// hasDeviceConfigured checks if device authentication config is present.
// Returns true if either device_api_token or redis_url is configured.
// Delegates to getDeviceConfigFromFile so this agrees with every other reader
// on the same convergent-then-legacy-fallback search order (citadel-cli#845).
func hasDeviceConfigured() bool {
	return getDeviceConfigFromFile() != nil
}

// clearSavedConfig removes the saved device config to force fresh
// authentication. It clears BOTH locations getDeviceConfigFromFile reads
// (citadel-cli#845): the current, machine-convergent
// network.GetNodeConfigDir()/config.yaml (where saveDeviceConfigToFile now
// writes) and the legacy platform.ConfigDir()/config.yaml (where a
// pre-#845 node's device config may still live, and which also doubles as
// the pointer file for node_config_dir/hostname -- those keys are preserved
// there, never in the new location, since saveDeviceConfigToFile only ever
// writes device-auth fields to it).
func clearSavedConfig() {
	clearLegacyDeviceConfig()
	clearNodeDeviceConfig()
}

// clearLegacyDeviceConfig clears device-auth fields from
// platform.ConfigDir()/config.yaml, preserving node_config_dir/hostname
// (the pointer-file keys that also live in this file and must survive a
// --relogin).
func clearLegacyDeviceConfig() {
	clearDeviceFieldsPreservingNodeConfigDir(filepath.Join(platform.ConfigDir(), "config.yaml"))
}

// clearDeviceFieldsPreservingNodeConfigDir is the pure, path-parameterized
// core of clearLegacyDeviceConfig, split out so a test can pass a temp-dir
// path directly instead of needing platform.ConfigDir() to resolve there.
func clearDeviceFieldsPreservingNodeConfigDir(globalConfigFile string) {
	_ = withNodePointerLock(globalConfigFile, func() error {
		clearDeviceFieldsPreservingNodeConfigDirLocked(globalConfigFile)
		return nil
	})
}

func clearDeviceFieldsPreservingNodeConfigDirLocked(globalConfigFile string) {
	// Read existing config to preserve node_config_dir
	data, err := os.ReadFile(globalConfigFile)
	if err != nil {
		// File doesn't exist, nothing to clear
		return
	}

	var config map[string]interface{}
	if err := yaml.Unmarshal(data, &config); err != nil {
		// Can't parse, remove it entirely
		_ = os.Remove(globalConfigFile)
		return
	}

	// Preserve node_config_dir, clear device-specific fields
	nodeConfigDir, hasNodeConfigDir := config["node_config_dir"]

	// Clear device auth fields
	delete(config, "device_api_token")
	delete(config, "api_base_url")
	delete(config, "org_id")
	delete(config, "org_name")
	delete(config, "redis_url")
	delete(config, "user_email")
	delete(config, "user_name")
	delete(config, "owner_user_id")

	// If only node_config_dir remains (or nothing), write it back
	if hasNodeConfigDir {
		config["node_config_dir"] = nodeConfigDir
	}

	if len(config) == 0 {
		_ = os.Remove(globalConfigFile)
		return
	}

	// Write back preserved config
	newData, err := yaml.Marshal(config)
	if err != nil {
		_ = os.Remove(globalConfigFile)
		return
	}
	_ = os.WriteFile(globalConfigFile, newData, 0600)
}

// clearNodeDeviceConfig clears the device-auth fields from
// network.GetNodeConfigDir()/config.yaml on a --relogin, PRESERVING nexus_url
// (citadel-cli#1110). nexus_url is the node's control-plane binding, not a
// credential: --relogin re-authenticates the SAME node against the SAME
// fabric (it deliberately preserves the tsnet machine key/IP), so wiping the
// binding would strand a self-hosted-nexus node on the compiled-in default if
// the relogin were interrupted before connectToNetwork re-persists it. When
// nexus_url is the only key left the file is removed, matching the pre-#1110
// full-removal for a device-auth-only file. Best-effort: a missing file is
// not an error.
func clearNodeDeviceConfig() {
	clearNodeDeviceFieldsPreservingNexusURL(filepath.Join(network.GetNodeConfigDir(), "config.yaml"))
}

// clearNodeDeviceFieldsPreservingNexusURL is the pure, path-parameterized core
// of clearNodeDeviceConfig, split out (mirroring
// clearDeviceFieldsPreservingNodeConfigDir) so a test can pass a temp-dir path
// directly instead of resolving the machine-convergent GetNodeConfigDir().
func clearNodeDeviceFieldsPreservingNexusURL(globalConfigFile string) {
	data, err := os.ReadFile(globalConfigFile)
	if err != nil {
		return // nothing to clear
	}
	var config map[string]interface{}
	if err := yaml.Unmarshal(data, &config); err != nil {
		_ = os.Remove(globalConfigFile) // unparseable: remove wholesale (pre-#1110 behavior)
		return
	}

	nexus, hasNexus := config["nexus_url"]
	if !hasNexus {
		_ = os.Remove(globalConfigFile) // no binding to preserve: pre-#1110 full removal
		return
	}

	// Preserve only the control-plane binding; drop every device-auth field.
	preserved := map[string]interface{}{"nexus_url": nexus}
	newData, err := yaml.Marshal(preserved)
	if err != nil {
		_ = os.Remove(globalConfigFile)
		return
	}
	_ = os.WriteFile(globalConfigFile, newData, 0600)
}

// maskToken masks a token for safe logging, showing only first/last few chars.
func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 8 {
		return "***"
	}
	return token[:4] + "..." + token[len(token)-4:]
}

// saveDeviceConfigToFile saves device authentication config to the
// machine-convergent node config file. This is called after device auth to
// store the device_api_token and api_base_url.
//
// Writes to network.GetNodeConfigDir(), NOT platform.ConfigDir() (citadel-cli
// #845): the reader (getDeviceConfigFromFile) and every writer of this file
// must agree on the SAME directory regardless of invocation context (a
// root-owned systemd `citadel work` vs. an interactive non-root `citadel
// init`), or one under-reports org/user the way #726/#696 already documented
// for identity.json/ssh_sync.yaml. getDeviceConfigFromFile still falls back
// to the legacy platform.ConfigDir() location for a node registered before
// this fix.
func saveDeviceConfigToFile(token *nexus.TokenResponse) error {
	return saveDeviceConfigToDir(nodeConfigDirFn(), token)
}

// saveDeviceConfigToDir is saveDeviceConfigToFile for an explicit node config
// dir, so the enrollment core and its tests never resolve the machine's own.
func saveDeviceConfigToDir(globalConfigDir string, token *nexus.TokenResponse) error {
	globalConfigFile := filepath.Join(globalConfigDir, "config.yaml")

	// Ensure config directory exists
	if err := os.MkdirAll(globalConfigDir, 0755); err != nil {
		return fmt.Errorf("failed to create global config directory: %w", err)
	}

	// Read existing config if it exists
	var config map[string]interface{}
	data, err := os.ReadFile(globalConfigFile)
	if err == nil {
		if unmarshalErr := yaml.Unmarshal(data, &config); unmarshalErr != nil {
			config = nil
		}
	}
	if config == nil {
		config = make(map[string]interface{})
	}

	// Seed-on-first-write (citadel-cli#845): see seedAceteamAPIKeyFromLegacyFile.
	seedAceteamAPIKeyFromLegacyFile(config, filepath.Join(platform.ConfigDir(), "config.yaml"))

	// Add device API token, base URL, and org ID (secure mode)
	config["device_api_token"] = token.DeviceAPIToken
	if token.APIBaseURL != "" {
		config["api_base_url"] = token.APIBaseURL
	}
	// Persist the authenticated owner pin beside org_id (citadel-cli#2030).
	// SESSION_SEARCH requires it to match the server-attested owner. The pin is
	// only ever taken from this authenticated response: when the response omits
	// it, keep an existing pin only if the response still names the same
	// account -- both org and user email present and equal to the stored org_id
	// and user_email. Anything less deletes the pin, so a changed owner (or a
	// response that no longer identifies one) cannot inherit it silently.
	switch {
	case token.OwnerUserID != "":
		config["owner_user_id"] = token.OwnerUserID
	case ownerPinAccountsForResponse(config, token):
		// same account confirmed by both org and user email: keep the pin
	default:
		delete(config, "owner_user_id")
	}
	if token.OrgID != "" {
		config["org_id"] = token.OrgID
	}
	if token.OrgName != "" {
		config["org_name"] = token.OrgName
	}
	if token.UserEmail != "" {
		config["user_email"] = token.UserEmail
	}
	if token.UserName != "" {
		config["user_name"] = token.UserName
	}
	if token.FabricNodeID != "" {
		config["fabric_node_id"] = token.FabricNodeID
	}
	// Remove redis_url - not needed when using API mode
	delete(config, "redis_url")

	// Write back
	newData, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	if err := os.WriteFile(globalConfigFile, newData, 0600); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}

	// Verify the write survived by reading back and checking the token is present.
	// This catches filesystem issues (read-only mounts, quota exhaustion) that
	// WriteFile might not surface on some platforms.
	if err := verifyConfigPersisted(globalConfigFile, token.DeviceAPIToken); err != nil {
		return fmt.Errorf("config verification failed after write: %w", err)
	}

	// Record which machine this credential belongs to, so a later copy of the
	// disk on another machine is detectable (citadel-cli#2432).
	recordEnrollmentMachine(globalConfigDir, time.Now())

	// Fix ownership of the node config dir after a successful write (citadel-cli
	// #878, follow-up to #845/#877): when this runs as root (e.g. `sudo citadel
	// init` re-auth in the NetChoiceVerified branch, where Connect() is NOT
	// re-invoked because the network is already connected), the write above can
	// leave a root-owned config.yaml in an otherwise non-root-owned
	// network.GetNodeConfigDir(). Best-effort and a no-op when not root -- see
	// FixStatePermissions' doc comment -- so it must never turn this successful
	// write into an error return.
	fixStatePermissionsFn()

	return nil
}

// ownerPinAccountsForResponse reports whether an owner_user_id already in
// config may be kept when an authenticated device-auth response does not carry
// one. It is true only when the response still names the same account: both
// its org and user email are non-empty and equal the stored org_id and
// user_email. A missing field, or a different org or user, means the response
// no longer confirms the pinned account, so the pin must go rather than let a
// changed owner inherit it silently.
func ownerPinAccountsForResponse(config map[string]interface{}, token *nexus.TokenResponse) bool {
	if _, pinned := config["owner_user_id"]; !pinned {
		return true
	}
	if token.OrgID == "" || token.UserEmail == "" {
		return false
	}
	storedOrg, _ := config["org_id"].(string)
	storedEmail, _ := config["user_email"].(string)
	return storedOrg == token.OrgID && storedEmail == token.UserEmail
}

// seedAceteamAPIKeyFromLegacyFile carries aceteam_api_key forward from
// legacyFile into config if config doesn't already have it set.
//
// Why this exists (citadel-cli#845): readDeviceConfigFromDirs returns the
// FIRST candidate directory with a token -- it does NOT merge fields across
// candidates. aceteam_api_key is hand-set by the user directly in config.yaml
// (device auth never writes it, #495), so once this node's device config
// starts resolving from the new, preferred network.GetNodeConfigDir()
// location instead of the legacy platform.ConfigDir() one, a key that only
// exists in the legacy file would silently stop being read -- not a
// config.yaml the user touched, so citadel must not be the reason it goes
// missing. Called from every write path (saveDeviceConfigToFile,
// saveRedisURLToConfig) so the key survives regardless of which one first
// creates the new file. Idempotent: a no-op once already present in config,
// and a no-op if legacyFile has no key to carry forward.
//
// Pure aside from the one read of legacyFile (an explicit parameter, not
// platform.ConfigDir() resolved internally), so a test can point it at a
// temp file instead of the real invoker-scoped location.
func seedAceteamAPIKeyFromLegacyFile(config map[string]interface{}, legacyFile string) {
	if _, alreadySet := config["aceteam_api_key"]; alreadySet {
		return
	}
	data, err := os.ReadFile(legacyFile)
	if err != nil {
		return
	}
	var legacy struct {
		AceteamAPIKey string `yaml:"aceteam_api_key"`
	}
	if err := yaml.Unmarshal(data, &legacy); err != nil {
		return
	}
	if legacy.AceteamAPIKey != "" {
		config["aceteam_api_key"] = legacy.AceteamAPIKey
	}
}

// verifyConfigPersisted reads back the config file and verifies the token
// is present. This catches silent write failures on read-only or full filesystems.
func verifyConfigPersisted(configFile, expectedToken string) error {
	if expectedToken == "" {
		return nil // Nothing to verify
	}

	data, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("cannot read back config file %s: %w", configFile, err)
	}

	var readBack struct {
		DeviceAPIToken string `yaml:"device_api_token"`
	}
	if err := yaml.Unmarshal(data, &readBack); err != nil {
		return fmt.Errorf("config file is corrupted: %w", err)
	}

	if readBack.DeviceAPIToken != expectedToken {
		return fmt.Errorf("token mismatch: written token was not persisted (filesystem may be read-only)")
	}

	return nil
}

// saveRedisURLToConfig saves the Redis URL to the machine-convergent node
// config file (see saveDeviceConfigToFile's doc comment -- same #845 reasoning).
// Deprecated: use saveDeviceConfigToFile instead.
// This is called after a Redis-only device grant to store the org-specific
// endpoint. The write is a transport transition: any API-mode identity from a
// prior enrollment must be removed, otherwise runWork will prefer the stale
// device_api_token and silently ignore this newly issued Redis URL.
func saveRedisURLToConfig(redisURL string) error {
	return saveRedisURLToDir(nodeConfigDirFn(), redisURL)
}

// saveRedisURLToDir is saveRedisURLToConfig for an explicit node config dir.
func saveRedisURLToDir(globalConfigDir, redisURL string) error {
	globalConfigFile := filepath.Join(globalConfigDir, "config.yaml")

	// Ensure config directory exists
	if err := os.MkdirAll(globalConfigDir, 0755); err != nil {
		return fmt.Errorf("failed to create global config directory: %w", err)
	}

	// Read existing config if it exists
	var config map[string]interface{}
	data, err := os.ReadFile(globalConfigFile)
	if err == nil {
		if unmarshalErr := yaml.Unmarshal(data, &config); unmarshalErr != nil {
			// If existing config is malformed, start fresh
			config = nil
		}
	}
	if config == nil {
		config = make(map[string]interface{})
	}

	// Seed-on-first-write (citadel-cli#845): see seedAceteamAPIKeyFromLegacyFile.
	seedAceteamAPIKeyFromLegacyFile(config, filepath.Join(platform.ConfigDir(), "config.yaml"))

	// Switch atomically to direct-Redis mode. Preserve unrelated operator-owned
	// settings (notably aceteam_api_key), but remove every API identity field
	// that could select or attribute the prior enrollment. nexus_url is updated
	// by the caller after the enrollment outcome is known.
	config["redis_url"] = redisURL
	delete(config, "device_api_token")
	delete(config, "api_base_url")
	delete(config, "org_id")
	delete(config, "org_name")
	delete(config, "user_email")
	delete(config, "user_name")
	delete(config, "fabric_node_id")
	// The owner pin is API-mode identity: SESSION_SEARCH requires org_id from
	// this same file, so a direct-Redis transport cannot keep it.
	delete(config, "owner_user_id")

	// Write back
	newData, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	if err := os.WriteFile(globalConfigFile, newData, 0600); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}
	if err := verifyRedisConfigPersisted(globalConfigFile, redisURL); err != nil {
		return fmt.Errorf("config verification failed after write: %w", err)
	}

	// Fix ownership of the node config dir after a successful write --
	// see saveDeviceConfigToFile's identical comment (citadel-cli #878).
	fixStatePermissionsFn()

	return nil
}

func verifyRedisConfigPersisted(configFile, expectedURL string) error {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("cannot read back config file %s: %w", configFile, err)
	}
	var readBack struct {
		DeviceAPIToken string `yaml:"device_api_token"`
		RedisURL       string `yaml:"redis_url"`
	}
	if err := yaml.Unmarshal(data, &readBack); err != nil {
		return fmt.Errorf("config file is corrupted: %w", err)
	}
	if readBack.RedisURL != expectedURL {
		return fmt.Errorf("Redis URL mismatch: written URL was not persisted")
	}
	if readBack.DeviceAPIToken != "" {
		return fmt.Errorf("conflicting device API token remained after Redis enrollment")
	}
	return nil
}

// saveFabricNodeIDToConfig persists the numeric AceTeam fabric/platform node
// ID (aceteam #8139) to the SAME machine-convergent config.yaml
// saveDeviceConfigToFile/saveRedisURLToConfig write, using the identical
// read-existing-map/merge-one-key/write-back discipline. This is the
// citadel-side hook for whichever backend echo point lands (design doc §2):
// if it turns out to be a heartbeat ack rather than the device-auth /token
// response (already wired via saveDeviceConfigToFile above), the caller that
// parses that ack calls this directly instead of threading the value through
// a *nexus.TokenResponse.
//
// Deliberately does NOT reuse saveDeviceConfigToFile's map-building --
// SSHSyncConfig.NodeID's clobber bug (design doc §1a) is exactly a writer
// that rewrote *every* field of a shared config from a struct that only had
// one of them populated. This function reads the existing file, sets ONLY
// "fabric_node_id", and writes the merged map back -- so a caller that only
// knows the node ID (e.g. a heartbeat-ack handler with no device token in
// hand) can never blank out device_api_token or any other key.
// TestSaveFabricNodeIDToConfig_DoesNotClobberAPIToken pins this directly.
func saveFabricNodeIDToConfig(nodeID string) error {
	globalConfigDir := nodeConfigDirFn()
	globalConfigFile := filepath.Join(globalConfigDir, "config.yaml")

	if err := os.MkdirAll(globalConfigDir, 0755); err != nil {
		return fmt.Errorf("failed to create global config directory: %w", err)
	}

	var config map[string]interface{}
	data, err := os.ReadFile(globalConfigFile)
	if err == nil {
		if unmarshalErr := yaml.Unmarshal(data, &config); unmarshalErr != nil {
			config = nil
		}
	}
	if config == nil {
		config = make(map[string]interface{})
	}

	seedAceteamAPIKeyFromLegacyFile(config, filepath.Join(platform.ConfigDir(), "config.yaml"))

	config["fabric_node_id"] = nodeID

	newData, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}
	if err := os.WriteFile(globalConfigFile, newData, 0600); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}

	fixStatePermissionsFn()

	return nil
}

func generateCitadelConfig(user, nodeName, serviceName, orgID string) (string, error) {
	if initVerbose {
		fmt.Println("--- 📝 Generating configuration files ---")
	}

	homeDir, err := platform.HomeDir(user)
	if err != nil {
		return "", fmt.Errorf("failed to get home directory for user %s: %w", user, err)
	}
	configDir := filepath.Join(homeDir, "citadel-node")
	cacheDir := filepath.Join(homeDir, "citadel-cache")
	servicesDir := filepath.Join(configDir, "services")
	manifestPath := filepath.Join(configDir, "citadel.yaml")

	// Clean up previous service configurations to ensure a fresh start.
	os.RemoveAll(servicesDir)

	// Create the main config directory and the services subdirectory.
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create services directory: %w", err)
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create cache directory: %w", err)
	}

	// Always write all available service definitions to allow for easy switching later.
	for name, content := range services.ComposeMapForHost(runtime.GOOS, platform.NvidiaGPUCountForCompose) {
		filePath := filepath.Join(servicesDir, name+".yml")
		if err := os.WriteFile(filePath, []byte(content), 0600); err != nil {
			return "", err
		}
	}

	manifest := CitadelManifest{
		Node: struct {
			Name  string   `yaml:"name"`
			Tags  []string `yaml:"tags"`
			OrgID string   `yaml:"org_id,omitempty"`
		}{
			Name:  nodeName,
			Tags:  []string{"gpu", "provisioned-by-citadel"},
			OrgID: orgID,
		},
	}

	// Only add the selected service to the manifest if one was chosen.
	if serviceName != "none" {
		manifest.Services = []Service{
			{
				Name:        serviceName,
				ComposeFile: filepath.Join("./services", serviceName+".yml"),
			},
		}
	}

	yamlData, err := yaml.Marshal(&manifest)
	if err != nil {
		return "", err
	}

	if err := os.WriteFile(manifestPath, yamlData, 0600); err != nil {
		return "", err
	}

	// Set correct ownership of config and cache directories
	for _, dir := range []string{configDir, cacheDir} {
		if err := platform.ChownR(dir, user); err != nil {
			return "", fmt.Errorf("failed to change ownership of directory %s: %w", dir, err)
		}
	}

	if initVerbose {
		fmt.Printf("✅ Configuration generated in %s\n", configDir)
	} else {
		fmt.Printf("✅ Configuration generated at %s\n", configDir)
	}
	return configDir, nil
}

func isCommandAvailable(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func isRoot() bool {
	return platform.IsRoot()
}

// Seams over the machine-state-pointer wiring so the #1017 network-only fix is
// unit-testable without a real /etc/citadel or a real state dir.
var (
	initIsRootFn                    = isRoot
	initGetStateDirFn               = network.GetStateDir
	initEnsureMachineStatePointerFn = network.EnsureMachineStatePointer
)

// ensureMachineStatePointerForRootWorker records the machine-global state
// pointer from the network-only `citadel init` path (#1017). The --provision
// path already writes it (via createGlobalConfig); the default network-only path
// — what install.sh runs — returned before ever doing so, so a later
// bare-systemd ROOT worker after a human-sudo install resolved an EMPTY
// /root/citadel-node instead of the human's node dir. This mirrors what
// `citadel up` already does (EnsureMachineStatePointer in machinewide.go), and
// it is what makes the S2 layered resolver's node-dir-owner tier find the human
// on that fleet shape.
//
// Only root can write the machine-global pointer (under /etc/citadel), and only
// the root-install shapes need it (the packer/service-install shapes run the
// worker AS the target user, where owner-home resolution already converges), so
// a non-root network-only init simply skips it. Best-effort and idempotent:
// EnsureMachineStatePointer no-ops unless real state exists and no pointer is
// set yet, so it never pins a wrong path.
func ensureMachineStatePointerForRootWorker() {
	if !initIsRootFn() {
		return
	}
	if err := initEnsureMachineStatePointerFn(initGetStateDirFn()); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Could not record machine state pointer (a later worker run may not find this node): %v\n", err)
	}
}

func runCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("command '%s' failed: %s", cmd.String(), string(output))
	}
	return nil
}

// runAsUser executes a command as a specific user in a cross-platform way
// On Linux/macOS: uses sudo -H -u <user> sh -c <command>
// On Windows: runs directly (already running as Administrator)
func runAsUser(username string, cmdString string) *exec.Cmd {
	if platform.IsWindows() {
		// On Windows, run directly with cmd.exe
		// The user is already running as Administrator
		// Use cmd /c to execute the command string (supports && syntax)
		return exec.Command("cmd", "/c", cmdString)
	}
	// The rootless Podman socket lives in the owner's user manager, so the
	// commands run during Linux provisioning need that runtime directory too.
	if platform.IsLinux() {
		if owner, err := user.Lookup(username); err == nil {
			cmd := exec.Command("sudo", "-H", "-u", username, "env",
				"-u", "SUDO_USER", "-u", "SUDO_UID", "-u", "SUDO_GID",
				"XDG_RUNTIME_DIR=/run/user/"+owner.Uid,
				"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/"+owner.Uid+"/bus",
				"sh", "-c", cmdString)
			// Run from the owner's home, not the caller's working directory,
			// which the owner may be unable to enter (Podman then refuses).
			cmd.Dir = owner.HomeDir
			return cmd
		}
	}
	// On macOS, use sudo to run as the original user.
	return exec.Command("sudo", "-H", "-u", username, "sh", "-c", cmdString)
}

func ensureCoreDependencies() error {
	pm, err := platform.GetPackageManager()
	if err != nil {
		return err
	}

	// On macOS, ensure Homebrew is installed first
	if platform.IsDarwin() {
		if err := platform.EnsureHomebrew(); err != nil {
			return fmt.Errorf("failed to ensure Homebrew is installed: %w", err)
		}
	}

	// On Windows, check for winget availability
	if platform.IsWindows() {
		if _, err := exec.LookPath("winget"); err != nil {
			fmt.Fprintln(os.Stderr, "⚠️  winget not found. Package installation will be skipped.")
			fmt.Fprintln(os.Stderr, "   Install software manually or upgrade to Windows 10 1809+ / Windows 11.")
		}
		// curl is built-in on Windows 10 1803+, no additional packages needed
		if initVerbose {
			fmt.Println("     - Core dependencies already available on Windows.")
		}
		return nil
	}

	// Check which packages are needed
	var packages []string
	var missingPackages []string

	if platform.IsLinux() {
		packages = []string{"sudo", "curl", "gpg", "ca-certificates"}
	} else if platform.IsDarwin() {
		packages = []string{"curl", "gpg"} // sudo is built-in on macOS
	}

	for _, pkg := range packages {
		if !pm.IsInstalled(pkg) {
			missingPackages = append(missingPackages, pkg)
		}
	}

	// Only run apt update and install if there are missing packages
	if len(missingPackages) > 0 {
		if initVerbose {
			fmt.Printf("     - Updating package manager (%s)...\n", platform.OS())
		}
		if err := pm.Update(); err != nil {
			return fmt.Errorf("failed to update package manager: %w", err)
		}

		if initVerbose {
			fmt.Printf("     - Installing missing dependencies: %s\n", strings.Join(missingPackages, ", "))
		}
		return pm.Install(missingPackages...)
	}

	if initVerbose {
		fmt.Println("     - Core dependencies already installed.")
	}
	return nil
}

func installDocker() error {
	if initVerbose {
		fmt.Println("     - Installing Docker...")
	}

	dockerMgr, err := platform.GetDockerManager()
	if err != nil {
		return err
	}

	// Install Docker
	if err := dockerMgr.Install(); err != nil {
		return fmt.Errorf("failed to install Docker: %w", err)
	}

	// Start Docker (on Linux, this starts the daemon; on macOS, this opens Docker Desktop)
	if err := dockerMgr.Start(); err != nil {
		return fmt.Errorf("failed to start Docker: %w", err)
	}

	// Ensure user has Docker access
	originalUser := platform.GetSudoUser()
	if originalUser != "" && originalUser != "root" {
		// Check if user is already in docker group before adding
		if platform.IsLinux() {
			userMgr, err := platform.GetUserManager()
			if err == nil && !userMgr.IsUserInGroup(originalUser, "docker") {
				userAddedToDockerGroup = true
			}
		}

		if err := dockerMgr.EnsureUserInDockerGroup(originalUser); err != nil {
			return fmt.Errorf("failed to configure Docker access for user: %w", err)
		}
	}

	if initVerbose {
		if platform.IsLinux() {
			fmt.Println("\n✅ Docker installed and user configured successfully!")
			fmt.Println("--------------------------------------------------------------------------")
			fmt.Println("IMPORTANT: To apply the new group membership, you must do one of the following:")
			fmt.Println("\n  Option 1 (Recommended): Log out of your system and log back in.")
			fmt.Println("     OR")
			fmt.Println("  Option 2 (Immediate, for this terminal only): Run the following command:")
			fmt.Printf("     newgrp docker\n")
			fmt.Println("\nAfter applying the changes, you can verify that Docker runs without sudo:")
			fmt.Println("     docker run hello-world")
			fmt.Println("--------------------------------------------------------------------------")
		} else if platform.IsDarwin() {
			fmt.Println("\n✅ Docker Desktop installed successfully!")
			fmt.Println("--------------------------------------------------------------------------")
			fmt.Println("IMPORTANT: Please ensure Docker Desktop is running before continuing.")
			fmt.Println("You can verify Docker is running with:")
			fmt.Println("     docker ps")
			fmt.Println("--------------------------------------------------------------------------")
		}
	}

	return nil
}

func setupUser() error {
	if platform.IsLinux() {
		return ensureDedicatedPodmanUser()
	}
	originalUser := platform.GetSudoUser()
	if originalUser == "" || originalUser == "root" {
		if initVerbose {
			fmt.Println("     - No regular user detected ($SUDO_USER is empty or root). Skipping user setup.")
		}
		return nil
	}

	userMgr, err := platform.GetUserManager()
	if err != nil {
		return err
	}

	// Check if user exists, create if not
	if !userMgr.UserExists(originalUser) {
		if initVerbose {
			fmt.Printf("     - User '%s' not found. Creating user...\n", originalUser)
		}
		if err := userMgr.CreateUser(originalUser, false); err != nil {
			return fmt.Errorf("failed to create user %s: %w", originalUser, err)
		}

	} else if initVerbose {
		fmt.Printf("     - User '%s' already exists.\n", originalUser)
	}

	return nil
}

func installNvidiaToolkit() error {
	// NVIDIA Container Toolkit is Linux-only
	if !platform.IsLinux() {
		if initVerbose {
			fmt.Println("     - Skipping NVIDIA Container Toolkit (not required on macOS/Windows).")
		}
		return nil
	}
	if !hasNvidiaHardwareLinux() {
		return nil
	}
	if isJetsonLinux() {
		if isCommandAvailable("nvidia-ctk") {
			return nil
		}
		return fmt.Errorf("Jetson/L4T toolkit is missing nvidia-ctk; install the JetPack-matched toolkit, not the generic upstream package")
	}

	if initVerbose {
		fmt.Println("     - Installing NVIDIA Container Toolkit...")
	}

	// Remove old keyring if it exists to avoid prompts, then install toolkit
	script := `rm -f /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg \
  && curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey | gpg --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg \
  && curl -s -L https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list | \
    sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' | \
    tee /etc/apt/sources.list.d/nvidia-container-toolkit.list > /dev/null \
  && apt-get update -qq \
  && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nvidia-container-toolkit`
	cmd := exec.Command("sh", "-c", script)

	if initVerbose {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	} else {
		cmd.Stdout = nil
		cmd.Stderr = nil
	}

	return cmd.Run()
}

// configureNvidiaDocker ensures the Docker daemon is correctly configured to use the NVIDIA runtime.
func configureNvidiaDocker() error {
	// NVIDIA runtime configuration is Linux-only
	if !platform.IsLinux() {
		if initVerbose {
			fmt.Println("     - Skipping NVIDIA Docker configuration (not required on macOS/Windows).")
		}
		return nil
	}

	if initVerbose {
		fmt.Println("     - Configuring Docker for NVIDIA runtime...")
	}

	dockerMgr, err := platform.GetDockerManager()
	if err != nil {
		return err
	}

	return dockerMgr.ConfigureRuntime()
}

// connectToNetwork connects to the AceTeam Network using the embedded tsnet library.
// No external Tailscale installation is required.
//
// Only overwrites the OS hostname when the current hostname is generic (live ISO,
// fresh install). User-chosen hostnames are preserved.
func connectToNetwork(nodeName, authKey string) error {
	return connectToNetworkOpts(nodeName, authKey, false)
}

// connectToNetworkForceLogin is connectToNetwork for a fresh grant's key on a
// host that kept its saved state: tsnet would otherwise ignore the key and
// resume the previous registration.
func connectToNetworkForceLogin(nodeName, authKey string) error {
	return connectToNetworkOpts(nodeName, authKey, true)
}

func connectToNetworkOpts(nodeName, authKey string, forceLogin bool) error {
	return connectToNetworkAsOpts(nodeName, nodeName, authKey, forceLogin)
}

// Keep the operator's display/OS hostname separate from the verified mesh name.
func connectToNetworkAs(nodeName, servingName, authKey string) error {
	return connectToNetworkAsOpts(nodeName, servingName, authKey, false)
}

func connectToNetworkAsOpts(nodeName, servingName, authKey string, forceLogin bool) error {
	ip, err := registerOnNetworkAsWith(nodeName, servingName, authKey, forceLogin, nexusURL, authServiceURL)
	if err != nil {
		return err
	}
	if ip != "" {
		fmt.Printf("   IP: %s\n", ip)
	}
	return nil
}

// registerOnNetwork registers this host with authKey against the package-level
// control and auth URLs. See registerOnNetworkWith.
func registerOnNetwork(nodeName, authKey string, forceLogin bool) (string, error) {
	return registerOnNetworkWith(nodeName, authKey, forceLogin, nexusURL, authServiceURL)
}

// registerOnNetworkWith registers this host with authKey on controlURL,
// records the registered node ID for the device link and disconnects so tsnet
// flushes its state. authURL is the API whose private CA, if any, is
// persisted. It returns the network IP it was assigned, and prints nothing.
// Every failure after the connection was established disconnects.
func registerOnNetworkWith(nodeName, authKey string, forceLogin bool, controlURL, authURL string) (string, error) {
	return registerOnNetworkAsWith(nodeName, nodeName, authKey, forceLogin, controlURL, authURL)
}

// registerOnNetworkAsWith is registerOnNetworkWith with the mesh serving name
// kept separate from the operator's display/OS hostname.
func registerOnNetworkAsWith(nodeName, servingName, authKey string, forceLogin bool, controlURL, authURL string) (string, error) {
	// Record the pre-registration OS hostname (once) so it can be restored
	// later via 'citadel rename'. saveOriginalHostnameToConfig is a no-op if an
	// original hostname has already been recorded.
	if current, err := os.Hostname(); err == nil && current != "" {
		if saveErr := saveOriginalHostnameToConfig(current); saveErr != nil {
			Debug("warning: could not save original hostname to config: %v", saveErr)
		}
	}

	// Only overwrite the OS hostname if the current one is generic.
	// Preserves user-chosen hostnames like "aceteamvm" or "gpu-server".
	if current, err := os.Hostname(); err != nil || platform.IsGenericHostname(current) {
		if err := platform.SetHostname(nodeName); err != nil {
			Debug("could not set system hostname (expected without root): %v", err)
		} else {
			Debug("system hostname set to %s", nodeName)
		}
	} else {
		Debug("preserving existing OS hostname %q (registering as %q on network)", current, servingName)
	}

	// Persist the hostname to config so re-runs are stable
	if err := saveHostnameToConfig(nodeName); err != nil {
		Debug("warning: could not save hostname to config: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	config := network.ServerConfig{
		Hostname:   servingName,
		ControlURL: controlURL,
		AuthKey:    authKey,
		ForceLogin: forceLogin,
	}

	// A failed connect must not leave an earlier registration's ID for the
	// device link to use.
	setRegisteredNodeID("")
	srv, err := network.Connect(ctx, config)
	if err != nil {
		return "", fmt.Errorf("failed to connect: %w", err)
	}
	if err := persistPrivateCATrust(authURL, controlURL); err != nil {
		_ = network.Disconnect()
		return "", err
	}

	// Persist the control URL we just enrolled against so every later reconnect
	// (citadel work, control center, recoverStaleVPN) targets the SAME control
	// plane instead of the compiled-in default (citadel-cli#1110). We persist
	// the URL actually used to connect, guaranteeing persisted == connected.
	persistNexusURLBestEffort(controlURL)
	// The first successful enroll fixes the durable session mode. Authkey-only
	// nodes are presence-only; device-authorized nodes default to workers.
	if _, err := nodesession.LoadOrInitialize(network.GetNodeConfigDir(), hasDeviceConfigured()); err != nil {
		_ = network.Disconnect()
		return "", fmt.Errorf("persist node session mode: %w", err)
	}

	ip, _ := srv.GetIPv4()

	// Disconnect cleanly so tsnet flushes its state files, then the
	// post-Close chown in Disconnect() fixes ownership for the non-root
	// worker process. The work command re-establishes its own connection.
	recordRegistrationThenDisconnect(ctx, srv.Status, network.Disconnect)

	return ip, nil
}

// recordRegistrationThenDisconnect records the registered node ID and only
// then disconnects. The order is the v2.199.0 bug: the device link that
// follows needs the ID, and the global server can no longer report it after
// Disconnect.
func recordRegistrationThenDisconnect(ctx context.Context, status func(context.Context) (*network.NetworkStatus, error), disconnect func() error) {
	if st, err := status(ctx); err == nil && st != nil {
		setRegisteredNodeID(st.NodeID)
	}
	_ = disconnect()
}

// reclaimStaleNodeByHostname removes a stale Headscale node with the same
// hostname before registering a new one. This prevents duplicate nodes in the
// fabric dashboard after live ISO reboots (issue #159).
//
// The call is best-effort: failures are logged but do not block init.
func reclaimStaleNodeByHostname(apiToken, hostname string) {
	reclaimStaleNodeByHostnameWith(authServiceURL, apiToken, hostname, func(msg string) { fmt.Println(msg) })
}

// reclaimStaleNodeByHostnameWith is reclaimStaleNodeByHostname against an
// explicit auth service, reporting a completed reclaim through notify (nil:
// report nothing).
func reclaimStaleNodeByHostnameWith(authURL, apiToken, hostname string, notify func(string)) {
	if apiToken == "" || hostname == "" {
		return
	}

	Debug("reclaiming stale node with hostname '%s'...", hostname)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	result, err := nexus.ReclaimStaleNode(ctx, authURL, apiToken, hostname)
	if err != nil {
		Debug("stale node reclaim failed (non-fatal): %v", err)
		return
	}

	if result.Reclaimed && notify != nil {
		notify(fmt.Sprintf("   Reclaimed stale node '%s' (previous registration cleaned up)", hostname))
	}
	Debug("reclaim result: %s", result.Message)
}

// ensureNodeIdentity establishes the node's cryptographic identity (PR-0 of P2,
// #4583): it ensures an EC P-256 keypair exists on disk (0600, never
// transmitted) and best-effort caches the public fabric CA trust chain.
//
// The store is the machine-convergent nodeidentity.Convergent
// (network.GetNodeConfigDir()) — the SAME store the AEP receipt signer
// (internal/worker.defaultAEPSigner) uses — so the CSR key whose SPKI the
// fabric CA signs and the receipt signing key are ONE key (K-A,
// docs/design-trust-receipt-v2.md §4, aceteam#8253). On a node whose key was
// registered under the legacy invoker-scoped location, Convergent's first-use
// read-through adopts those exact bytes so the already-issued leaf stays valid.
//
// Idempotent: on re-run it loads the existing key rather than rotating it, so a
// node keeps a stable identity across `citadel init` invocations.
//
// Fully fail-open. The backend fabric CA is not activated fleet-wide yet, so
// every failure path here is logged at debug and swallowed — a node with no
// key, no CA, or a hung CA endpoint pairs and runs exactly as it does today.
// The stored key + chain only become load-bearing once P2's mTLS self-reenroll
// lands and consumes them.
func ensureNodeIdentity(baseURL string) {
	ensureNodeIdentityWithStore(nodeidentity.Convergent(network.GetNodeConfigDir()), baseURL)
}

// ensureNodeIdentityWithStore is the store-injected core of ensureNodeIdentity,
// split out so tests can drive a hermetic temp-dir store rather than the real
// machine-convergent (and, on this dev box, dev-node-pinned) directory.
func ensureNodeIdentityWithStore(store *nodeidentity.Store, baseURL string) {
	if _, err := store.GetOrCreateKey(); err != nil {
		// Non-fatal: a node without an identity key simply pairs with an authkey
		// as before. Do NOT os.Exit — this must never block init.
		Debug("node identity keypair unavailable (non-fatal): %v", err)
		return
	}
	Debug("node identity key ready at %s", store.KeyPath())

	// Fetch the public CA chain with a short timeout so a hung endpoint never
	// stalls the init happy path. 503 (CA not activated) degrades silently.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 5 * time.Second, Transport: platformhttp.New(baseURL, platformhttp.Options{})}
	if err := store.FetchCAChain(ctx, baseURL, client); err != nil {
		Debug("fabric CA chain fetch skipped (non-fatal): %v", err)
		return
	}
	Debug("fabric CA chain cached at %s", store.CAChainPath())
}

type DockerPsResult struct {
	Name  string `json:"Names"`
	Image string `json:"Image"`
}

var initOrgIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func validateInitOrgID(expected string) error {
	if expected != "" && !initOrgIDPattern.MatchString(expected) {
		return fmt.Errorf("--org must be an organization ID using letters, digits, '-' or '_'")
	}
	return nil
}

func checkInitOrg(expected, actual string) error {
	if expected == "" || expected == actual {
		return nil
	}
	return fmt.Errorf("device authorization returned a different organization; enrollment stopped before saving credentials")
}

func init() {
	rootCmd.AddCommand(initCmd)
	initCmd.Flags().StringVar(&authkey, "authkey", "", "The pre-authenticated key to join the network")
	initCmd.Flags().StringVar(&initService, "service", "", "Service to configure (vllm, ollama, llamacpp, none)")
	initCmd.Flags().StringVar(&initNodeName, "node-name", "", "Set the node name (defaults to hostname)")
	initCmd.Flags().BoolVar(&initTest, "test", true, "Run a diagnostic test after provisioning")
	initCmd.Flags().BoolVar(&initVerbose, "verbose", false, "Show detailed output during provisioning")
	initCmd.Flags().BoolVar(&initProvision, "provision", false, "Full provisioning with rootless Podman on Linux, NVIDIA toolkit, and services (requires sudo)")
	initCmd.Flags().BoolVar(&initCIRunner, "ci-runner", false, "With --provision on Linux: also create the dedicated CI runner account and supervisor (dedicated CI nodes only)")
	initCmd.Flags().BoolVar(&initRelogin, "relogin", false, "Force re-authentication while preserving IP address")
	initCmd.Flags().BoolVar(&initNewDevice, "new-device", false, "Force fresh registration, ignoring existing machine mapping")
	initCmd.Flags().StringVar(&initExpectedOrg, "org", "", "Require device authorization to return this organization ID")
	// Deprecated: --network-only is now the default behavior
	initCmd.Flags().BoolVar(&initNetworkOnly, "network-only", false, "Deprecated: network-only is now the default")
	initCmd.Flags().MarkHidden("network-only")
}
