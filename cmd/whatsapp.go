// cmd/whatsapp.go
//
// `citadel whatsapp` deploys and manages the WhatsApp (Baileys) bridge as a
// Citadel community module. The bridge is multi-tenant: one container serves
// many tenants and the per-tenant X-API-Key is the tenant selector. This
// command:
//
//   - up:      generate the admin secret (if unset), start the bridge + its
//     Postgres sidecar via docker compose, wait for health, mint a
//     tenant, then print the api_url / api_key / pairing QR.
//   - status:  show whether the bridge is running and reachable.
//   - qr:      re-fetch and print the pairing QR for the provisioned tenant.
//   - connect: print the api_url + api_key + the whatsapp_connect hint again.
//   - down:    stop the bridge stack (auth state survives in the named volume).
//
// The data-plane key handed to the aceteam `whatsapp_connect` MCP tool is the
// per-tenant `wab_...` key minted here, NOT the admin secret.
package cmd

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/tui/controlcenter"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

// defaultWhatsAppSource is the default module source for the WhatsApp bridge.
// It points at the maintainer's PERSONAL repo, not an aceteam-ai-owned image:
// the Baileys bridge is a reverse-engineered, ToS-gray integration, so the
// aceteam-ai/citadel-cli binary deliberately does not embed or own its compose
// or container image. The bridge ships from sunapi386/whatsapp-bridge and is
// deployed here via the generic module-source mechanism (catalog.ResolveSource).
const defaultWhatsAppSource = "sunapi386/whatsapp-bridge"

// WhatsApp's gateway-exposure defaults. The WhatsApp bridge manifest lives in the
// sunapi386/whatsapp-bridge repo (not editable here); once it declares a
// gateway: block (prefix/port_env/capability) the registry-driven path uses that
// verbatim. Until then -- and to keep existing deployments working across upgrade
// -- citadel defaults WhatsApp to these values, which match the required manifest
// block documented in the PR:
//
//	gateway:
//	  prefix: whatsapp
//	  port_env: BRIDGE_PORT
//	  capability: provision
const (
	whatsappGatewayPrefix     = "whatsapp"
	whatsappGatewayCapability = "provision"
)

// deployTimeout bounds the whole deploy edge (resolve module source via git clone
// + `docker compose up`). Both underlying steps shell out to git/docker without
// their own deadline, so an unreachable private repo or image registry could
// otherwise hang until the caller (a 180s backend job) gives up with no error.
// This bound guarantees DeployCompose fails fast with a descriptive message
// instead (aceteam-ai/citadel-cli#436 Landmine 2). Image pulls of the bridge +
// postgres over a slow link still need headroom, hence 150s (< the backend's
// 180s job timeout).
const deployTimeout = 150 * time.Second

var (
	waAPIKeyFlag    string // user-supplied ADMIN_API_KEY override
	waPortFlag      int    // host port to publish the bridge on
	waProxyFlag     string // optional per-tenant egress proxy
	waTenantFlag    string // tenant name (display only)
	waPublicURLFlag string // optional public URL for QR links
	waImageFlag     string // optional override for the bridge container image
	waSourceFlag    string // module source for the bridge compose (owner/repo[@ref] or git URL)
)

var whatsappCmd = &cobra.Command{
	Use:   "whatsapp",
	Short: "Deploy and manage the WhatsApp bridge community module",
	Long: `Deploy the multi-tenant WhatsApp (Baileys) bridge as a Citadel-managed
community module and link a phone by scanning a pairing QR.

The bridge runs as a two-container stack (bridge + embedded Postgres for
Baileys auth state) on this node and is reachable by the AceTeam backend over
the secure mesh network at http://<node-network-ip>:<port>.

Typical flow:
  citadel whatsapp up           # deploy + start + mint a tenant + show QR
  # scan the QR with WhatsApp -> Linked Devices -> Link a Device
  # then register it from aceteam with the whatsapp_connect MCP tool`,
}

var whatsappUpCmd = &cobra.Command{
	Use:   "up",
	Short: "Deploy, start, and provision the WhatsApp bridge",
	RunE:  runWhatsAppUp,
}

var whatsappStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the WhatsApp bridge status",
	RunE:  runWhatsAppStatus,
}

var whatsappQRCmd = &cobra.Command{
	Use:   "qr",
	Short: "Print the pairing QR for the provisioned tenant",
	RunE:  runWhatsAppQR,
}

var whatsappConnectCmd = &cobra.Command{
	Use:   "connect",
	Short: "Print the api_url + api_key to register via whatsapp_connect",
	RunE:  runWhatsAppConnect,
}

var whatsappDownCmd = &cobra.Command{
	Use:   "down",
	Short: "Stop the WhatsApp bridge (auth state is preserved)",
	RunE:  runWhatsAppDown,
}

func init() {
	rootCmd.AddCommand(whatsappCmd)
	whatsappCmd.AddCommand(whatsappUpCmd)
	whatsappCmd.AddCommand(whatsappStatusCmd)
	whatsappCmd.AddCommand(whatsappQRCmd)
	whatsappCmd.AddCommand(whatsappConnectCmd)
	whatsappCmd.AddCommand(whatsappDownCmd)

	whatsappUpCmd.Flags().StringVar(&waAPIKeyFlag, "api-key", "",
		"Admin secret (ADMIN_API_KEY) for the bridge control plane. A strong one is generated if omitted.")
	whatsappUpCmd.Flags().IntVar(&waPortFlag, "port", 0,
		"Host port to publish the bridge on. Default 0 auto-selects a free port "+
			"(8080 is held by the citadel agent on a live node). Pass a value to pin one.")
	whatsappUpCmd.Flags().StringVar(&waProxyFlag, "proxy", "",
		"Optional egress proxy for the tenant (socks5:// or http(s)://).")
	whatsappUpCmd.Flags().StringVar(&waTenantFlag, "tenant", "default", "Tenant name (label only).")
	whatsappUpCmd.Flags().StringVar(&waPublicURLFlag, "public-url", "",
		"Optional public base URL of the bridge, used only for copy-pasteable QR links.")
	whatsappUpCmd.Flags().StringVar(&waImageFlag, "image", "",
		"Override the bridge container image (BRIDGE_IMAGE). Defaults to the image declared by the module source.")
	whatsappUpCmd.Flags().StringVar(&waSourceFlag, "source", defaultWhatsAppSource,
		"Module source for the bridge compose: owner/repo[@ref] or a git URL. "+
			"The default (sunapi386/whatsapp-bridge) is a PRIVATE repo, so this node needs "+
			"git credentials (GITHUB_TOKEN or an SSH key) to clone it and a docker login to pull its private image.")
}

// servicesDirForNode resolves the node's services directory, creating the node
// config skeleton if needed.
func servicesDirForNode() (string, error) {
	_, configDir, err := findOrCreateManifest()
	if err != nil {
		return "", fmt.Errorf("initialize node configuration: %w", err)
	}
	return filepath.Join(configDir, "services"), nil
}

// bridgeBaseURL returns the loopback base URL the CLI uses to talk to the
// locally running bridge (the CLI runs on the same host as the container).
func bridgeBaseURL(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// The api_url the aceteam backend uses to reach a provisioned bridge is now the
// gateway-route mesh URL (whatsappMeshAPIURL in cmd/provisioned_gateway.go), not
// a raw http://<vpn-ip>:<bridge-port> that nothing on the tsnet stack listens on
// (aceteam-ai/citadel-cli#447).

// deployWhatsAppCompose resolves the bridge module source (git clone of the
// private repo), materializes its compose into the node's services dir, and
// starts the stack with `docker compose up -d --env-file`. It is the effectful
// deployment edge injected into whatsapp.Provision. source/image are captured
// from the caller (the CLI flags or the handler's defaults).
//
// GIT_TERMINAL_PROMPT=0 is set so a private-repo clone with missing credentials
// fails fast with a clear error instead of blocking on an interactive prompt
// (which would hang a headless node job).
// deployReport carries the NON-FATAL outcomes of a deploy back out to
// whatsappProvisionDeps, which exposes them to whatsapp.Provision through the
// optional ImagePullError dep (the DeployCompose dep itself returns only an
// error, and its signature is shared with every existing caller and test stub).
//
// Today it carries one thing: the image-pull error. A pull failure must not fail
// the provision -- a node that never ran `docker login` for the private registry
// can still serve from its cached image, and failing would regress re-provisions
// that work today -- but it must not vanish either, because "provisioned fine,
// silently still on the old image" is exactly the false-green #718 is about.
//
// The mutex is load-bearing: deployWhatsAppCompose runs the deploy in a goroutine
// and abandons it on deployTimeout, so the writer can still be running when the
// reader looks.
type deployReport struct {
	mu      sync.Mutex
	pullErr string
}

func (r *deployReport) setPullError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.pullErr = ""
		return
	}
	r.pullErr = err.Error()
}

// PullError returns the recorded pull error text ("" when the pull succeeded or
// was never attempted). It is the whatsapp.ProvisionDeps.ImagePullError edge.
func (r *deployReport) PullError() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pullErr
}

func deployWhatsAppCompose(source, image string, force bool, report *deployReport) func(servicesDir string, env map[string]string) error {
	return func(servicesDir string, env map[string]string) error {
		// Fail fast on a private-repo clone with missing credentials instead of
		// blocking on an interactive git prompt (which would hang a headless job).
		if os.Getenv("GIT_TERMINAL_PROMPT") == "" {
			_ = os.Setenv("GIT_TERMINAL_PROMPT", "0")
		}
		// Bound git's own TCP connect+overall time so an UNREACHABLE host (not just
		// a missing credential) can't wedge the clone. catalog.ResolveSource shells
		// out to `git` without a context, so this env var is how we cap it; it pairs
		// with the wall-clock deployTimeout below as defense in depth.
		if os.Getenv("GIT_HTTP_LOW_SPEED_LIMIT") == "" {
			_ = os.Setenv("GIT_HTTP_LOW_SPEED_LIMIT", "1000")
			_ = os.Setenv("GIT_HTTP_LOW_SPEED_TIME", "30")
		}

		// Run the whole effectful edge (resolve source via git clone + docker
		// compose up) under a hard deadline so a missing-creds / unreachable-registry
		// deploy reports a bounded, descriptive error rather than hanging until the
		// caller's own timeout (aceteam-ai/citadel-cli#436 Landmine 2).
		ctx, cancel := context.WithTimeout(context.Background(), deployTimeout)
		defer cancel()

		type result struct{ err error }
		done := make(chan result, 1)
		go func() {
			done <- result{err: deployWhatsAppComposeOnce(ctx, source, image, servicesDir, env, force, report)}
		}()

		select {
		case r := <-done:
			return r.err
		case <-ctx.Done():
			// The git/docker subprocess may still be draining in the background, but
			// the caller gets a prompt, actionable error instead of a silent hang.
			return fmt.Errorf("deploying the WhatsApp bridge timed out after %s: the private module repo or its image registry is unreachable, or Docker is not responding. Check network/credentials (GITHUB_TOKEN or SSH, and `docker login`) and that `docker info` works", deployTimeout)
		}
	}
}

// bridgeModuleInstalled reports whether the module system (lockfile + reconcile
// / MODULE_SET) owns the WhatsApp bridge's compose lifecycle on THIS machine --
// the citadel#624 D5 delegation trigger.
//
// It keys on node-MANIFEST membership, NOT the lockfile (citadel#624 FIX A). Two
// reasons, both load-bearing:
//
//   - Distinguishing: the module system registers the bridge in the manifest
//     (liveModuleOps.Install / catalog install -> addServiceToManifest), while
//     the bespoke `citadel whatsapp` deploy deliberately NEVER does (see
//     runWhatsAppUp). So "in the manifest" means precisely "module-owned", which
//     is exactly what D5 must delegate on -- a compose-file-exists check could
//     not tell a module install apart from a bespoke one.
//   - Machine-convergent: the manifest is read through findAndReadManifest, the
//     SAME node_config_dir resolution (config.yaml -> node_config_dir) the module
//     install uses to WRITE it, so a root systemd `citadel work` MODULE_SET
//     install and a later interactive `citadel whatsapp provision` AGREE whenever
//     they share a node_config_dir (the normal topology). The prior lockfile
//     signal did NOT: catalog.LockfilePath() is platform.ConfigDir()-scoped
//     (/etc/citadel or /root/.citadel-cli for the root worker vs ~/.citadel-cli
//     for the interactive user), so it diverged even when node_config_dir was
//     shared -- defeating D5 in exactly the systemd topology this fix targets, so
//     the bespoke deploy ran OVER the module system's files (the dual-ownership
//     D5 forbids).
//
// Best-effort: an unresolvable manifest means "not module-managed here", so the
// bespoke deploy runs as the fallback (the safe direction for a fresh/old node).
// Residual (pre-existing, out of scope): if the two invocations resolve DIFFERENT
// node_config_dirs via divergent config.yaml, they operate on different node dirs
// entirely and the only remaining shared resource is the docker compose project.
func bridgeModuleInstalled() bool {
	manifest, _, err := findAndReadManifest()
	if err != nil || manifest == nil {
		return false
	}
	return hasService(manifest, whatsapp.ServiceName)
}

// refuseBridgeProvisionUnderNodeDir refuses the bespoke bridge provision/deploy
// when a --node-dir/CITADEL_NODE_DIR override is active (citadel#624 FIX A
// hardening, caught in review). Under an override the D5 delegation signal
// (bridgeModuleInstalled, via findAndReadManifest) resolves to the OVERRIDE's
// manifest, not the real node's, so it cannot tell whether the REAL node's bridge
// is module-managed -- AND the bespoke deploy composes with a project derived
// from the override services-dir basename (servicesDirForNode is override-aware),
// which collides with the real node's "services" project and would compose over
// its bridge containers + the whatsapp_pgdata session volume (the
// citadel#853/#860 incident class). Refusing matches
// refuseIfLockfileWriteUnsupported's posture. Returns nil when no override is
// active (byte-identical behavior). `citadel work` (the WHATSAPP_PROVISION job
// path) never reaches this -- it refuses --node-dir at boot -- so only the
// interactive CLI can hit it.
func refuseBridgeProvisionUnderNodeDir() error {
	override := resolveNodeDirOverride()
	if override == "" {
		return nil
	}
	return fmt.Errorf(
		"provisioning the WhatsApp bridge does not support --node-dir/CITADEL_NODE_DIR (override %q active): "+
			"the module-ownership delegation signal resolves to the override's manifest (not the real node's), "+
			"and the bespoke deploy's compose project (from the override services-dir basename) can collide with "+
			"this machine's real 'services' project -- composing over its bridge and the whatsapp_pgdata session "+
			"volume. Unset the override to provision the bridge.", override)
}

// deployWhatsAppComposeOnce performs the actual resolve + write + compose-up. It
// is split out so deployWhatsAppCompose can run it under a hard deadline. When
// force is set it takes the force-upgrade path instead (see forceRecreateWhatsAppBridge).
func deployWhatsAppComposeOnce(ctx context.Context, source, image, servicesDir string, env map[string]string, force bool, report *deployReport) error {
	// Refuse the bespoke deploy under an active --node-dir override (citadel#624
	// FIX A hardening): the delegation signal and the compose project both resolve
	// unsafely under an override and a bespoke deploy could compose over the real
	// node's bridge. See refuseBridgeProvisionUnderNodeDir. Force takes the same
	// project/compose file, so it is refused under an override for the same reason.
	if err := refuseBridgeProvisionUnderNodeDir(); err != nil {
		return err
	}

	// Force upgrade (#1124): re-pull + force-recreate the bridge service to move a
	// node off a stale image. It deliberately BYPASSES the D5 delegation below --
	// that delegation is exactly what leaves a module-managed bridge stuck (it
	// pulls/recreates nothing) -- and it never resolves the module source or the
	// bespoke deploy, so the default (non-force) paths are untouched.
	if force {
		return forceRecreateWhatsAppBridge(ctx, image, servicesDir, env, report)
	}

	// Delegation (citadel#624 D5): when the bridge is a first-class module (a
	// lockfile entry exists), the module system (lockfile + reconcile /
	// MODULE_SET) OWNS its compose lifecycle. The bespoke deploy must NOT run a
	// SECOND owner's git-clone + `docker compose -p <project> up` over the same
	// files -- that is the "two owners over the same files" hazard D5 forbids. We
	// still persist the env the provision flow resolved (admin key / port /
	// proxy), atomically and idempotently, so the module-managed stack serves
	// them; the running stack is assumed already up by the module system, which
	// provision's WaitReady verifies next. The bespoke deploy below remains the
	// FALLBACK for lockfile-less / old nodes.
	//
	// NOTE (bounded follow-up, documented in the #624 PR): provision still selects
	// its own host port; a fully-authoritative delegation would read the
	// module-managed BRIDGE_PORT instead. Today provision reuses the persisted
	// BRIDGE_PORT (provision.go), so on a module-installed node the two already
	// agree via this same env file.
	if bridgeModuleInstalled() {
		if image != "" {
			env["BRIDGE_IMAGE"] = image
		}
		if err := whatsapp.SaveEnv(servicesDir, env); err != nil {
			return fmt.Errorf("write bridge config (module-delegated): %w", err)
		}
		fmt.Fprintln(os.Stderr, "   - WhatsApp bridge is module-managed; delegating deploy/start to the module system")
		return nil
	}

	if source == "" {
		source = defaultWhatsAppSource
	}
	src, err := catalog.ParseSource(source)
	if err != nil {
		return fmt.Errorf("invalid module source %q: %w", source, err)
	}
	resolved, err := catalog.ResolveSource(src)
	if err != nil {
		// ResolveSource's clone error already explains the private-repo
		// credential requirement (GITHUB_TOKEN / SSH / docker login).
		return fmt.Errorf("resolve WhatsApp bridge module (needs Docker + private-repo git credentials): %w", err)
	}
	composeBytes, err := os.ReadFile(resolved.ComposePath)
	if err != nil {
		return fmt.Errorf("read resolved bridge compose %s: %w", resolved.ComposePath, err)
	}
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		return fmt.Errorf("create services dir: %w", err)
	}
	composePath := whatsapp.ComposePath(servicesDir)
	if err := os.WriteFile(composePath, composeBytes, 0600); err != nil {
		return fmt.Errorf("write compose file: %w", err)
	}
	if image != "" {
		env["BRIDGE_IMAGE"] = image
	}
	// Persist env before compose pull/up so --env-file sees the admin key + port.
	// The compose declares `ADMIN_API_KEY: ${ADMIN_API_KEY:?...}`, so even `pull`
	// (which parses the file) fails without it.
	if err := whatsapp.SaveEnv(servicesDir, env); err != nil {
		return fmt.Errorf("write bridge config: %w", err)
	}
	return startBridgeStack(ctx, whatsapp.ProjectName(servicesDir), composePath, whatsapp.EnvPath(servicesDir), report)
}

// startBridgeStack refreshes the bridge image and then starts the stack. Pull
// THEN up, in that order, is the fix for aceteam-ai/citadel-cli#718: the compose
// pins the floating tag `ghcr.io/sunapi386/whatsapp-bridge:latest`, and when that
// tag is already present locally a bare `up -d` sees an unchanged config and an
// unchanged image ID and does nothing -- so a provisioned bridge could never be
// upgraded through the API, while `Provision` still reported success.
//
// A pull failure is recorded and logged but NOT fatal (see deployReport): the
// cached image still runs, and the caller learns the truth from
// ProvisionResult.ImagePullError plus the unchanged image IDs.
func startBridgeStack(ctx context.Context, project, composePath, envPath string, report *deployReport) error {
	pullErr := bridgeComposePull(ctx, project, composePath, envPath)
	if report != nil {
		report.setPullError(pullErr)
	}
	if pullErr != nil {
		// Loud, but not fatal. Provision surfaces this in its result too.
		fmt.Fprintf(os.Stderr, "   ⚠️ could not refresh the bridge image; starting the locally cached one instead: %v\n", pullErr)
	}
	return bridgeComposeUp(ctx, project, composePath, envPath)
}

// forceRecreateWhatsAppBridge is the force-upgrade deploy edge (aceteam-ai/citadel-cli
// #1124, aceteam#10220). It re-pulls the resolved bridge image tag and recreates
// the BRIDGE service only, so a node stuck on a stale image (typically a #624
// module-managed bridge whose ordinary deploy pulls/recreates nothing) can
// self-upgrade.
//
// It deliberately does NOT resolve the module source or clone anything: force is
// an UPGRADE of a bridge that is already deployed, so the compose file already
// exists (a module install materializes it at whatsapp.ComposePath, and the module
// system brings it up under whatsapp.ProjectName -- both of which this reuses). A
// not-yet-deployed node is refused rather than materialized, which keeps force
// git-credential-free on a module-managed node and leaves the bespoke/D5 paths
// untouched. The env (admin key / port / optional image override) is persisted so
// the recreated container serves it.
func forceRecreateWhatsAppBridge(ctx context.Context, image, servicesDir string, env map[string]string, report *deployReport) error {
	if !whatsapp.IsDeployed(servicesDir) {
		return fmt.Errorf("cannot force-upgrade the WhatsApp bridge: it is not deployed on this node yet (no compose file at %s). Run a normal provision first, then force-upgrade", whatsapp.ComposePath(servicesDir))
	}
	if image != "" {
		env["BRIDGE_IMAGE"] = image
	}
	if err := whatsapp.SaveEnv(servicesDir, env); err != nil {
		return fmt.Errorf("write bridge config (force upgrade): %w", err)
	}
	return forceRecreateBridgeStack(ctx, whatsapp.ProjectName(servicesDir),
		whatsapp.ComposePath(servicesDir), whatsapp.EnvPath(servicesDir), report)
}

// forceRecreateBridgeStack re-pulls the bridge image and force-recreates ONLY the
// bridge service (aceteam-ai/citadel-cli#1124). Two deliberate differences from
// startBridgeStack:
//
//   - The up carries `--no-deps --force-recreate` so compose replaces the running
//     bridge container even when the compose config is unchanged (the #718 no-op
//     that a plain `up -d` hits on an already-present floating tag). `--no-deps` is
//     REQUIRED: compose v2 applies `--force-recreate` to the dependency set too, so
//     without it the Postgres sidecar would also be recreated -- churning the DB
//     under the bridge mid-upgrade. The named auth-state volume survives a recreate
//     regardless, but "the BRIDGE service ONLY" means never touching `db`. It never
//     runs `down` and never passes `-v`, so the Baileys session is preserved (no
//     re-QR).
//   - The pull is FATAL, not best-effort. Force is an explicit upgrade ask: a
//     force-recreate onto the SAME stale image after a failed pull would report
//     status=upgraded for an upgrade that never happened -- the exact #718
//     false-green, now with a status the backend trusts. So a pull failure returns
//     here (no up issued) with the `docker login ghcr.io` hint. A SUCCESSFUL pull
//     whose digest did not move still recreates and still reports upgraded (the
//     no-op-but-still-report case), which is honest.
func forceRecreateBridgeStack(ctx context.Context, project, composePath, envPath string, report *deployReport) error {
	pullErr := bridgeComposePull(ctx, project, composePath, envPath)
	if report != nil {
		report.setPullError(pullErr)
	}
	if pullErr != nil {
		return pullErr
	}
	return bridgeComposeForceRecreateUp(ctx, project, composePath, envPath)
}

// whatsappProvisionDeps builds the ProvisionDeps for the local CLI, wiring the
// real catalog / docker / network edges. source/image are the CLI flag values.
func whatsappProvisionDeps(source, image string) whatsapp.ProvisionDeps {
	// One report per deps set, so the pull outcome recorded by DeployCompose is
	// the one ImagePullError reads back for this provision.
	report := &deployReport{}
	return whatsapp.ProvisionDeps{
		ServicesDir:   servicesDirForNode,
		DeployCompose: deployWhatsAppCompose(source, image, false, report),
		// Force-upgrade edge (#1124): re-pull + `up -d --no-deps --force-recreate`
		// the bridge service only, used INSTEAD of DeployCompose when the request
		// sets Force. Shares the same source/image/report, so the pull outcome is
		// still surfaced via ImagePullError.
		ForceRecreateCompose: deployWhatsAppCompose(source, image, true, report),
		// Image identity before/after the deploy, so an `already_linked` result
		// can be told apart from a real upgrade (#718).
		BridgeImageID:  bridgeImageIDForNode,
		ImagePullError: report.PullError,
		NewBridgeClient: func(port int, adminKey string) whatsapp.BridgeClient {
			return whatsapp.NewClient(bridgeBaseURL(port), adminKey)
		},
		// The bridge is reached by the backend through the gateway route on the
		// mesh (not a raw host port nothing listens on) -- aceteam-ai/citadel-cli
		// #447. whatsappMeshAPIURL returns the gateway-route URL,
		// exposeWhatsAppGatewayRoute wires that route to the bridge's host port,
		// and verifyBridgeReachable fails loud if the end-to-end mesh path is not
		// actually reachable (instead of a false-green).
		MeshAPIURL:         whatsappMeshAPIURL,
		ExposeGatewayRoute: exposeWhatsAppGatewayRoute,
		VerifyReachable:    verifyBridgeReachable,
		// Hand the backend the gateway cert to trust (the api_url is an https
		// gateway route) plus the plaintext URL to re-fetch it from on rotation.
		GatewayCertPEM: gatewayCertPEM,
		CertRefreshURL: certRefreshURL,
		Log: func(format string, args ...any) {
			fmt.Printf("   - "+format+"\n", args...)
		},
	}
}

func runWhatsAppUp(cmd *cobra.Command, args []string) error {
	// The bridge is deliberately NOT added to the node manifest. The generic
	// `citadel run`/`citadel work` start path runs `docker compose up` without
	// an --env-file, but this stack hard-requires ADMIN_API_KEY (and docker
	// compose only auto-loads a file literally named ".env"). Registering it
	// would make those commands fail. The bridge has its own lifecycle via
	// `citadel whatsapp up/down`; status discovery uses the compose-file
	// presence + container state, not the manifest.
	if waPortFlag > 0 {
		fmt.Printf("--- 🚀 Provisioning WhatsApp bridge on port %d ---\n", waPortFlag)
	} else {
		fmt.Println("--- 🚀 Provisioning WhatsApp bridge (auto-selecting a free host port) ---")
	}

	deps := whatsappProvisionDeps(waSourceFlag, waImageFlag)
	// The CLI also honors an explicit --api-key admin override. Provision reads
	// the stored/admin key itself, so seed it into the env file first if the
	// operator supplied one.
	if waAPIKeyFlag != "" {
		if servicesDir, err := servicesDirForNode(); err == nil {
			env, _ := whatsapp.LoadEnv(servicesDir)
			env["ADMIN_API_KEY"] = waAPIKeyFlag
			_ = whatsapp.SaveEnv(servicesDir, env)
		}
	}

	res, err := whatsapp.Provision(cmd.Context(), whatsapp.ProvisionRequest{
		Tenant:    waTenantFlag,
		Proxy:     waProxyFlag,
		PublicURL: waPublicURLFlag,
		Port:      waPortFlag,
	}, deps)
	if err != nil {
		return err
	}

	// Say what the deploy actually did to the image. A re-run that changed
	// nothing must not look like an upgrade (#718).
	printImageOutcome(res)

	// Show the connect details + pairing QR. Use the port Provision actually
	// published on (res.Port) -- with auto-selection waPortFlag is 0.
	printConnectDetails(res.Port, res.APIKey)
	fmt.Println()
	if res.AlreadyLinked {
		fmt.Println("✅ This tenant is already linked to WhatsApp -- no QR needed.")
		return nil
	}
	if res.QR == "" {
		fmt.Fprintln(os.Stderr, "   ⚠️ Could not fetch the pairing QR yet.")
		fmt.Println("   Run 'citadel whatsapp qr' in a moment to retry.")
		return nil
	}
	bold := color.New(color.Bold)
	bold.Println("Scan this QR to link WhatsApp:")
	fmt.Println("  (WhatsApp -> Settings -> Linked Devices -> Link a Device)")
	fmt.Println()
	fmt.Println(whatsapp.RenderQRANSI(res.QR))
	return nil
}

func runWhatsAppStatus(cmd *cobra.Command, args []string) error {
	servicesDir, err := servicesDirForNode()
	if err != nil {
		return err
	}
	if !whatsapp.IsDeployed(servicesDir) {
		fmt.Println("WhatsApp bridge is not deployed.")
		fmt.Println("   Hint: run 'citadel whatsapp up' to deploy it.")
		return nil
	}
	env, _ := whatsapp.LoadEnv(servicesDir)
	port := portFromEnv(env)

	bold := color.New(color.Bold)
	bold.Println("WhatsApp bridge")

	running := bridgeContainerRunning(cmd.Context(), whatsapp.ProjectName(servicesDir))
	if running {
		fmt.Printf("  Container: %s\n", color.GreenString("running"))
	} else {
		fmt.Printf("  Container: %s\n", color.YellowString("stopped"))
		fmt.Println("   Hint: run 'citadel whatsapp up' to (re)start it.")
		return nil
	}

	client := whatsapp.NewClient(bridgeBaseURL(port), env["ADMIN_API_KEY"])
	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
	defer cancel()
	if err := client.Root(ctx); err != nil {
		fmt.Printf("  Reachable: %s (%v)\n", color.YellowString("no"), err)
		return nil
	}
	fmt.Printf("  Reachable: %s\n", color.GreenString("yes"))

	if key := env["TENANT_API_KEY"]; key != "" {
		if h, err := client.Health(ctx, key); err == nil {
			loggedIn := color.YellowString("not linked (scan QR)")
			if h.LoggedIn {
				loggedIn = color.GreenString("linked")
			}
			fmt.Printf("  WhatsApp:  %s\n", loggedIn)
		}
	}

	if api := whatsappMeshAPIURL(port); api != "" {
		fmt.Printf("  api_url:   %s\n", api)
	}
	return nil
}

func runWhatsAppQR(cmd *cobra.Command, args []string) error {
	servicesDir, err := servicesDirForNode()
	if err != nil {
		return err
	}
	env, _ := whatsapp.LoadEnv(servicesDir)
	key := env["TENANT_API_KEY"]
	if key == "" {
		return fmt.Errorf("no provisioned tenant found; run 'citadel whatsapp up' first")
	}
	port := portFromEnv(env)
	client := whatsapp.NewClient(bridgeBaseURL(port), env["ADMIN_API_KEY"])
	ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
	defer cancel()
	return printQR(ctx, client, key)
}

func runWhatsAppConnect(cmd *cobra.Command, args []string) error {
	servicesDir, err := servicesDirForNode()
	if err != nil {
		return err
	}
	env, _ := whatsapp.LoadEnv(servicesDir)
	key := env["TENANT_API_KEY"]
	if key == "" {
		return fmt.Errorf("no provisioned tenant found; run 'citadel whatsapp up' first")
	}
	printConnectDetails(portFromEnv(env), key)
	return nil
}

func runWhatsAppDown(cmd *cobra.Command, args []string) error {
	servicesDir, err := servicesDirForNode()
	if err != nil {
		return err
	}
	composePath := whatsapp.ComposePath(servicesDir)
	if !whatsapp.IsDeployed(servicesDir) {
		fmt.Println("WhatsApp bridge is not deployed; nothing to stop.")
		return nil
	}
	fmt.Println("--- 🛑 Stopping WhatsApp bridge ---")
	// Must use the SAME `-p` project the stack was brought up under, otherwise
	// compose targets a different (empty) project and the containers survive.
	// Left UNSCOPED (no service argument) on purpose: `down` should take the
	// Postgres sidecar with it too. As everywhere in this file, `--remove-orphans`
	// is never passed, so the sibling modules sharing this project survive.
	out, err := runBridgeCompose(context.Background(),
		bridgeComposeArgs(whatsapp.ProjectName(servicesDir), composePath, whatsapp.EnvPath(servicesDir), "down")...)
	if err != nil {
		return fmt.Errorf("docker compose down failed:\n%s", strings.TrimSpace(string(out)))
	}
	fmt.Println("✅ WhatsApp bridge stopped. Auth state is preserved in the 'whatsapp_pgdata' volume.")
	return nil
}

// bridgeComposeUp runs `docker compose -p <project> -f <compose> --env-file <env>
// up -d bridge`.
//
// The explicit `-p <project>` (whatsapp.ProjectName(servicesDir)) is load-bearing:
// the module compose no longer hardcodes `container_name`, so compose derives each
// container's name from the project (`<project>-<service>-<index>`). Pinning the
// project explicitly (rather than relying on compose's implicit default) keeps
// up/down and the status check in agreement, and is the exact project the status
// check queries with `docker compose -p <project> ps`. The value equals the old
// implicit default (the services-dir basename) so existing volumes are preserved.
//
// It runs under ctx so a wedged `docker compose up` (e.g. pulling an image from an
// unreachable registry) fails fast with a bounded, descriptive error instead of
// hanging the caller (aceteam-ai/citadel-cli#436 Landmine 2).
func bridgeComposeUp(ctx context.Context, project, composePath, envPath string) error {
	// aceteam-ai/citadel-cli#2067: refuse the up when the workspace cannot be
	// resolved; the bridge stack must never interpolate a compose
	// ${CITADEL_WORKSPACE:-...} home default.
	if err := requireWorkspaceForComposeUp(); err != nil {
		return fmt.Errorf("docker compose up refused: %w", err)
	}
	// Scope to the bridge service. `db` still comes up: the compose declares
	// `depends_on: db: {condition: service_healthy}`, so compose starts and waits
	// on it. Naming the service keeps this invocation from ever acting on the
	// sibling modules that share the `services` compose project.
	out, err := runBridgeCompose(ctx, bridgeComposeArgs(project, composePath, envPath,
		"up", "-d", whatsapp.BridgeService)...)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("docker compose up timed out after %s (is the image registry reachable and is Docker running? check with 'docker info'):\n%s",
				deployTimeout, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("docker compose up failed:\n%s\n   Hint: is Docker running? Check with 'docker info'", strings.TrimSpace(string(out)))
	}
	return nil
}

// bridgeComposeForceRecreateUp runs `docker compose ... up -d --no-deps
// --force-recreate bridge`: the force-upgrade variant of bridgeComposeUp
// (aceteam-ai/citadel-cli#1124). `--force-recreate` replaces the running bridge
// container even when compose sees no config change (the #718 floating-tag no-op),
// and `--no-deps` scopes the recreate to the bridge service so the Postgres sidecar
// holding the Baileys auth state is never recreated. It NEVER runs `down` and NEVER
// passes `-v` or `--remove-orphans`, so the auth-state volume -- and the WhatsApp
// session -- is preserved (no re-QR). See forceRecreateBridgeStack for the cascade
// reason `--no-deps` guards against.
func bridgeComposeForceRecreateUp(ctx context.Context, project, composePath, envPath string) error {
	// aceteam-ai/citadel-cli#2067: refuse the force-recreate up when the
	// workspace cannot be resolved; it must never interpolate a compose
	// ${CITADEL_WORKSPACE:-...} home default.
	if err := requireWorkspaceForComposeUp(); err != nil {
		return fmt.Errorf("docker compose up --force-recreate refused: %w", err)
	}
	out, err := runBridgeCompose(ctx, bridgeComposeArgs(project, composePath, envPath,
		"up", "-d", "--no-deps", "--force-recreate", whatsapp.BridgeService)...)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("docker compose up --force-recreate timed out after %s (is the image registry reachable and is Docker running? check with 'docker info'):\n%s",
				deployTimeout, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("docker compose up --force-recreate failed:\n%s\n   Hint: is Docker running? Check with 'docker info'", strings.TrimSpace(string(out)))
	}
	return nil
}

// bridgeComposePull refreshes the bridge image from the registry (`docker compose
// ... pull bridge`), the step whose absence made an upgrade impossible (#718).
//
// It is scoped to the `bridge` service and deliberately does NOT pass
// `--include-deps`: an unscoped pull would also refresh `postgres:16-alpine`, and
// if that tag has moved the following `up` recreates the Postgres sidecar that
// holds the Baileys auth state. That is gratuitous risk for a bridge upgrade.
//
// `--ignore-pull-failures` is likewise deliberately NOT used: it makes compose
// exit 0 on a failed pull, which would destroy the very signal this change
// exists to surface. The failure is handled by the caller instead
// (startBridgeStack), which records it and proceeds with the cached image.
func bridgeComposePull(ctx context.Context, project, composePath, envPath string) error {
	out, err := runBridgeCompose(ctx, bridgeComposeArgs(project, composePath, envPath,
		"pull", whatsapp.BridgeService)...)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("docker compose pull timed out after %s (is the image registry reachable? check with 'docker info' and, for the private bridge image, 'docker login ghcr.io'):\n%s",
				deployTimeout, strings.TrimSpace(string(out)))
		}
		return fmt.Errorf("docker compose pull failed (is the image registry reachable and is this node logged in? the bridge image is private -- try 'docker login ghcr.io'):\n%s",
			strings.TrimSpace(string(out)))
	}
	return nil
}

// bridgeComposeArgs builds the argv for a docker compose invocation against the bridge
// stack. Every bridge compose call must carry the same `-p <project> -f <compose>
// --env-file <env>` triple: the project keeps up/pull/ps/down in agreement, and
// the env file carries ADMIN_API_KEY, which the compose file interpolates with
// `:?` (so even `pull` fails to parse without it).
func bridgeComposeArgs(project, composePath, envPath string, rest ...string) []string {
	args := []string{"compose", "-p", project, "-f", composePath, "--env-file", envPath}
	return append(args, rest...)
}

// bridgeComposeEnv is the environment for bridge compose subprocesses that
// MUTATE the stack (`up`, `up --force-recreate`, `pull`, `down`). It does
// NOT reuse cmd/service.go's composeEnv: that one also injects the citadel-owned
// host-port vars the embedded inference composes guard with `:?`, none of which
// the bridge compose declares. It still exports the resolved CITADEL_WORKSPACE
// like every citadel compose call, so a future bridge workspace bind cannot
// start depending on a compose default (#1783).
//
// COMPOSE_IGNORE_ORPHANS silences the orphan warning. The bridge shares the
// `services` compose project with every other module on the node (citadel-tei,
// citadel-unlimited-ocr, and friends, each from its own sibling .yml), and
// compose computes orphans from the services of the LOADED file -- so naming the
// `bridge` service on the command line does not suppress it. Never pass
// `--remove-orphans` here: in this shared project it would delete those modules.
//
// The workspace is resolved with resolveWorkspaceDir (which creates the
// directory when missing): these are the mutation paths, and the
// bridgeComposeUp/bridgeComposeForceRecreateUp guards (aceteam-ai/citadel-cli
// #2067) already refuse an unresolvable workspace before compose runs. The
// read-only `ps` probes use bridgeComposeProbeEnv instead.
func bridgeComposeEnv() []string {
	env := append(os.Environ(), "COMPOSE_IGNORE_ORPHANS=true")
	if ws := resolveWorkspaceDir(); ws != "" {
		env = append(env, "CITADEL_WORKSPACE="+ws)
	}
	return env
}

// bridgeComposeProbeEnv is the environment for READ-ONLY bridge compose probes
// (the `compose ps` container checks in bridgeContainerIDScoped). Identical to
// bridgeComposeEnv except the workspace is resolved with workspaceDirPathAbs,
// which creates nothing and warns on nothing: a health probe must not
// materialize the workspace directory as a side effect
// (aceteam-ai/citadel-cli#2067).
func bridgeComposeProbeEnv() []string {
	env := append(os.Environ(), "COMPOSE_IGNORE_ORPHANS=true")
	if ws := workspaceDirPathAbs(); ws != "" {
		env = append(env, "CITADEL_WORKSPACE="+ws)
	}
	return env
}

// runBridgeCompose executes `docker <args...>` and returns its combined output.
// It is a package-level var (the same seam as internal/catalog's
// runCosignVerify) so tests can assert the exact argv -- including that a pull
// precedes the up -- without a Docker daemon.
var runBridgeCompose = func(ctx context.Context, args ...string) ([]byte, error) {
	// args always begin with "compose" (bridgeComposeArgs); strip that leading
	// element and let rt.ComposeCommandContext re-add the runtime's own compose
	// front-end prefix (docker/`podman compose`/podman-compose). Byte-identical
	// to the prior exec.CommandContext(ctx, "docker", args...) on a docker node.
	sub := args
	if len(sub) > 0 && sub[0] == "compose" {
		sub = sub[1:]
	}
	dc := catalog.SelectContainerRuntime().ComposeCommandContext(ctx, sub...)
	dc.Env = bridgeComposeEnv()
	return dc.CombinedOutput()
}

// bridgeContainerRunning reports whether the bridge app container of the given
// compose project is in the running state. It resolves the container by compose
// project (NOT a hardcoded name), so it stays correct now that the module compose
// derives `<project>-bridge-<index>` names. Best-effort: false if Docker is
// unavailable or no such container exists.
//
// It uses `docker compose -p <project> ps` scoped to the bridge service, then
// confirms the state via `docker inspect` so a "created but not running"
// container reads as stopped (matching the old inspect-based semantics).
//
// The deadline derives from the caller's ctx, so a cancelled caller (shutdown)
// stops the compose and inspect subprocesses instead of waiting them out.
func bridgeContainerRunning(ctx context.Context, project string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	id, err := bridgeContainerID(ctx, project)
	if err != nil || id == "" || !validContainerID(id) {
		return false
	}
	return containerRunningCtx(ctx, id)
}

// bridgeContainerID returns the container ID of the bridge app service in the
// given compose project, or "" if the stack is not up. It asks compose to list
// the `bridge` service's container id(s); `-q` prints ids of containers for the
// project (running ones), so an empty result means the stack is down.
func bridgeContainerID(ctx context.Context, project string) (string, error) {
	return bridgeContainerIDScoped(ctx, project, false)
}

// bridgeContainerIDScoped is bridgeContainerID with an option to include
// stopped containers (`ps -a`), which the integration monitor needs to tell a
// crashed (exited) bridge from one whose container was removed by a down.
func bridgeContainerIDScoped(ctx context.Context, project string, includeStopped bool) (string, error) {
	ids, err := bridgeContainerIDs(ctx, project, includeStopped)
	if err != nil || len(ids) == 0 {
		return "", err
	}
	// Callers that need only "is the bridge up" see running containers alone
	// (no -a), where the first line is the single bridge replica.
	return ids[0], nil
}

// bridgeContainerIDs lists every container id compose reports for the bridge
// service. With includeStopped (`ps -a`) it includes exited and created
// containers, so a leftover one-off container can sit beside the real bridge;
// callers that read that list must pick among them (see chooseBridgeContainer).
func bridgeContainerIDs(ctx context.Context, project string, includeStopped bool) ([]string, error) {
	args := []string{"-p", project, "ps"}
	if includeStopped {
		args = append(args, "-a")
	}
	args = append(args, "-q", whatsapp.BridgeService)
	cmd := catalog.SelectContainerRuntime().ComposeCommandContext(ctx, args...)
	// Read-only probe: side-effect-free workspace resolution (#2067).
	cmd.Env = bridgeComposeProbeEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// validContainerID reports whether id has the form the container engine prints
// for a container id: lowercase hex, 12 to 64 characters. It is the guard
// before an id from `compose ps` becomes an argument to `inspect`: an id that
// starts with a dash would be read as a flag, and anything that is not hex is
// not an id the engine produced.
func validContainerID(id string) bool {
	if len(id) < 12 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// bridgeImageIDForNode reports the docker image ID (sha256:...) the bridge
// container is CURRENTLY running, or "" when the bridge is not running, Docker
// is unavailable, or the node config cannot be resolved.
//
// It reads the RUNNING CONTAINER's image (`docker inspect {{.Image}}`), NOT the
// local `:latest` tag. That distinction is the whole point: after a pull the tag
// already resolves to the new image while the container keeps running the old one
// until compose recreates it, so a tag-derived value would claim an upgrade that
// never happened (aceteam-ai/citadel-cli#718).
//
// Best-effort by contract: every failure returns "", which Provision reads as
// "unknown" and never as "upgraded".
func bridgeImageIDForNode() string {
	servicesDir, err := servicesDirForNode()
	if err != nil {
		return ""
	}
	return bridgeImageIDForProject(whatsapp.ProjectName(servicesDir))
}

// bridgeImageIDForProject is bridgeImageIDForNode for a known compose project.
func bridgeImageIDForProject(project string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := bridgeContainerID(ctx, project)
	if err != nil || id == "" || !validContainerID(id) {
		return ""
	}
	out, err := catalog.SelectContainerRuntime().EngineCommandContext(ctx, inspectArgs("{{.Image}}", id)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// shortImageID trims a docker image ID to the 12-hex-char form docker itself
// prints, for human-facing output. Non-sha256 or short values pass through.
func shortImageID(id string) string {
	trimmed := strings.TrimPrefix(id, "sha256:")
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
}

// containerRunning reports whether a container (by name or ID) is in the running
// state. The inspect call is bounded so a hung Docker daemon cannot freeze the
// integration monitor (or any other caller) indefinitely.
func containerRunning(nameOrID string) bool {
	return containerRunningCtx(context.Background(), nameOrID)
}

// containerRunningCtx is containerRunning with the inspect deadline derived
// from the caller's ctx.
func containerRunningCtx(ctx context.Context, nameOrID string) bool {
	ctx, cancel := context.WithTimeout(ctx, containerInspectTimeout)
	defer cancel()
	out, err := catalog.SelectContainerRuntime().EngineCommandContext(ctx, inspectArgs("{{.State.Status}}", nameOrID)...).Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "running"
}

// inspectArgs builds the `inspect` argv for one container. The `--` ends option
// parsing so the id is always read as an operand, even if a caller's guard is
// ever loosened.
func inspectArgs(format, nameOrID string) []string {
	return []string{"inspect", "--format", format, "--", nameOrID}
}

// containerInspectTimeout bounds the `container inspect` probe. It is a variable
// so tests can shorten it.
var containerInspectTimeout = 10 * time.Second

// portFromEnv extracts the configured bridge port, defaulting to DefaultPort.
func portFromEnv(env map[string]string) int {
	if v := env["BRIDGE_PORT"]; v != "" {
		var p int
		if _, err := fmt.Sscanf(v, "%d", &p); err == nil && p > 0 {
			return p
		}
	}
	return whatsapp.DefaultPort
}

// printImageOutcome reports whether the deploy actually moved the bridge onto a
// new image. Before #718 a re-run on a stale image was indistinguishable from a
// real upgrade -- both printed the same success -- so the no-op case is stated
// explicitly rather than left silent.
func printImageOutcome(res *whatsapp.ProvisionResult) {
	switch {
	case res.Upgraded:
		fmt.Printf("   - bridge image upgraded: %s -> %s\n",
			shortImageID(res.ImageIDBefore), shortImageID(res.ImageIDAfter))
	case res.ImagePullError != "":
		fmt.Fprintf(os.Stderr, "   ⚠️ bridge image NOT refreshed (%s); it is running the locally cached image %s\n",
			res.ImagePullError, shortImageID(res.ImageIDAfter))
	case res.ImageIDBefore != "" && res.ImageIDAfter != "":
		fmt.Printf("   - bridge image unchanged (%s); already up to date\n", shortImageID(res.ImageIDAfter))
	}
}

// printConnectDetails prints the api_url + api_key and the whatsapp_connect hint.
func printConnectDetails(port int, apiKey string) {
	bold := color.New(color.Bold)
	fmt.Println()
	bold.Println("Register this bridge in AceTeam:")

	apiURL := whatsappMeshAPIURL(port)
	if apiURL == "" {
		gf := gatewayFactsForURL()
		gwPort := gf.Port
		scheme := "https"
		if !gf.UseTLS {
			scheme = "http"
		}
		apiURL = fmt.Sprintf("%s://<this-node-network-ip>:%d%s", scheme, gwPort, gateway.ModuleRoutePath(whatsappGatewayPrefix))
		fmt.Println(color.YellowString("  (node is not connected to the AceTeam Network -- substitute its mesh IP below)"))
	}
	fmt.Printf("  api_url:  %s\n", color.CyanString(apiURL))
	fmt.Printf("  api_key:  %s\n", color.CyanString(apiKey))
	fmt.Println()
	fmt.Println("  In AceTeam, call the whatsapp_connect MCP tool with the values above:")
	fmt.Printf("    whatsapp_connect(api_url=%q, api_key=%q)\n", apiURL, apiKey)
	fmt.Println()
	if whatsappNonMeshPrivateHost(apiURL) {
		fmt.Println(color.YellowString("  Note: this api_url is a non-mesh private host, so the AceTeam backend must"))
		fmt.Println(color.YellowString("        run with WHATSAPP_ALLOW_PRIVATE_NETWORK=true to dial it. The flag is"))
		fmt.Println(color.YellowString("        only for non-mesh private hosts, not for the mesh."))
	} else {
		fmt.Println("  The bridge is reachable over the mesh by default; no backend flag is needed.")
	}
}

// whatsappNonMeshPrivateHost reports whether the host in apiURL is a private
// RFC1918 address that is NOT on the mesh (100.64.0.0/10, CGNAT). The aceteam
// backend's SSRF guard allows the mesh range by default, so only a non-mesh
// private host needs WHATSAPP_ALLOW_PRIVATE_NETWORK=true. Unparseable hosts
// (empty, hostname, or the off-mesh placeholder) count as non-private, so no
// flag note is shown.
func whatsappNonMeshPrivateHost(apiURL string) bool {
	if apiURL == "" {
		return false
	}
	u, err := url.Parse(apiURL)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return false
	}
	if _, mesh, err := net.ParseCIDR("100.64.0.0/10"); err == nil && mesh.Contains(ip) {
		return false
	}
	return ip.IsPrivate()
}

// buildWhatsAppCallbacks wires the WhatsApp page's lifecycle hooks to the same
// node-config + bridge-client logic the CLI uses, so the TUI and CLI stay in
// lockstep. All hooks are best-effort and never panic.
func buildWhatsAppCallbacks() controlcenter.WhatsAppCallbacks {
	return controlcenter.WhatsAppCallbacks{
		Status: func() controlcenter.WhatsAppStatus {
			st := controlcenter.WhatsAppStatus{}
			servicesDir, err := servicesDirForNode()
			if err != nil {
				st.Err = err.Error()
				return st
			}
			st.Deployed = whatsapp.IsDeployed(servicesDir)
			if !st.Deployed {
				return st
			}
			env, _ := whatsapp.LoadEnv(servicesDir)
			port := portFromEnv(env)
			st.APIKey = env["TENANT_API_KEY"]
			st.APIURL = whatsappMeshAPIURL(port)
			st.Running = bridgeContainerRunning(context.Background(), whatsapp.ProjectName(servicesDir))
			if !st.Running {
				return st
			}
			client := whatsapp.NewClient(bridgeBaseURL(port), env["ADMIN_API_KEY"])
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if err := client.Root(ctx); err != nil {
				return st
			}
			st.Reachable = true
			if st.APIKey != "" {
				if h, err := client.Health(ctx, st.APIKey); err == nil {
					st.LoggedIn = h.LoggedIn
				}
			}
			return st
		},
		Deploy: func() (string, string, error) {
			// Reset deploy flags to their declared defaults so a TUI-driven
			// deploy is deterministic regardless of any prior CLI invocation.
			waAPIKeyFlag = ""
			waPortFlag = 0 // auto-select a free host port (issue #438)
			waProxyFlag = ""
			waTenantFlag = "default"
			waPublicURLFlag = ""
			waSourceFlag = defaultWhatsAppSource

			if err := runWhatsAppUp(whatsappUpCmd, nil); err != nil {
				return "", "", err
			}
			servicesDir, err := servicesDirForNode()
			if err != nil {
				return "", "", err
			}
			env, _ := whatsapp.LoadEnv(servicesDir)
			return whatsappMeshAPIURL(portFromEnv(env)), env["TENANT_API_KEY"], nil
		},
		Stop: func() error {
			return runWhatsAppDown(whatsappDownCmd, nil)
		},
		QRBlocks: func() (string, error) {
			servicesDir, err := servicesDirForNode()
			if err != nil {
				return "", err
			}
			env, _ := whatsapp.LoadEnv(servicesDir)
			key := env["TENANT_API_KEY"]
			if key == "" {
				return "", fmt.Errorf("no provisioned tenant")
			}
			port := portFromEnv(env)
			client := whatsapp.NewClient(bridgeBaseURL(port), env["ADMIN_API_KEY"])
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			payload, err := client.QRString(ctx, key)
			if err != nil {
				return "", err
			}
			return whatsapp.RenderQRBlocks(payload), nil
		},
	}
}

// printQR fetches and renders the pairing QR for a tenant.
func printQR(ctx context.Context, client *whatsapp.Client, apiKey string) error {
	payload, err := client.QRString(ctx, apiKey)
	if err != nil {
		return err
	}
	if payload == "" {
		fmt.Println("✅ This tenant is already linked to WhatsApp -- no QR needed.")
		return nil
	}
	bold := color.New(color.Bold)
	bold.Println("Scan this QR to link WhatsApp:")
	fmt.Println("  (WhatsApp -> Settings -> Linked Devices -> Link a Device)")
	fmt.Println()
	fmt.Println(whatsapp.RenderQRANSI(payload))
	return nil
}
