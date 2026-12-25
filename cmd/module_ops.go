// cmd/module_ops.go
//
// liveModuleOps is the LIVE reconcile.ModuleOps adapter for the MODULE_SET
// handler (aceteam-ai/aceteam#5280). It maps the reconcile engine's narrow
// side-effect surface (install / uninstall / start / stop / list) onto the
// EXISTING catalog + compose + lockfile + manifest machinery this repo already
// uses for `citadel module install` / `citadel run` / `citadel stop`.
//
// It lives in the cmd package (not internal/worker) because it depends on the
// cmd-level manifest edges (findOrCreateManifest, addServiceToManifestWithTags,
// startService, stopServiceByCompose) that the worker package cannot import
// without a cycle. The worker handler stays decoupled and testable via the
// injected reconcile.ModuleOps interface; cmd wires this concrete adapter in
// registerPrivilegedNodeJobHandlers.
package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// newReconcileLoop builds the desired-state PULL reconcile loop (aceteam#4273).
// The loop is ON by default; it returns nil only when the operator has hit the
// CITADEL_RECONCILE_PULL kill switch, or when there is no client / node ID to
// key it by. A node with no desired-state rows converges to a no-op (see
// RefuseFullWipe below), so default-on adds no churn for unmanaged nodes.
//
// It wires the ProtoProvider (fetch DesiredState + report
// ActualState as protobuf over the device-authed client) onto the SAME live
// ModuleOps adapter and reconcile engine the MODULE_SET handler uses, so a pulled
// desired state converges through exactly the tested install/uninstall/start/stop
// machinery. RefuseFullWipe is set so an empty/misconfigured control plane cannot
// uninstall every module on the node.
//
// It must be wired in the WORKER path only (never also the control center): the
// converge loop is not idempotent telemetry, and two loops on one node would
// double-apply install/uninstall.
//
// nodeID MUST be the Headscale numeric node ID (e.g. "4321"), NOT the hostname
// (aceteam#535). The desired-state serve endpoint matches rows by a raw
// `.eq("node_id", <path param>)` against `fabric_node_status.node_id` (the
// Headscale numeric ID the backend upserts from heartbeats); a hostname never
// matches, leaving the loop non-functional. Returns nil when nodeID is empty so
// the loop is skipped rather than started under a wrong key.
//
// bridgeEndpoints (citadel#624 Phase A) is attached to the built ProtoProvider
// so its Report calls append the synthetic bridge module row alongside the
// converge result. It is typically the SAME instance runWork also wires into
// the nodestate.Emitter — see reconcile.BridgeEndpointsProvider's doc comment
// for why that sharing is what closes the "two-reporter flap". nil is fine
// (no synthetic row is ever appended).
func newReconcileLoop(client *redisapi.Client, nodeID string, bridgeEndpoints reconcile.BridgeEndpointsProvider) *reconcile.Loop {
	if reconcile.PullDisabled() {
		return nil
	}
	if client == nil || nodeID == "" {
		return nil
	}
	log := func(format string, args ...any) { fmt.Printf(format+"\n", args...) }
	provider := reconcile.NewProtoProvider(client, client, nodeID, Version)
	provider.BridgeEndpoints = bridgeEndpoints
	rec := reconcile.NewReconciler(provider, newLiveModuleOps(log), nodeID)
	rec.RefuseFullWipe = true
	// Replace the default silent tracker with one that actually prints
	// (citadel-cli#742): loud once on refused<->ok transitions, a periodic
	// summary while a refusal persists -- see reconcile.HealthTracker's doc
	// for why this replaces the old "identical WARN every pass" behavior.
	rec.Health = reconcile.NewHealthTracker(func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "   - "+format+"\n", args...)
	})
	return reconcile.NewLoop(reconcile.Config{Enabled: true, Node: nodeID}, rec)
}

// registerWorkReconcileNudge links the worker's own-stream job to its running
// pull loop. The control-center worker has no pull loop and does not register it.
func registerWorkReconcileNudge(runner *worker.Runner, orgID string, currentLoop func() *reconcile.Loop) {
	runner.RegisterHandler(worker.NewReconcileNudgeHandler(worker.ReconcileNudgeConfig{
		OrgID: orgID, NodeID: runner.NodeID(),
		Disabled: reconcile.PullDisabled,
		Nudge: func() bool {
			if currentLoop == nil {
				return false
			}
			loop := currentLoop()
			if loop == nil {
				return false
			}
			loop.Nudge()
			return true
		},
	}))
}

// liveModuleOps implements reconcile.ModuleOps against the real node.
type liveModuleOps struct {
	log func(format string, args ...any)

	// Injectable seams so the container-touching operations can be stubbed in
	// tests (the pure manifest/lockfile logic is exercised through them).
	startFn     func(name, composePath string) error
	composeDown func(composePath string, remove bool) error
	isRunning   func(name string) bool
	// resolveSource allows hermetic update tests to reach the reservation guard
	// without catalog network/cache or a live container runtime.
	resolveSource func(catalog.Source) (*catalog.ServiceManifest, string, *catalog.ResolvedModule, error)
	// Workspace resolution must return the owning catalog source with the
	// manifest and compose so a community source cannot borrow default trust.
	resolveWorkspace func() (*catalog.ResolvedCatalogService, error)
	// probeWorkspaceVolume asks the engine whether it accepts these volume
	// options; nil means the real engine.
	probeWorkspaceVolume workspaceVolumeProbe
	// composeServiceRunning reports whether the given compose SERVICE is up in the
	// given compose PROJECT (citadel#624 sub-collision 3). It is the health signal
	// for a module that declared health_check.compose_service -- one whose real
	// container is not the generic citadel-<name> convention isRunning inspects.
	composeServiceRunning func(project, service string) bool
}

// newLiveModuleOps builds the live adapter wired to this node's real edges.
func newLiveModuleOps(log func(format string, args ...any)) *liveModuleOps {
	if log == nil {
		log = func(string, ...any) {}
	}
	return &liveModuleOps{
		log:                   log,
		startFn:               func(name, path string) error { return startService(name, path) }, // cmd/service.go: docker compose up -d
		composeDown:           stopServiceByCompose,                                              // cmd/stop.go: docker compose down
		isRunning:             containerIsRunning,                                                // docker inspect state
		composeServiceRunning: composeServiceContainerRunning,                                    // docker compose -p <project> ps <service>
	}
}

// Install installs (or updates) a module from the assignment's Source with its
// Config overrides, then starts it. After a successful Install the module is
// RUNNING (the engine issues a follow-up Stop when the desired status is
// stopped). An already-installed module is updated in place via uninstall-then-
// install so its host ports free and its compose is replaced cleanly.
func (o *liveModuleOps) Install(ctx context.Context, m reconcile.ModuleAssignment) error {
	// The ci-runner module is native (citadel-cli#1536 D1): no catalog
	// resolve, no compose. Route it before anything parses the source.
	if isCIRunnerModule(m.Source) || m.Key() == cirunner.ModuleName {
		return o.ciInstall(ctx, m)
	}
	if m.Source == "vllm" || m.Key() == "vllm" {
		if err := refuseManagedVLLMWhileExternal("vllm", network.GetNodeConfigDir()); err != nil {
			return err
		}
	}
	src, err := catalog.ParseSource(m.Source)
	if err != nil {
		return fmt.Errorf("parse source %q: %w", m.Source, err)
	}

	// Resolve + verify BEFORE any teardown. The network-dependent work (git clone
	// / cosign verify) is exactly what can fail transiently, so it must happen
	// while any existing module is still installed and running -- otherwise a
	// transient failure during a routine config update would delete a running
	// module and (on retry) leave it uninstalled. See the update-in-place teardown
	// below, which is keyed on the RESOLVED manifest.Name (stable across
	// source-ref/basename differences) and runs only after resolve+verify succeed.
	workspace := src.Kind == catalog.KindCatalog && isWorkspaceName(src.Name)
	var manifest *catalog.ServiceManifest
	var composeSrc string
	var resolved *catalog.ResolvedModule
	if workspace {
		resolve := o.resolveWorkspace
		if resolve == nil {
			resolve = func() (*catalog.ResolvedCatalogService, error) {
				return catalog.ResolveCatalogServiceSelfHealing(workspaceModuleName)
			}
		}
		service, resolveErr := resolve()
		if resolveErr != nil {
			return fmt.Errorf("resolve workspace: %w", resolveErr)
		}
		if service == nil || service.SourceName != catalog.DefaultSourceName ||
			service.Manifest == nil || service.Manifest.Name != workspaceModuleName || service.ComposePath == "" {
			return fmt.Errorf("workspace requires the official catalog module")
		}
		manifest, composeSrc = service.Manifest, service.ComposePath
	} else {
		resolve := o.resolveSource
		if resolve == nil {
			resolve = resolveModuleForTUI
		}
		manifest, composeSrc, resolved, err = resolve(src)
		if err != nil {
			return fmt.Errorf("resolve %q: %w", m.Source, err)
		}
		if manifest != nil && isWorkspaceName(manifest.Name) {
			return fmt.Errorf("workspace requires the official catalog module")
		}
	}
	var workspaceStorage workspaceDisk
	if workspace {
		rt := catalog.SelectContainerRuntime()
		generated, err := workspaceComposeFile(composeSrc, m.Config, rt, func(limitBytes uint64) (workspaceDisk, error) {
			dir, err := localServiceConfigDir()
			if err != nil {
				return workspaceDisk{}, fmt.Errorf("resolve node config: %w", err)
			}
			probe := o.probeWorkspaceVolume
			if probe == nil {
				probe = probeWorkspaceVolume
			}
			workspaceStorage, err = decideWorkspaceDisk(ctx, rt, limitBytes, workspaceSeccompPath(dir), workspaceUncappedAllowed(nodePermissionsDir()), probe)
			return workspaceStorage, err
		})
		if err != nil {
			return err
		}
		defer os.RemoveAll(filepath.Dir(generated))
		// Before any teardown, and so that no start path finds a workspace
		// whose isolation this host would drop.
		if err := rt.PreflightNetworkNone(generated); err != nil {
			return fmt.Errorf("cannot install workspace: %w", err)
		}
		composeSrc = generated
		copy := *manifest
		copy.Requires.GPU = true
		manifest = &copy
	}

	configDir, err := localServiceConfigDir()
	if err != nil {
		return fmt.Errorf("resolve node config: %w", err)
	}
	// The pull loop can call Install without passing through Runner's demand
	// preemption. Guard the ENTIRE update transaction: uninstall would erase
	// the held service's reservation tag before the final start check.
	return withIncomingServiceStartGuardSource(configDir, manifest.Name, composeSrc, manifest.Requires.GPU || manifest.Requires.VRAMMinGB > 0, func(source nodeDirSource) error {
		nodeManifest, _, err := findOrCreateManifestLockedAt(configDir, source)
		if err != nil {
			return fmt.Errorf("initialize node config: %w", err)
		}
		servicesDir := filepath.Join(configDir, "services")

		trusted := catalog.IsTrusted(src)
		untrusted := !trusted
		// Catalog (Tier-0) sources are first-party and exempt from the privilege gate
		// (they have no --allow-privileged flag), matching the CLI/TUI catalog path.
		// External sources keep the hard gate: a Critical compose is REFUSED here
		// (this is a remote, non-interactive apply -- there is no operator to
		// --allow-privileged, so a privileged external module fails with a clear
		// error rather than silently running with host-root access).
		allowPrivileged := src.Kind == catalog.KindCatalog

		// Signature gate (shared core): verify a verified-publisher signature by
		// digest before install; a no-op for sources with no signature requirement.
		var lockImages []catalog.LockImage
		if resolved != nil {
			lockImages = catalog.BuildLockImages(resolved.Images)
		}
		verifyResult, err := catalog.VerifyModule(src, lockImages)
		if err != nil {
			return fmt.Errorf("verify %q: %w", manifest.Name, err)
		}
		if verifyResult.Verified {
			lockImages = markLockImagesVerified(lockImages)
		}

		// Update-in-place: reconcile drives ActionUpdate (source/config drift) through
		// Install. If the RESOLVED module name is already installed, uninstall it now
		// -- AFTER the fallible resolve+verify -- so the fresh install does not trip
		// the port-conflict / already-in-manifest guards. Keying on the resolved
		// manifest.Name (not a source basename) makes this correct even when the
		// service name differs from the source basename or changes across refs.
		// Residual (interim, acceptable): if this Uninstall succeeds but the
		// InstallFromManifest below then fails, the module is left down until the
		// job retries and reinstalls it.
		// Node-generated secrets must survive the teardown below: Uninstall deletes
		// <name>.env, so without carrying them forward here the re-install would mint
		// a NEW value on every re-assignment -- and compose would then recreate only
		// the container whose env changed, leaving its consumer running with the old
		// credential in memory. Read BEFORE the uninstall; anything the assignment
		// supplies still wins, so an explicit rotation is still possible.
		installConfig := m.Config
		if hasService(nodeManifest, manifest.Name) {
			installConfig = catalog.CarryGeneratedConfig(manifest, servicesDir, m.Config)
			o.log("MODULE_SET: %q already installed; updating in place", manifest.Name)
			if err := o.uninstallUnlocked(ctx, configDir, manifest.Name); err != nil {
				return fmt.Errorf("update %q: uninstall existing: %w", manifest.Name, err)
			}
		}
		if workspace {
			// The workspace compose already contains its vetted GPU request. An
			// override from a previous install must never be layered over it.
			gpuOverride := catalog.GPUDeviceOverridePath(servicesDir, manifest.Name)
			if err := os.Remove(gpuOverride); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove stale workspace GPU override: %w", err)
			}
			if workspaceStorage.uncapped {
				o.log("MODULE_SET: WARNING: %q runs with no disk limit by local opt-in; see 'citadel module workspace-usage'", manifest.Name)
			} else if err := writeWorkspaceSeccompProfile(workspaceStorage.seccompProfile); err != nil {
				return fmt.Errorf("write workspace seccomp profile: %w", err)
			}
		}

		// Non-interactive install: installConfig supplies the overrides; a missing
		// REQUIRED config var is a returned error (never a stdin prompt on a headless
		// node).
		result, err := catalog.InstallFromManifest(manifest, composeSrc, servicesDir, installConfig, false, allowPrivileged, untrusted, false)
		if err != nil {
			return fmt.Errorf("install %q: %w", manifest.Name, err)
		}

		// Register in the manifest (merging the module's declared routing tags).
		if err := addServiceToManifestWithTags(configDir, result.Name, manifest.NodeTags); err != nil {
			return fmt.Errorf("register %q in manifest: %w", result.Name, err)
		}

		// Record provenance so a re-run does not see spurious drift. CRITICAL: store
		// the REQUESTED source form (src.Raw) and the config, so ListInstalled reports
		// the same canonical Source + Config the desired assignment carries and the
		// engine converges to a no-op on the next pass. This is the desired-state
		// install path, so the entry is STAMPED ManagedByDesiredState (citadel#624
		// D1) -- making it, and only it, eligible for a later drift-uninstall. The
		// manifest's health_check.compose_service (if any) is carried so ListInstalled
		// resolves this module's health correctly (sub-collision 3).
		healthService := manifest.HealthCheck.ComposeService
		if workspace {
			healthService = workspaceModuleName
		}
		o.recordLock(src, resolved, result, lockImages, m.Config, healthService)

		// A fresh install/update is RUNNING: clear any stale stopped marker, then
		// compose up. (The engine will follow with Stop if desired is stopped.)
		if err := setServiceDesiredStatus(configDir, result.Name, ""); err != nil {
			o.log("MODULE_SET: could not clear stopped marker for %q: %v", result.Name, err)
		}
		composePath := filepath.Join(servicesDir, result.Name+".yml")
		if err := o.startFn(result.Name, composePath); err != nil {
			return fmt.Errorf("start %q: %w", result.Name, err)
		}
		return nil
	})
}

// Uninstall removes an installed module by name: compose down + drop it from the
// node manifest + delete its lockfile entry + remove its materialized files. It
// is the NET-NEW uninstall primitive (no imperative uninstall existed before).
// Idempotent: uninstalling a module that is not installed is a no-op success.
func (o *liveModuleOps) Uninstall(ctx context.Context, name string) error {
	if name == cirunner.ModuleName {
		return o.ciUninstall(ctx)
	}
	_, configDir, err := findAndReadManifest()
	if err != nil {
		o.log("MODULE_SET: uninstall %q: no manifest, treating as no-op", name)
		return nil
	}
	// Prevent an independent pull uninstall from erasing the held tag that
	// both the worker cleanup and all local start guards rely upon.
	return withLocalServiceStartGuard(configDir, name, func() error {
		return o.uninstallUnlocked(ctx, configDir, name)
	})
}

// Caller must hold the fine-tune reservation lock (Install or Uninstall).
func (o *liveModuleOps) uninstallUnlocked(ctx context.Context, configDir, name string) error {
	manifest, err := readManifestAt(configDir)
	if err != nil {
		// No manifest => nothing is installed => idempotent no-op.
		o.log("MODULE_SET: uninstall %q: no manifest, treating as no-op", name)
		return nil
	}

	var composeRel string
	found := false
	for _, s := range manifest.Services {
		if s.Name == name {
			composeRel = s.ComposeFile
			found = true
			break
		}
	}
	if !found {
		o.log("MODULE_SET: uninstall %q: not installed, no-op", name)
		return nil
	}

	if isWorkspaceName(name) {
		nodeWorkspaceEgress.close()
	}
	// Compose down (stop + remove containers, keep named volumes). A missing
	// compose file means the stack is already gone -> proceed to de-register. A
	// real `docker compose down` failure (e.g. docker daemon down) is TRANSIENT:
	// return it so the job retries and we do not de-register a still-running
	// stack.
	if composeRel != "" {
		composePath := filepath.Join(configDir, composeRel)
		if _, statErr := os.Stat(composePath); statErr == nil {
			if err := o.composeDown(composePath, false); err != nil {
				return fmt.Errorf("compose down %q: %w", name, err)
			}
		}
	}

	// De-register from the manifest.
	if err := removeServiceFromManifest(configDir, name); err != nil {
		return fmt.Errorf("remove %q from manifest: %w", name, err)
	}
	// Delete the lockfile provenance entry (idempotent, best-effort).
	if err := catalog.DeleteLockEntry(name); err != nil {
		o.log("MODULE_SET: could not delete lock entry for %q: %v", name, err)
	}
	// Remove the materialized compose / sandbox / env files (best-effort).
	o.removeServiceFiles(configDir, name)
	return nil
}

// Start brings an already-installed module up and clears its durable stopped
// marker so it also starts on the next boot.
func (o *liveModuleOps) Start(ctx context.Context, name string) error {
	if name == cirunner.ModuleName {
		return o.ciStart(ctx)
	}
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	// A module GPU admission preempted stays down while its preemptor holds
	// the GPU, and is restored when the preemptor stops. The reconcile loop
	// sees it as stopped and asks for a start on every pass: answer without
	// rewriting citadel.yaml or attempting a start that admission refuses.
	for _, s := range manifest.Services {
		if s.Name == name {
			if _, held := servicePreemptionHeld(manifest, s); held {
				return nil
			}
			break
		}
	}
	return withLocalServiceStartGuard(configDir, name, func() error {
		if err := setServiceDesiredStatus(configDir, name, ""); err != nil {
			return err
		}
		composePath := o.composePathFor(configDir, name)
		if composePath == "" {
			return fmt.Errorf("start %q: no compose file in manifest", name)
		}
		return o.startFn(name, composePath)
	})
}

// Stop brings an already-installed module down WITHOUT uninstalling it, and marks
// it durably stopped so the boot-time service-start paths skip it (the stop
// survives a reboot -- the sharp risk this handler must not silently regress).
func (o *liveModuleOps) Stop(ctx context.Context, name string) error {
	if name == cirunner.ModuleName {
		return o.ciStop(ctx)
	}
	_, configDir, err := findAndReadManifest()
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	// Mark durable-stopped FIRST so that even if the compose-down below is
	// interrupted, a reboot will not resurrect the service.
	if err := setServiceDesiredStatus(configDir, name, "stopped"); err != nil {
		return err
	}
	// Cut a workspace's route first, so a failed compose down cannot keep it.
	if isWorkspaceName(name) {
		nodeWorkspaceEgress.close()
	}
	composePath := o.composePathFor(configDir, name)
	if composePath == "" {
		// Installed but no compose file recorded: the marker alone makes it
		// durable. The operator stop still ends any preemption state.
		afterOperatorStop(configDir, name, true)
		return nil
	}
	if _, statErr := os.Stat(composePath); statErr != nil {
		afterOperatorStop(configDir, name, true)
		return nil
	}
	if err := o.composeDown(composePath, false); err != nil {
		return err
	}
	afterOperatorStop(configDir, name, true)
	return nil
}

// ListInstalled reports the actual on-node state of every MODULE-MANAGED
// module -- i.e. every entry the module system itself installed, as recorded
// in the lockfile -- joined with the manifest for run-state (the durable
// stopped marker) and the live container inspection for health.
//
// CRITICAL SCOPING (citadel#739): the lockfile, not the manifest `services:`
// list, is the converge engine's authority for "what is installed". A node's
// manifest also lists services that were never module-managed -- started by
// `citadel run`, provisioned by `citadel init`, or an embedded engine brought
// up some other way -- and those carry no lockfile entry. Reconcile.Reconcile
// treats anything in `actual` but not in `desired` as drift to UNINSTALL, so
// enumerating the wider manifest set here (as this used to) meant the FIRST
// non-empty desired state control-plane-side would tear down every other
// manifest service the moment it didn't also appear in that desired set --
// the empty-desired-set full-wipe guard in internal/reconcile/loop.go does not
// cover this, because the desired set here is non-empty. Scoping to the
// lockfile keeps operator-run / embedded services permanently OUTSIDE
// reconcile's uninstall authority, exactly as internal/reconcile/ops.go's
// ModuleOps.ListInstalled doc already specified ("read modules.lock ... joined
// with the live container run-state") and exactly as the OTHER ActualState
// reporter, nodestate.BuildActualState, already does (see CLAUDE.md "Two
// ActualState reporters, two different module sets").
//
// CANONICAL-FORM CONTRACT: Source is the REQUESTED source string the module
// was installed from (lockfile Source, i.e. src.Raw), so it diffs equal
// against a desired assignment expressed in the same requested form. Health
// reflects the durable stopped marker first, then the live container
// run-state.
//
// Preserves the pre-existing "no manifest => nothing installed" short-circuit
// (unrelated to #739's fix; kept as-is to minimize the blast radius of a
// change to this destructive-adjacent path) -- a node with no manifest has no
// compose files to run anything from regardless of what the lockfile claims.
func (o *liveModuleOps) ListInstalled(ctx context.Context) ([]reconcile.InstalledModule, error) {
	// The native ci-runner row (citadel-cli#1536) is reported from its own
	// record and health, independent of the manifest: it has no compose file
	// and no citadel-<name> container.
	out, err := o.listCatalogInstalled(ctx)
	return append(out, ciInstalledModules()...), err
}

// listCatalogInstalled is ListInstalled for every module except the native
// ci-runner module.
func (o *liveModuleOps) listCatalogInstalled(ctx context.Context) ([]reconcile.InstalledModule, error) {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		// No manifest => nothing installed. Not an error for the reconciler.
		return nil, nil
	}
	lf, err := catalog.LoadLockfile()
	if err != nil {
		// Can't read the module-system's install ledger: report nothing rather
		// than falling back to the wider (and, per #739, unsafe) manifest scan.
		// Mirrors nodestate.BuildActualState's "no readable lockfile -> report
		// zero modules" -- unconditional, crash-free, and it never widens the
		// converge engine's uninstall authority.
		o.log("MODULE_SET: could not read lockfile, reporting no installed modules: %v", err)
		return nil, nil
	}
	if lf == nil || len(lf.Modules) == 0 {
		return nil, nil
	}

	// The manifest is consulted ONLY to enrich run-state (the durable stopped
	// marker); it is never the enumeration source.
	servicesByName := make(map[string]Service, len(manifest.Services))
	for _, s := range manifest.Services {
		servicesByName[s.Name] = s
	}

	// Compose project a no-`-p` catalog start would derive for this node's
	// services dir (citadel#624 sub-collision 3/5): the override project when
	// --node-dir is active, else the compose default (sanitized services-dir
	// basename, exactly what whatsapp.ProjectName computes and the bespoke
	// bridge deploy already uses). Used only for HealthComposeService entries.
	servicesDir := filepath.Join(configDir, "services")
	composeProject := composeProjectOverride()
	if composeProject == "" {
		composeProject = whatsapp.ProjectName(servicesDir)
	}

	out := make([]reconcile.InstalledModule, 0, len(lf.Modules))
	for _, e := range lf.Modules {
		if e.Name == cirunner.ModuleName {
			continue
		}
		im := reconcile.InstalledModule{
			Name:      e.Name,
			Source:    e.Source,
			Ref:       e.Ref,
			Commit:    e.Commit,
			Config:    e.Config,
			ManagedBy: e.ManagedBy, // provenance for the #624 D1 uninstall guard
		}
		// Pre-canonical-form lockfile entries (or a blank Source) fall back to
		// the module name, matching NameFromSource so a desired assignment with
		// source == name still diffs equal.
		if im.Source == "" {
			im.Source = e.Name
		}
		// Health: a durable stopped marker wins (when the manifest still lists
		// this module); otherwise reflect the live container. A module that
		// declared health_check.compose_service (persisted as HealthComposeService)
		// is checked via its compose PROJECT+SERVICE, because its real container is
		// not the citadel-<name> convention isRunning inspects (the WhatsApp
		// bridge's is <project>-bridge-N, #436) -- without this it would report
		// STOPPED forever and drive a redundant ActionStart every reconcile pass.
		switch {
		case entryStartDisabled(servicesByName, e.Name):
			im.Health = reconcile.HealthStopped
		case e.HealthComposeService != "" && o.composeServiceRunning != nil:
			if o.composeServiceRunning(composeProject, e.HealthComposeService) {
				im.Health = reconcile.HealthRunning
				if isWorkspaceName(e.Name) && e.Config["WORKSPACE_EGRESS"] == "public" && nodeWorkspaceEgress.owned() &&
					(!nodeWorkspaceEgress.live() || !o.composeServiceRunning(composeProject, workspaceProxyService)) {
					// Up but with no route: an error makes the engine start it
					// again, and still lets a desired stop through.
					im.Health = reconcile.HealthError
					im.Error = "workspace egress is not running"
				}
			} else {
				im.Health = reconcile.HealthStopped
			}
		case o.isRunning(e.Name):
			im.Health = reconcile.HealthRunning
		default:
			im.Health = reconcile.HealthStopped
		}
		out = append(out, im)
	}
	return out, nil
}

// entryStartDisabled reports whether the manifest lists this module with a
// durable stopped marker.
func entryStartDisabled(servicesByName map[string]Service, name string) bool {
	s, ok := servicesByName[name]
	return ok && serviceStartDisabled(s)
}

// composeServiceContainerRunning reports whether the given compose SERVICE has a
// running container in the given compose PROJECT (`docker compose -p <project>
// ps -q <service>` + a state check). Best-effort: any docker failure returns
// false. It is the generic form of bridgeContainerRunning (cmd/whatsapp.go),
// used as ListInstalled's health seam for HealthComposeService modules.
func composeServiceContainerRunning(project, service string) bool {
	if project == "" || service == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := catalog.SelectContainerRuntime().ComposeCommandContext(ctx, "-p", project, "ps", "-q", service)
	// `compose ps` interpolates the service's file too, so a workspace-bind
	// compose (transcribe's :? guard, meeting's :- default) needs the same env
	// every other citadel compose path injects (#1783). This is a read-only
	// health probe: composeEnvProbe resolves the workspace without creating it
	// (#2067).
	cmd.Env = composeEnvProbe()
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			return validContainerID(id) && containerRunning(id)
		}
	}
	return false
}

// recordLock upserts provenance for a freshly installed/updated module, carrying
// the REQUESTED source form + config so the reconciler sees no spurious drift.
// Best-effort: a lockfile write failure is logged, not fatal to the install.
func (o *liveModuleOps) recordLock(src catalog.Source, resolved *catalog.ResolvedModule, result *catalog.InstallResult, images []catalog.LockImage, config map[string]string, healthComposeService string) {
	entry := catalog.LockEntry{
		Name:      result.Name,
		Source:    src.Raw,
		Ref:       src.Ref,
		Config:    config,
		Sandboxed: result.Sandboxed,
		// This adapter serves ONLY the desired-state / MODULE_SET converge path,
		// so everything it installs is eligible for a later drift-uninstall
		// (citadel#624 D1). An operator/catalog CLI install records its entry via
		// recordCatalogModuleLock, which leaves ManagedBy empty (protected).
		ManagedBy:            reconcile.ManagedByDesiredState,
		HealthComposeService: healthComposeService,
	}
	if resolved != nil {
		entry.ResolvedRef = resolved.ResolvedRef
		entry.Commit = resolved.Commit
		if images == nil {
			images = catalog.BuildLockImages(resolved.Images)
		}
		entry.Images = images
	}
	if err := catalog.UpsertLockEntry(entry); err != nil {
		o.log("MODULE_SET: could not record provenance for %q: %v", result.Name, err)
	}
}

// removeServiceFiles removes a module's materialized compose, sandbox override,
// and env files from the services directory. Best-effort: missing files are fine.
func (o *liveModuleOps) removeServiceFiles(configDir, name string) {
	servicesDir := filepath.Join(configDir, "services")
	for _, suffix := range []string{".yml", ".gpu.yml", ".sandbox.yml", ".env", workspaceSeccompSuffix} {
		path := filepath.Join(servicesDir, name+suffix)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			o.log("MODULE_SET: could not remove %s: %v", path, err)
		}
	}
}

// composePathFor returns the absolute compose path for a manifest service, or ""
// if the service is not in the manifest or has no compose file.
func (o *liveModuleOps) composePathFor(configDir, name string) string {
	manifest, err := readManifestAt(configDir)
	if err != nil {
		return ""
	}
	for _, s := range manifest.Services {
		if s.Name == name && s.ComposeFile != "" {
			return filepath.Join(configDir, s.ComposeFile)
		}
	}
	return ""
}

// resolveModuleContainerName resolves the container name containerIsRunning
// (and any future module-health check) should inspect for a module named
// name. Split out from containerIsRunning so the name resolution -- the part
// citadel#860 changes -- is unit-testable without a container runtime.
//
// citadel#860: for an EMBEDDED service (services.ServiceMap), the container
// name is resolved via embeddedContainerName -- override-scoped
// ("citadel-<hash>-<name>") under an active --node-dir/CITADEL_NODE_DIR,
// unchanged "citadel-<name>" otherwise -- so this agrees with what
// ensureComposeFile just materialized. Catalog/third-party module names (not
// in ServiceMap) keep the plain "citadel-<name>" convention unconditionally:
// those compose files author their own container_name and are not namespaced
// by --node-dir (see cmd/nodedir.go's package doc).
func resolveModuleContainerName(name string) string {
	if isEmbeddedService(name) {
		return embeddedContainerName(name)
	}
	return "citadel-" + name
}

// containerIsRunning reports whether the module's container is up.
// Best-effort: returns false if the engine is unavailable or the query fails.
func containerIsRunning(name string) bool {
	rt := catalog.SelectContainerRuntime()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, rt.EngineBin, "inspect", "--format", "{{.State.Running}}", resolveModuleContainerName(name)).Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// Ensure liveModuleOps implements reconcile.ModuleOps.
var _ reconcile.ModuleOps = (*liveModuleOps)(nil)
