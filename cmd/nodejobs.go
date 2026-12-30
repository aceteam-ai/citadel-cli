package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/aep"
	"github.com/aceteam-ai/citadel-cli/internal/cacheindex"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/finetunesafety"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/pairingdisplay"
	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/tmux"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/aceteam-ai/citadel-cli/internal/workflow"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// nodeJobHandlerOpts bundles the node/environment edges the node-job handler set
// needs. It is shared by BOTH `citadel work` (runWork) and the control-center TUI
// (runTUIWorker) so a control-center-only node handles the exact same node-job set
// as the dedicated worker — no more "node vX has no handler for WHATSAPP_PROVISION"
// when only the control center runs (the competing-consumer incident).
type nodeJobHandlerOpts struct {
	Source worker.JobSource
	// OrgID is the organization chosen for this worker's per-node queue.
	OrgID string
	// NodeID is the exact Headscale node identifier used for control jobs.
	NodeID string
	// InventoryCollect is an optional in-process observation seam for tests.
	// Production callers leave it nil and use the lazy native collector.
	InventoryCollect func(context.Context) (laneinventory.Report, error)
	InventoryEnabled func() bool
	// LaneExec is an optional tmux seam for tests. Production leaves it nil
	// and LANE_OPERATION resolves tmux lazily, once.
	LaneExec laneop.Exec
	// TranscriptOpen and TranscriptResolve are optional test seams for
	// SESSION_TRANSCRIPT_READ. Production leaves them nil and reads only this
	// account's own harness files for the session the node itself observes.
	TranscriptOpen    transcriptOpener
	TranscriptResolve func(ctx context.Context, panePID, serverPID, harnessPID string) (harness, sessionID string, err error)
	// BindTickets are shared with this process's private local bind socket.
	BindTickets *laneop.BindTickets
	// WorkspaceDir is the sandbox root for file-operation handlers.
	WorkspaceDir string
	// ConfigDir is the citadel.yaml manifest directory (enables service handlers).
	// May be empty (the control center historically ran without it).
	ConfigDir string
	// PermissionsDir is the authoritative machine-level node configuration
	// directory. It must not depend on which user launched the worker.
	PermissionsDir string
	// IndexesDir is the machine-convergent base dir for per-org namespaced index
	// DBs (aceteam#10876 C2), <node_config_dir>/indexes. Threaded to the
	// FILE_INDEX / FILE_SEMANTIC_SEARCH handlers.
	IndexesDir string
	// WorkReceiptSigner / WorkReceiptNodeID make FILE_INDEX + embedding sign their
	// work receipts as fail-closed dispatched work (aceteam#10876 C7). Threaded to
	// the worker handler set; nil leaves those handlers unsigned.
	WorkReceiptSigner aep.Signer
	WorkReceiptNodeID string
	// ReceiptRoutingNodeID is the id this worker serves under (its per-node stream
	// and heartbeat node id). Chat receipts sign it, the same value as
	// WorkReceiptNodeID (citadel-cli#1638). Empty keeps the default.
	ReceiptRoutingNodeID string
	// AllowReadOutsideWorkspace lets read-only file handlers escape the sandbox.
	AllowReadOutsideWorkspace bool
	// AuthorizedRoots resolves the operator-bound authorized roots a dispatched
	// read job may access in addition to the workspace (aceteam#10876 C6). Live
	// (read per dispatch) so a newly-bound root is honored without a restart.
	AuthorizedRoots func() []string
	// ShellDisabled omits SHELL_COMMAND because it cannot execute while disabled.
	ShellDisabled bool
	// ShellEnabled reloads the persisted shell permission for each job so a
	// config push applies without a worker restart.
	ShellEnabled func() bool
	// ShellHasPasscode reports whether a node passcode is configured, so an enabled
	// shell can distinguish passcode_not_set from passcode_invalid. Required whenever
	// ShellDisabled is false: a nil signal makes shell fail closed. Wired from the
	// persisted node passcode.
	ShellHasPasscode func() bool
	// ShellVerifyPasscode gates an ENABLED SHELL_COMMAND handler on the per-node
	// passcode (aceteam#6524). Required whenever ShellDisabled is false: a nil
	// verifier makes shell fail closed. Wired from the persisted node passcode.
	ShellVerifyPasscode func(pin string) bool
	// DesktopDisabled skips registration of the screen/VNC/desktop handlers
	// (aceteam#6524). Wired from the persisted `desktop` node permission
	// (default-DENY on a fresh node).
	DesktopDisabled bool
	// DesktopEnabled reloads the persisted desktop permission for each routing
	// decision so configuration pushes take effect without a restart.
	DesktopEnabled func() bool
	// BrowserEnabled gates isolated co-browse jobs independently of Desktop.
	BrowserEnabled      func() bool
	SetupPostureEnabled func() bool
	// DesktopPasscodeState gates desktop jobs on the node passcode, like
	// SHELL_COMMAND. Required whenever desktop is enabled; nil refuses.
	DesktopPasscodeState func() (jobs.PasscodeState, error)
	// ShellPasscodeState is the strict, lockout-aware passcode state for
	// SHELL_COMMAND.
	ShellPasscodeState func() (jobs.PasscodeState, error)
	// PasscodeThrottle is the node's shared wrong-passcode throttle.
	PasscodeThrottle *jobs.PasscodeThrottle
	// FilesDisabled skips registration of the file browse/host handlers
	// (aceteam#6524). Wired from the persisted `files` node permission
	// (default-DENY on a fresh node).
	FilesDisabled bool
	// FilesEnabled reloads the persisted files permission for each routing
	// decision so revocation immediately removes execution authority.
	FilesEnabled func() bool
	// LogFn routes legacy handler job output through a callback instead of stdout.
	LogFn func(level, msg string)
	// WorkflowExec backs the WORKFLOW_RUN handler. Required.
	WorkflowExec *workflow.Executor
	// HandlerLog is the plain logger the privileged handlers (AGENT_UPDATE,
	// WHATSAPP_PROVISION) use for their own progress lines. Required.
	HandlerLog func(format string, args ...any)
	// PinnedServices is the node's pinned_services allowlist (citadel #577). Used
	// by the model-hotswap swap manager (#632) so a pinned engine is never
	// evicted to swap in another. Optional.
	PinnedServices []string
	// InstanceEnabled is true only when this node has enabled Proxmox
	// provisioning configuration. INSTANCE_* is otherwise not dispatchable.
	InstanceEnabled bool
}

// buildNodeJobHandlers returns the base node-job handler set: the legacy Nexus
// handlers (shell, file ops, service management, inference, ...) plus the workflow
// handler. It is the initial handler slice passed to worker.NewRunner. The
// privileged, runner-coupled handlers (AGENT_UPDATE, WHATSAPP_PROVISION) are added
// afterward via registerPrivilegedNodeJobHandlers, because they need the live
// runner's Drain/ActiveJobs for the "publish result, THEN restart" ordering.
//
// The second return value is the model-hotswap swap manager attached to the
// llm_inference handler (nil under the break-glass disable, or no config dir) --
// it is constructed here, not at the heartbeat collector site, so callers that
// want to surface swap activity on the heartbeat (citadel-cli#717) must thread
// it through themselves; see cmd/work.go's nodeSwapManager/swapStatsFn.
func buildNodeJobHandlers(opts nodeJobHandlerOpts) ([]worker.JobHandler, *worker.SwapManager) {
	handlers := worker.CreateLegacyHandlersWithOpts(worker.LegacyHandlerOpts{
		ServiceOrgID:              opts.OrgID,
		ServiceNodeID:             opts.NodeID,
		CobrowseRecoveryNodeID:    opts.NodeID,
		CobrowseRecoveryOrgID:     opts.OrgID,
		LogFn:                     opts.LogFn,
		WorkspaceDir:              opts.WorkspaceDir,
		ConfigDir:                 opts.ConfigDir,
		PermissionsDir:            opts.PermissionsDir,
		IndexesDir:                opts.IndexesDir,
		WorkReceiptSigner:         opts.WorkReceiptSigner,
		WorkReceiptNodeID:         opts.WorkReceiptNodeID,
		AllowReadOutsideWorkspace: opts.AllowReadOutsideWorkspace,
		AuthorizedRoots:           opts.AuthorizedRoots,
		ShellDisabled:             opts.ShellDisabled,
		ShellEnabled:              opts.ShellEnabled,
		ShellHasPasscode:          opts.ShellHasPasscode,
		ShellVerifyPasscode:       opts.ShellVerifyPasscode,
		DesktopDisabled:           opts.DesktopDisabled,
		DesktopEnabled:            opts.DesktopEnabled,
		BrowserEnabled:            opts.BrowserEnabled,
		SetupPostureEnabled:       opts.SetupPostureEnabled,
		DesktopPasscodeState:      opts.DesktopPasscodeState,
		ShellPasscodeState:        opts.ShellPasscodeState,
		PasscodeThrottle:          opts.PasscodeThrottle,
		FilesDisabled:             opts.FilesDisabled,
		FilesEnabled:              opts.FilesEnabled,
	})
	if opts.WorkflowExec != nil {
		handlers = append(handlers, workflow.NewHandler(opts.WorkflowExec))
	}
	// Read-only inventory never inherits the shared shell pool or accepts
	// arbitrary paths/commands from a payload. Backend key-bound session-read
	// authorization belongs to the paired #14139 dispatch path.
	inventory := newJobLaneInventory(opts)
	collectInventory := opts.InventoryCollect
	if collectInventory == nil {
		collectInventory = inventory.Collect
	}
	inventoryEnabled := opts.InventoryEnabled
	if inventoryEnabled == nil {
		inventoryEnabled = func() bool { return os.Getenv("CITADEL_LANE_INVENTORY") == "1" }
	}
	handlers = append(handlers, worker.NewLaneInventoryHandler(worker.LaneInventoryConfig{
		OrgID: opts.OrgID, NodeID: opts.NodeID, Collect: collectInventory, Enabled: inventoryEnabled,
	}))
	laneService, laneAvailable := newLaneRuntime(opts)
	handlers = append(handlers, newLaneOperationHandler(opts, laneService, laneAvailable))
	handlers = append(handlers, newSessionTranscriptReadHandler(opts, laneService, laneAvailable))
	handlers = append(handlers, worker.NewTmuxSessionHandler(worker.TmuxSessionConfig{
		OrgID: opts.OrgID, NodeID: opts.NodeID,
		Gate:     jobs.ShellGate{Enabled: opts.ShellEnabled, State: opts.ShellPasscodeState, Throttle: opts.PasscodeThrottle},
		Sessions: nativeTmuxSessions(),
		LogFn:    opts.LogFn,
	}))
	// llm_inference (issue #590): the aceteam python-backend dispatches
	// job_type="llm_inference" for ALL fabric inference (OpenAI gateway, /fabric
	// model deploys, mesh chat). Registered unconditionally — like the workflow
	// handler it needs no workspace/config — so both `citadel work` and the
	// control-center worker route it to the node-local engine (vllm/sglang/
	// ollama/llamacpp/bonsai). Without it every inference job failed with
	// "unsupported job type \"llm_inference\": node X has no handler for it".
	llmHandler := worker.NewLLMInferenceHandler().WithLocalEngines(status.DiscoverLocalEngines)
	if opts.ReceiptRoutingNodeID != "" {
		routing := servingReceiptNodeID(opts.ReceiptRoutingNodeID)
		llmHandler = llmHandler.WithFabricNodeIDResolver(func() string { return routing })
	}
	// Model hotswap (citadel-cli#632, default ON): unless CITADEL_MODEL_HOTSWAP is
	// explicitly disabled (0/false/no/off) and this node has a config dir, attach a
	// swap manager so an installed-but-not-resident target engine is swapped in on
	// demand. Returns nil (no swapper) only under the break-glass disable, in which
	// case the handler is byte-for-byte the pre-#632 one.
	swapper := newModelSwapManager(opts.ConfigDir, opts.WorkspaceDir, opts.PinnedServices, opts.HandlerLog)
	if swapper != nil {
		llmHandler = llmHandler.WithSwapper(swapper)
	}
	handlers = append(handlers, llmHandler)
	// DOCUMENT_PARSE (citadel-cli#2298): parse a page with an installed
	// document_parse engine (unlimited-ocr, granite-docling). Registered
	// unconditionally; it advertises itself only while a parser is installed
	// (CanHandle). It shares llm_inference's SwapManager so a parser swap and a
	// chat swap are one single-flight on the node, and reads the node default
	// from the machine-convergent node config dir.
	docParse := worker.NewDocumentParseHandler(worker.DocumentParseConfig{
		ConfigDir: opts.ConfigDir,
		NodeDir:   network.GetNodeConfigDir,
		Log:       opts.HandlerLog,
	})
	if swapper != nil {
		docParse = docParse.WithSwapper(swapper)
	}
	handlers = append(handlers, docParse)
	// document_rasterize (issue #675): render selected PDF pages to images so a
	// scanned document can reach an OCR model, which only accepts raster images.
	// Registered unconditionally alongside llm_inference: it needs no workspace
	// or config, and the caller renders and then OCRs on the SAME node, so a
	// control-center-only node must answer both or the pair splits.
	handlers = append(handlers, worker.NewDocumentRasterizeHandler(worker.DocumentRasterizeConfig{
		Log: opts.HandlerLog,
	}))
	// SHOW_PAIRING_CODE / CLEAR_PAIRING_CODE (issue #659 P0): render a
	// platform-pushed node:exec pairing code on this node's active text
	// console. Registered unconditionally alongside llm_inference/
	// document_rasterize -- it needs no workspace or config, and delegates
	// all state/rendering to the pairingdisplay.Get() process-wide singleton
	// (configured with the machine-convergent state dir by runWork/
	// runTUIWorker; see docs/design-pairing-display.md §12). Ops.Log NEVER
	// receives the code -- see internal/worker/pairing_display.go's package
	// doc for the invariant this call site must preserve.
	handlers = append(handlers, worker.NewPairingDisplayHandler(worker.PairingDisplayConfig{
		Ops: pairingdisplay.Get(),
		Log: opts.HandlerLog,
	}))
	if handler := nodeSessionSearchHandler(opts); handler != nil {
		handlers = append(handlers, handler)
	}
	return handlers, swapper
}

// nodeSessionSearchHandler is registered only on a Redis-backed worker with a
// concrete per-node stream. The handler verifies the actual stream, the opt-in
// remote_search switch, the live shell permission and node passcode (with the
// shared throttle), and that both payload identities match the owner pin saved
// in this node's config.yaml before invoking either local callback.
func nodeSessionSearchHandler(opts nodeJobHandlerOpts) worker.JobHandler {
	if opts.OrgID == "" || opts.NodeID == "" || opts.PermissionsDir == "" {
		return nil
	}
	if _, ok := opts.Source.(*worker.RedisSource); !ok {
		return nil
	}
	return worker.NewSessionSearchHandler(worker.SessionSearchConfig{
		OrgID: opts.OrgID, NodeID: opts.NodeID,
		Gate: jobs.ShellGate{Enabled: opts.ShellEnabled, State: opts.ShellPasscodeState, Throttle: opts.PasscodeThrottle},
		PinnedOwnerUserID: func(context.Context) (string, error) {
			return loadSessionSearchOwnerPin(opts.PermissionsDir, opts.OrgID)
		},
		Enabled: func() bool {
			snapshot, err := declaredsession.LoadConfig(opts.PermissionsDir)
			return err == nil && snapshot.RemoteSearchEnabled()
		},
		Search: func(ctx context.Context, request sessionsearch.Options) (sessionsearch.Report, error) {
			// Native search is scoped to the worker's Unix user. A root worker
			// cannot establish that root's home belongs to the account owner.
			if os.Geteuid() == 0 {
				return sessionsearch.Report{}, worker.ErrSessionSearchRootWorker
			}
			contentCtx, stop := context.WithTimeout(ctx, 8*time.Second)
			defer stop()
			report, err := sessionsearch.Native(contentCtx, request, nil)
			if err != nil || len(report.Hits) == 0 {
				return report, err
			}
			if contentCtx.Err() != nil {
				report.Unavailable = append(report.Unavailable, "location")
				return report, nil
			}
			placementCtx, stopPlacement := context.WithTimeout(contentCtx, 4*time.Second)
			placement, placementErr := collectNativeSessionPlacement(placementCtx, opts.PermissionsDir)
			stopPlacement()
			applySessionSearchPlacement(&report, placement, placementErr)
			return report, nil
		},
		Audit: opts.HandlerLog,
	})
}

// applySessionSearchPlacement locates hits in the observed panes and marks the
// location coverage incomplete when the placement read failed, was truncated or
// could not read a source that ties a pane to its session.
func applySessionSearchPlacement(report *sessionsearch.Report, placement laneinventory.Report, placementErr error) {
	if placementErr != nil {
		report.Unavailable = append(report.Unavailable, "location")
		return
	}
	sessionsearch.Locate(report, placement.Panes)
	locationIncomplete := placement.Truncated
	for _, source := range placement.Unavailable {
		switch source {
		case "processes", "pane_process", "argv", "thread_fds", "terminal_scope":
			locationIncomplete = true
		}
	}
	if locationIncomplete {
		report.Unavailable = append(report.Unavailable, "location")
	}
}

// sessionSearchPinMaxBytes bounds the config.yaml read for the owner pin.
const sessionSearchPinMaxBytes = 1 << 20

// loadSessionSearchOwnerPin reads the owner pin from the node's config.yaml.
// The file is trusted only when it is a regular file (not a symlink) that
// sessionSearchPinFileTrusted accepts: on POSIX, owned by this user or root
// and not writable by group or others. Anything else is an error, which the
// handler reports as owner_pin_missing.
func loadSessionSearchOwnerPin(nodeDir, orgID string) (string, error) {
	path := filepath.Join(nodeDir, "config.yaml")
	linfo, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !linfo.Mode().IsRegular() || !sessionSearchPinFileTrusted(linfo) {
		return "", errors.New("untrusted device configuration for session search")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(linfo, info) || !sessionSearchPinFileTrusted(info) {
		return "", errors.New("untrusted device configuration for session search")
	}
	raw, err := io.ReadAll(io.LimitReader(file, sessionSearchPinMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > sessionSearchPinMaxBytes {
		return "", errors.New("device configuration too large for session search")
	}
	var dc DeviceConfig
	if err := yaml.Unmarshal(raw, &dc); err != nil || dc.OrgID != orgID {
		return "", errors.New("invalid device configuration for session search")
	}
	return sessionSearchPinnedOwner(&dc), nil
}

// registerPrivilegedNodeJobHandlers registers the node-targeted privileged handlers
// (AGENT_UPDATE and WHATSAPP_PROVISION) onto an already-constructed runner. These
// are the handlers whose absence caused the competing-consumer incident: they were
// registered only in `citadel work`, so when the control center ran its own worker
// beside the real one and grabbed a WHATSAPP_PROVISION/AGENT_UPDATE job off the
// shared per-node stream, it failed the job with "no handler" even though the real
// worker's binary could handle it.
//
// They are registered after the runner exists so AGENT_UPDATE can borrow the
// runner's Drain/ActiveJobs to drain in-flight work before a self-restart.
func registerPrivilegedNodeJobHandlers(runner *worker.Runner, opts nodeJobHandlerOpts) {
	runner.RegisterHandler(nodeWorkerControlHandler(opts))

	// Both direct Redis and API-proxy workers use the platform's canonical
	// fine-tune hash and cancel key. API mode requires the scoped companion
	// endpoint; it never falls back to the generic KV route.
	var control worker.FineTuneControl
	switch src := opts.Source.(type) {
	case *worker.RedisSource:
		control = worker.NewRedisFineTuneControl(src, opts.OrgID, runner.NodeID())
	case *worker.APISource:
		control = worker.NewAPIFineTuneControl(src)
	}
	if control != nil && runtime.GOOS == "linux" && opts.ConfigDir != "" && opts.WorkspaceDir != "" {
		service := jobs.NewServiceHandlerWithWorkspace(opts.ConfigDir, opts.WorkspaceDir)
		runner.RegisterHandler(worker.NewFineTuneHandler(worker.FineTuneConfig{
			NodeID: runner.NodeID(), WorkspaceDir: opts.WorkspaceDir,
			OutputRoot:  filepath.Join(opts.ConfigDir, "finetune", "adapters"),
			SafetyDir:   finetunesafety.Dir(opts.ConfigDir),
			CacheDir:    fineTuneModelCacheDir(),
			DatasetDir:  filepath.Join(opts.ConfigDir, "finetune", "datasets"),
			Image:       "citadel-finetune:local",
			Control:     control,
			Reservation: &fineTuneServiceReservation{service: service},
		}))
	}
	// AGENT_UPDATE (aceteam#4427): remote agent update + restart for this node.
	runner.RegisterHandler(worker.NewAgentUpdateHandler(worker.AgentUpdateConfig{
		Version:    Version,
		Drain:      func() { runner.Drain() },
		ActiveJobs: runner.ActiveJobs,
		IsService:  agentUpdateIsService,
		Log:        opts.HandlerLog,
	}))

	// WHATSAPP_PROVISION (aceteam#4454): remote-provision the Baileys bridge on the
	// user's own node. Reuses the same `citadel whatsapp up` orchestration wired with
	// this node's real docker/git/mesh edges.
	runner.RegisterHandler(worker.NewWhatsAppProvisionHandler(worker.WhatsAppProvisionConfig{
		Provision: func(ctx context.Context, req whatsapp.ProvisionRequest) (*whatsapp.ProvisionResult, error) {
			return whatsapp.Provision(ctx, req, whatsappProvisionDeps(defaultWhatsAppSource, ""))
		},
		// Admin-key rotation (citadel#624 part 3): the platform-triggerable half of
		// the `citadel whatsapp rotate-key` CLI, honored when the payload sets
		// rotate_admin_key: true. Same rotation primitive, wired with this node's
		// real docker/network edges via the shared whatsappRotateDeps.
		Rotate: func(ctx context.Context) (*whatsapp.RotateResult, error) {
			return whatsapp.RotateAdminKey(ctx, whatsappRotateDeps(opts.HandlerLog))
		},
		Log: opts.HandlerLog,
	}))

	// INTEGRATION_REAUTH_ARTIFACT (integration-hosts H6b): return a declared
	// bridge's pending reauth artifact (the pairing QR image) from memory.
	runner.RegisterHandler(worker.NewIntegrationReauthHandler(worker.IntegrationReauthConfig{
		Fetch: fetchIntegrationReauth,
		Log:   opts.HandlerLog,
	}))

	// MODULE_SET (aceteam#5280, interim): imperatively apply a single module's
	// desired state (running/stopped/absent) on this node, reusing the tested
	// reconcile engine scoped to one module and the live catalog/compose/lockfile
	// adapter. Converges into the durable pull-based desired-state loop (#4273).
	runner.RegisterHandler(worker.NewModuleSetHandler(worker.ModuleSetConfig{
		Ops: newLiveModuleOps(opts.HandlerLog),
		Log: opts.HandlerLog,
		External: &worker.ExternalModuleConfig{
			NodeID:             runner.NodeID(),
			OrgID:              opts.OrgID,
			Dir:                network.GetNodeConfigDir(),
			Ops:                newLiveModuleOps(opts.HandlerLog),
			ManagedVLLMRunning: status.ManagedVLLMContainerRunning,
			BeginDrain:         runner.BeginDrain,
			ActiveJobs:         runner.ActiveJobs,
			Log:                opts.HandlerLog,
		},
	}))

	// EXPOSE_SET (issue #598): expose a local node service on the gateway with
	// private/org/link visibility and return the managed mesh URL. The live ops
	// adapter programs the in-process gateway; the node half of the `expose` MCP
	// verb's contract.
	runner.RegisterHandler(worker.NewExposeSetHandler(worker.ExposeSetConfig{
		Ops: liveExposeOps{},
		Log: opts.HandlerLog,
	}))

	// EXPOSE_LIST + UNEXPOSE (issue #944): remote inventory read-back and remote
	// teardown, the two custody gaps EXPOSE_SET alone left open. Same live ops
	// adapter as EXPOSE_SET (one funnel, one mutex — see cmd/expose_ops.go).
	runner.RegisterHandler(worker.NewExposeListHandler(worker.ExposeListConfig{
		Ops: liveExposeOps{},
		Log: opts.HandlerLog,
	}))
	runner.RegisterHandler(worker.NewUnexposeHandler(worker.UnexposeConfig{
		Ops: liveExposeOps{},
		Log: opts.HandlerLog,
	}))

	// VOICE_MANAGE (issue #1248): enroll / list / delete consented voices on the
	// local voice-clone module, proxied to its loopback /v1/voices API. Same
	// privilege posture as EXPOSE_SET/APP_* (per-node stream only, fail closed).
	// Registered unconditionally (like RESOURCE_SNAPSHOT); when the module is not
	// installed the handler relays a clear transport failure, not a crash.
	runner.RegisterHandler(worker.NewVoiceManageHandler(worker.VoiceManageConfig{
		WorkspaceDir: opts.WorkspaceDir,
		Log:          opts.HandlerLog,
	}))

	// APP_* (CRAM slice A1, aceteam#9672): the hosted-app pod-per-app runner.
	// Same privilege posture as EXPOSE_SET (per-node stream only, fail closed).
	// The live ops drive the container runtime seam, the shared expose funnel,
	// and AEP receipt signing.
	appOps, templateOps := newReceiptSigningOps(opts, runner.NodeID())
	runner.RegisterHandler(worker.NewAppHandler(worker.AppHandlerConfig{
		Ops: appOps,
		Log: opts.HandlerLog,
	}))

	// RUN_JOB_TEMPLATE (aceteam#10288): run an approved, content-hash-pinned
	// platform job template. Same privilege posture as APP_* (per-node stream
	// only, fail closed). The live ops dispatch to a compiled-in builtin, write
	// outputs under the node workspace, and sign the AEP receipt.
	runner.RegisterHandler(worker.NewRunJobTemplateHandler(worker.RunJobTemplateHandlerConfig{
		Ops:    templateOps,
		NodeID: runner.NodeID(),
		Log:    opts.HandlerLog,
	}))

	// INSTANCE_* is a mutating hypervisor capability: only register it when the
	// required Proxmox configuration is enabled. A node without that config must
	// not advertise work it will refuse.
	if opts.InstanceEnabled {
		runner.RegisterHandler(worker.NewInstanceHandler(worker.InstanceHandlerConfig{
			Provider: newInstanceProviderFactory(opts.ConfigDir, opts.HandlerLog),
			NodeID:   runner.NodeID(),
			Log:      opts.HandlerLog,
		}))
	}
}

type fineTuneServiceReservation struct{ service *jobs.ServiceHandler }

// fineTuneModelCacheDir is the same Hugging Face cache mounted by model
// services and populated by MODEL_CACHE_PULL. A private config-dir cache would
// make an offline trainer unable to see models Citadel already reports cached.
// newReceiptSigningOps builds the APP_* and RUN_JOB_TEMPLATE live ops. Both
// receipts sign the serving node id (the same value this worker publishes
// through SetNodeMeta/heartbeat/usage records), not the fabric node id or the
// key fingerprint (citadel-cli#1645). An empty routing id leaves both seams nil,
// so aep.ResolveNodeID falls back to the key fingerprint for a worker with no
// resolved serving identity.
func newReceiptSigningOps(opts nodeJobHandlerOpts, runnerNodeID string) (liveAppOps, liveTemplateRunOps) {
	appOps := liveAppOps{}
	templateOps := liveTemplateRunOps{workspaceDir: opts.WorkspaceDir, nodeID: runnerNodeID}
	if opts.ReceiptRoutingNodeID != "" {
		servingNodeID := servingReceiptNodeID(opts.ReceiptRoutingNodeID)
		appOps.receiptNodeID = func() string { return servingNodeID }
		templateOps.receiptNodeID = func() string { return servingNodeID }
	}
	return appOps, templateOps
}

func fineTuneModelCacheDir() string {
	return filepath.Join(cacheindex.DefaultCacheRoot(), services.HFHubCacheDirName)
}

func (r *fineTuneServiceReservation) Reserve(ctx context.Context, jobID string) ([]string, error) {
	var res *jobs.Reservation
	err := finetunesafety.WithExclusive(finetunesafety.Dir(r.service.ConfigDir), func() error {
		if err := finetunesafety.RequireOwned(r.service.ConfigDir, jobID); err != nil {
			return err
		}
		var reserveErr error
		res, reserveErr = r.service.ReserveNamed(jobs.JobContext{Ctx: ctx}, jobID, []string{finetunesafety.OCRService, finetunesafety.OllamaService})
		return reserveErr
	})
	if res == nil {
		return nil, err
	}
	return res.Evicted, err
}

func (r *fineTuneServiceReservation) Release(ctx context.Context, jobID string) error {
	_, err := r.service.ReleaseAfterVerifiedFineTuneTermination(jobs.JobContext{Ctx: ctx}, jobID)
	return err
}

// nodeJobOrgID mirrors the per-node queue builder's device-first org choice.
func nodeJobOrgID() string {
	if device := getDeviceConfigFromFile(); device != nil && device.OrgID != "" {
		return device.OrgID
	}
	if manifest, _, err := findAndReadManifest(); err == nil {
		return manifest.Node.OrgID
	}
	return ""
}

// newLaneRuntime builds the tmux service and the cached availability probe that
// LANE_OPERATION and SESSION_TRANSCRIPT_READ share, so both fence on the same
// attested process identity. The tmux probe runs at most once per process, on
// first advertisement.
func newLaneRuntime(opts nodeJobHandlerOpts) (*laneop.Service, func() bool) {
	run := opts.LaneExec
	if run == nil {
		run = nativeLaneExec()
	}
	// Every lane operation checks the attested process identity, which only
	// the Linux rechecker can read, so other platforms never advertise it.
	available := sync.OnceValue(func() bool {
		return laneop.AttestedPlatform && laneop.Available(context.Background(), run)
	})
	service := &laneop.Service{Exec: run, Settle: laneop.DefaultSettle, Audit: opts.HandlerLog,
		HarnessInTree: laneop.NewHarnessVerifier(), HarnessKind: laneop.NewHarnessKindResolver(opts.PermissionsDir), BoundProcess: laneop.NewBoundProcessRechecker(run),
		IncumbentDead: laneop.NewIncumbentDead()}
	if ledger := laneop.NewLedger(opts.PermissionsDir); ledger != nil {
		service.Ledger = ledger
	}
	return service, available
}

// newLaneOperationHandler wires LANE_OPERATION (#1659) to the same live shell
// gate and shared passcode throttle as SHELL_COMMAND, and to the offer ledger
// in the machine-level node configuration directory.
func newLaneOperationHandler(opts nodeJobHandlerOpts, service *laneop.Service, available func() bool) *worker.LaneOperationHandler {
	return worker.NewLaneOperationHandler(worker.LaneOperationConfig{
		OrgID: opts.OrgID, NodeID: opts.NodeID,
		Tickets:   opts.BindTickets,
		Gate:      jobs.ShellGate{Enabled: opts.ShellEnabled, State: opts.ShellPasscodeState, Throttle: opts.PasscodeThrottle},
		Service:   service,
		Available: available,
	})
}

// newSessionTranscriptReadHandler wires SESSION_TRANSCRIPT_READ to the same
// live shell gate, passcode throttle and binding fence as LANE_OPERATION
// capture. The harness and session id come from the node's own observation of
// the bound pane, never from the payload.
func newSessionTranscriptReadHandler(opts nodeJobHandlerOpts, service *laneop.Service, available func() bool) *worker.SessionTranscriptReadHandler {
	open := opts.TranscriptOpen
	if open == nil {
		open = openNativeTranscript
	}
	resolve := opts.TranscriptResolve
	if resolve == nil {
		resolve = newTranscriptResolver(func(ctx context.Context) (laneinventory.Report, error) {
			return collectNativeSessionPlacement(ctx, opts.PermissionsDir)
		})
	}
	return worker.NewSessionTranscriptReadHandler(worker.SessionTranscriptConfig{
		OrgID: opts.OrgID, NodeID: opts.NodeID,
		Gate:      jobs.ShellGate{Enabled: opts.ShellEnabled, State: opts.ShellPasscodeState, Throttle: opts.PasscodeThrottle},
		Binding:   service,
		Resolve:   resolve,
		Open:      open,
		Available: available,
		Audit:     opts.HandlerLog,
	})
}

func startNodeLaneBindSocket(ctx context.Context, opts nodeJobHandlerOpts) {
	if !laneop.AttestedPlatform || opts.BindTickets == nil || opts.PermissionsDir == "" || opts.LaneExec != nil {
		return
	}
	// A harness the prover pins is recorded, so the lane keeps sending after the
	// harness updates itself.
	prove := laneop.RecordBoundKinds(laneop.NewBindProver(nativeLaneExec()), opts.PermissionsDir)
	// ServeBindTickets refuses a nil logger. Fall back to stderr rather than
	// failing closed with nothing logged (the standard logger can be
	// discarded while the TUI owns the terminal).
	logf := opts.HandlerLog
	if logf == nil {
		logf = func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }
	}
	go func() {
		if err := laneop.ServeBindTickets(ctx, opts.PermissionsDir, opts.BindTickets, prove, logf); err != nil {
			logf("local lane bind socket unavailable: %v", err)
		}
	}()
}

// nativeTmuxSessions performs TMUX_SESSION actions against the node's tmux. It
// is a variable so the cmd package's TestMain can keep every test away from
// the real tmux binary.
var nativeTmuxSessions = func() jobs.JobHandler { return jobs.NewTmuxSessionHandler("") }

// nativeLaneExec resolves tmux once, lazily. It is a variable so the cmd
// package's TestMain can keep every test away from the real tmux binary.
var nativeLaneExec = func() laneop.Exec {
	resolve := sync.OnceValues(tmux.Resolve)
	return func(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
		bin, err := resolve()
		if err != nil {
			return nil, laneop.ErrTmuxUnavailable
		}
		return laneop.NativeExec(bin)(ctx, stdin, args...)
	}
}
