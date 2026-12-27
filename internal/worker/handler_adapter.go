package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/aep"
	"github.com/aceteam-ai/citadel-cli/internal/artifact"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/session"
)

// LegacyHandlerAdapter wraps a jobs.JobHandler to implement worker.JobHandler.
// This allows existing handlers to work with the new worker abstraction.
type LegacyHandlerAdapter struct {
	jobType         string
	handler         jobs.JobHandler
	logFn           func(level, msg string)
	enabled         func() bool
	refusal         func() *jobs.ShellRefusal
	backgroundOwner bool
	// passcodeGate, when set, is evaluated after the permission check and
	// before the handler runs. On such an adapter the payload passcode key is
	// removed, so the handler never sees it.
	passcodeGate func(presented string) error
	jobGate      func(*Job) error
}

// newGatedLegacyHandlerAdapter creates an adapter whose dispatchability follows
// a live permission source. CanHandle drives both runner routing and heartbeat
// capability advertisement; Execute checks again to close the revoke race
// between handler selection and execution.
func newGatedLegacyHandlerAdapter(jobType string, handler jobs.JobHandler, enabled func() bool) *LegacyHandlerAdapter {
	a := NewLegacyHandlerAdapter(jobType, handler)
	a.enabled = enabled
	return a
}

// newToolchainAdapter restricts a probe or build to this node's own stream.
// ENSURE additionally follows the live Shell permission.
func newToolchainAdapter(jobType string, handler jobs.JobHandler, enabled func() bool) *LegacyHandlerAdapter {
	a := newGatedLegacyHandlerAdapter(jobType, handler, enabled)
	a.jobGate = func(job *Job) error {
		if job == nil || !isPerNodeStream(job.SourceQueue) {
			return &jobs.ShellRefusal{Reason: "per_node_stream_required", Message: jobType + " runs only from this node's own per-node stream"}
		}
		return nil
	}
	return a
}

// newDesktopLegacyHandlerAdapter gates a desktop handler on both the live
// desktop permission and the node passcode (jobs.DesktopGate), the way
// SHELL_COMMAND is gated on the shell permission and the passcode.
func newDesktopLegacyHandlerAdapter(jobType string, handler jobs.JobHandler, enabled func() bool, gate jobs.DesktopGate) *LegacyHandlerAdapter {
	a := newGatedLegacyHandlerAdapter(jobType, handler, enabled)
	a.passcodeGate = func(presented string) error {
		if reason := jobs.DesktopGateReason(gate, presented); reason != "" {
			return jobs.DesktopRefusal(reason)
		}
		// Only an authorized job learns whether the screen is reachable. A
		// worker that cannot reach the console desktop (Windows session 0 with
		// no session helper, or nobody signed in) refuses at once with a typed
		// reason instead of letting the capture time out.
		if reason, msg := desktopReachable(); reason != "" {
			return &jobs.ShellRefusal{Reason: reason, Message: msg}
		}
		return nil
	}
	return a
}

// desktopReachable is the console reachability probe desktop jobs run after
// their gates pass. A variable so tests can stand in for a Windows console.
var desktopReachable = session.CheckDesktopReachable

// newBrowserLegacyHandlerAdapter applies the live browser permission and node
// passcode to dispatched browser jobs. A locally enrolled setup-page posture
// grants only the session job; its public-only egress guard remains mandatory.
func newBrowserLegacyHandlerAdapter(jobType string, handler jobs.JobHandler, opts LegacyHandlerOpts) *LegacyHandlerAdapter {
	setupSession := func() bool {
		return jobType == JobTypeCobrowseSession && opts.SetupPostureEnabled != nil && opts.SetupPostureEnabled()
	}
	a := newGatedLegacyHandlerAdapter(jobType, handler, func() bool { return setupSession() || browserPermissionEnabled(opts) })
	passcode := jobs.ShellGate{State: opts.DesktopPasscodeState, Throttle: opts.PasscodeThrottle}
	a.passcodeGate = func(presented string) error {
		if setupSession() {
			return nil
		}
		if passcode.State == nil {
			return jobs.DesktopRefusal(jobs.ReasonPasscodeUnavailable)
		}
		if reason := jobs.ShellGateReason(passcode, presented); reason != "" {
			return jobs.DesktopRefusal(reason)
		}
		return nil
	}
	return a
}

func browserPermissionEnabled(opts LegacyHandlerOpts) bool {
	if opts.BrowserEnabled != nil {
		return opts.BrowserEnabled()
	}
	// Compatibility for embedders that have not supplied the Browser source.
	return opts.DesktopEnabled != nil && opts.DesktopEnabled()
}

// NewLegacyHandlerAdapter creates an adapter for an existing job handler.
func NewLegacyHandlerAdapter(jobType string, handler jobs.JobHandler) *LegacyHandlerAdapter {
	return &LegacyHandlerAdapter{
		jobType:         jobType,
		handler:         handler,
		backgroundOwner: true,
	}
}

// SetLogFn sets the logging callback for routing job output through TUI.
func (a *LegacyHandlerAdapter) SetLogFn(logFn func(level, msg string)) {
	a.logFn = logFn
}

// CanHandle returns true if this adapter handles the given job type.
func (a *LegacyHandlerAdapter) CanHandle(jobType string) bool {
	return a.jobType == jobType && (a.enabled == nil || a.enabled()) && a.meetingReadiness() == nil
}

// DeclaredCapabilities forwards the wrapped legacy handler's capability
// declaration for this adapter's job type (citadel-cli#1287). It is PERMISSION-
// INDEPENDENT — it does NOT consult a.enabled — because lane/cancel/deadline
// routing never depended on the live gate (the old allowlists were static). The
// wrapped handler is single-purpose, so its jobs.CapabilityDeclarer.Capabilities
// needs no job-type argument; the adapter supplies the ownership by job type.
func (a *LegacyHandlerAdapter) DeclaredCapabilities(jobType string) (jobs.JobCapabilities, bool) {
	if jobType != a.jobType {
		return jobs.JobCapabilities{}, false
	}
	if d, ok := a.handler.(jobs.CapabilityDeclarer); ok {
		return d.Capabilities(), true
	}
	return jobs.JobCapabilities{}, false
}

func (a *LegacyHandlerAdapter) RunBackground(ctx context.Context) {
	if !a.backgroundOwner {
		return
	}
	if background, ok := a.handler.(interface{ RunBackground(context.Context) }); ok {
		background.RunBackground(ctx)
	}
}

// Execute processes the job using the wrapped legacy handler.
func (a *LegacyHandlerAdapter) Execute(ctx context.Context, job *Job, stream StreamWriter) (*JobResult, error) {
	start := time.Now()
	if a.jobGate != nil {
		if err := a.jobGate(job); err != nil {
			return &JobResult{Status: JobStatusFailure, Error: err, Duration: time.Since(start)}, err
		}
	}
	job.sealMedia()
	if a.enabled != nil && !a.enabled() {
		err := legacyPermissionRefusal(a.jobType)
		if a.refusal != nil {
			if specific := a.refusal(); specific != nil {
				err = specific
			}
		}
		return &JobResult{Status: JobStatusFailure, Error: err, Duration: time.Since(start)}, err
	}
	payload, projectionErr := job.executionPayload()
	if projectionErr != nil {
		return &JobResult{Status: JobStatusFailure, Error: projectionErr, Duration: time.Since(start)}, projectionErr
	}

	// Convert worker.Job to nexus.Job for the legacy handler
	nexusJob := &nexus.Job{
		SourceQueue: job.SourceQueue,
		ID:          job.ID,
		Type:        job.Type,
	}

	// Convert payload map[string]any to map[string]string for nexus.Job.
	// Redis payloads arrive via json.Unmarshal, so numbers are float64 and
	// booleans are bool. Coerce all values to strings so handlers can parse
	// them with strconv.
	//
	// Scalars keep their fmt.Sprint form (so existing handlers' strconv/bool
	// parsing is unchanged). NESTED values (a JSON object or array -- e.g. the
	// SERVICE_START "env" map, citadel-cli#462) are json-encoded instead of
	// fmt.Sprint'd: fmt.Sprint on a map yields the unparseable Go form
	// "map[K:v]", which loses the structure. This is a shared chokepoint for
	// every legacy handler, so the change is deliberately limited to maps/slices.
	if payload != nil {
		nexusJob.Payload = make(map[string]string)
		for k, v := range payload {
			// FILE_FETCH's bounded integer may arrive as a JSON number. Preserve
			// its decimal form instead of fmt.Sprint's scientific notation for
			// large float64s. The handler rejects fractions, non-finite values
			// and out-of-range integers. Other job payload semantics are unchanged.
			if ((a.jobType == JobTypeFileFetch || a.jobType == JobTypeObjectPull) && (k == "max_bytes" || k == "expected_size")) ||
				(a.jobType == JobTypeFileWriteChunk && (k == "offset" || k == "total_size")) {
				if number, ok := v.(float64); ok {
					nexusJob.Payload[k] = strconv.FormatFloat(number, 'f', -1, 64)
					continue
				}
			}
			// A JSON number node id, chooser id or console position must stay
			// decimal ("1000000", not "1e+06"); the actions parse them with strconv.
			if a.jobType == JobTypeCobrowseSession && (k == "backend_node_id" || k == "chooser_id" || k == "since_seq" || k == "limit") {
				if number, ok := v.(float64); ok {
					nexusJob.Payload[k] = strconv.FormatFloat(number, 'f', -1, 64)
					continue
				}
			}
			switch val := v.(type) {
			case string:
				nexusJob.Payload[k] = val
			case nil:
				// skip nil values
			case map[string]any, []any:
				if encoded, err := json.Marshal(val); err == nil {
					nexusJob.Payload[k] = string(encoded)
				} else {
					nexusJob.Payload[k] = fmt.Sprint(val)
				}
			default:
				nexusJob.Payload[k] = fmt.Sprint(val)
			}
		}
	}
	if a.passcodeGate != nil {
		presented := ""
		if nexusJob.Payload != nil {
			presented = nexusJob.Payload[jobs.ShellPasscodePayloadKey]
			// The passcode authorizes this job and is never handler input.
			delete(nexusJob.Payload, jobs.ShellPasscodePayloadKey)
		}
		if err := a.passcodeGate(presented); err != nil {
			if a.logFn != nil {
				a.logFn("warn", fmt.Sprintf("Refusing %s job %s: %v", job.Type, job.ID, err))
			}
			return &JobResult{Status: JobStatusFailure, Error: err, Duration: time.Since(start)}, err
		}
	}

	// Wire throttled progress to the job's stream (aceteam#10876 C1). The throttle
	// state is per-Execute (local to this call); most handlers never emit, so this
	// is inert unless the handler calls ctx.EmitProgress (FILE_INDEX today). A
	// dropped progress publish never fails the job.
	var progress func(jobs.ProgressEvent)
	if stream != nil && job.media == nil {
		progress = jobs.NewThrottledProgress(func(m map[string]any) {
			if err := stream.WriteProgress(m); err != nil && a.logFn != nil {
				a.logFn("debug", fmt.Sprintf("progress publish for job %s failed: %v", job.ID, err))
			}
		}, nil)
	}

	// Execute the legacy handler with log callback. Thread the worker context so
	// handlers that shell out (e.g. SHELL_COMMAND) honor a per-job deadline or
	// cancellation and actually terminate their child process (aceteam#6000).
	// CancelRequested carries the cooperative (graceful) cancel predicate the
	// runner's mid-job watch sets on ctx for cooperative-cancel job types; nil for
	// every other job (aceteam#10876 C1).
	logFn := a.logFn
	if job.media != nil {
		logFn = func(level, message string) {
			safe := jobprivacy.Text(job.Type, job.diagnosticPayload(), message)
			switch level {
			case "trace", "debug", "info", "warn", "warning", "error":
			default:
				level = "info"
			}
			if a.logFn != nil {
				a.logFn(level, safe)
			} else {
				fmt.Println(safe)
			}
		}
	}
	jobCtx := jobs.JobContext{
		LogFn:           logFn,
		Ctx:             ctx,
		Progress:        progress,
		CancelRequested: jobs.CancelRequestedFrom(ctx),
	}
	output, err := a.handler.Execute(jobCtx, nexusJob)

	duration := time.Since(start)

	if err != nil {
		err = jobprivacy.Error(job.Type, job.diagnosticPayload(), err)
		failureOutput := map[string]any{"error": err.Error(), "output": string(output)}
		if job.media != nil {
			failureOutput = map[string]any{"error": err.Error()}
		}
		return &JobResult{
			Status:   JobStatusFailure,
			Error:    err,
			Duration: duration,
			Output:   failureOutput,
		}, err
	}

	return &JobResult{
		Status:   JobStatusSuccess,
		Duration: duration,
		Output: map[string]any{
			"output": string(output),
		},
	}, nil
}

// Ensure LegacyHandlerAdapter implements JobHandler
var _ JobHandler = (*LegacyHandlerAdapter)(nil)

// LegacyHandlerOpts configures optional behaviour for CreateLegacyHandlers.
type LegacyHandlerOpts struct {
	// ServiceOrgID and ServiceNodeID identify the node's service control stream.
	ServiceOrgID  string
	ServiceNodeID string
	// CobrowseRecoveryNodeID and CobrowseRecoveryOrgID bind recovery jobs to
	// this configured control node's exact per-node stream.
	CobrowseRecoveryNodeID string
	CobrowseRecoveryOrgID  string
	// LogFn routes job log output through a callback instead of stdout.
	LogFn func(level, msg string)
	// WorkspaceDir is the sandbox root for file-operation handlers.
	// If empty, file-operation handlers are not registered.
	WorkspaceDir string
	// ConfigDir is the path to the citadel.yaml manifest directory.
	// If empty, service-management handlers are not registered.
	ConfigDir string
	// PermissionsDir is the machine-convergent node directory containing
	// permissions.yaml. Production callers must resolve it independently of
	// ConfigDir, which follows the invoking user's manifest search path.
	PermissionsDir string
	// IndexesDir is the machine-convergent base dir for per-org namespaced index
	// DBs (aceteam#10876 C2), typically <node_config_dir>/indexes. Resolved in the
	// cmd layer via jobs.IndexesDirFor(network.GetNodeConfigDir()) and threaded to
	// the FILE_INDEX / FILE_SEMANTIC_SEARCH handlers. Empty disables payload
	// `index` namespaces (they fail closed); the default (no `index`) path works
	// regardless.
	IndexesDir string
	// WorkReceiptSigner signs the dispatched-work receipts for FILE_INDEX and
	// embedding (aceteam#10876 C7). Injected explicitly (NOT resolved inside this
	// package) so a test never signs with the dev node's real convergent identity:
	// cmd/work.go passes nodeidentity.Convergent(network.GetNodeConfigDir()). When
	// non-nil, those handlers run as fail-closed DISPATCHED work — a job that
	// cannot sign fails with ErrReceiptSigningUnavailable. nil leaves them unsigned
	// (the legacy/diagnostic path; the fail-closed contract is the worker path).
	WorkReceiptSigner aep.Signer
	// WorkReceiptNodeID is the preferred receipt node_id (the fabric node id);
	// empty falls back to the signer's own public-key fingerprint.
	WorkReceiptNodeID string
	// AllowReadOutsideWorkspace, when true, lets read-only file handlers
	// (FILE_READ, FILE_READ_BYTES, FILE_LIST, FILE_SEARCH) access paths
	// outside the workspace sandbox. Write handlers are unaffected.
	AllowReadOutsideWorkspace bool
	// AuthorizedRoots resolves the operator-bound authorized roots a dispatched
	// read job may access in addition to the workspace (aceteam#10876 C6,
	// citadel-cli#1273). It is threaded onto every read handler
	// (FILE_READ/READ_BYTES/READ_RANGE/LIST/SEARCH/INDEX). A func (not a snapshot)
	// so a root bound via `citadel search roots add` is honored on the next
	// dispatch without a worker restart; resolved in the cmd layer over the
	// machine-convergent roots config (network.GetNodeConfigDir()). nil or an
	// empty result means workspace-only — the behavior before authorized roots.
	AuthorizedRoots func() []string
	// ShellDisabled, when true, skips the SHELL_COMMAND handler because every
	// command would be refused. Wired from the persisted `shell` permission.
	ShellDisabled bool
	// ShellEnabled is the live shell-permission source. When non-nil it
	// supersedes ShellDisabled at execution time, allowing permission changes
	// to apply without rebuilding the worker handler set.
	ShellEnabled func() bool
	// ShellHasPasscode reports whether a node passcode is configured, letting the
	// handler distinguish "no passcode set" (passcode_not_set) from "wrong passcode
	// presented" (passcode_invalid). Wired from config.LoadPermissions(...).HasPasscode.
	// REQUIRED whenever ShellDisabled is false: a nil signal makes the handler treat
	// the node as having no passcode and refuse every command (fail closed). See
	// jobs.ShellCommandHandler.HasPasscode.
	ShellHasPasscode func() bool
	// ShellVerifyPasscode gates an ENABLED SHELL_COMMAND handler on the per-node
	// passcode (aceteam#6524), mirroring the console/desktop/files gate. Wired from
	// config.LoadPermissions(...).VerifyPasscode so an enabled shell still refuses
	// a command that does not present the correct node passcode. REQUIRED whenever
	// ShellDisabled is false: a nil verifier makes the handler fail closed (refuse
	// every command). See jobs.ShellCommandHandler.VerifyPasscode.
	ShellVerifyPasscode func(pin string) bool
	// DesktopDisabled, when true, SKIPS registration of the screen/VNC/desktop
	// job handlers (FILE_SCREENSHOT, VNC_SCREENSHOT, VNC_TYPE, VNC_KEYS,
	// VNC_ACTIONS). A fresh node has `desktop` default-DENY (aceteam#6524), so it
	// does not serve these — a dispatched desktop job is refused ("unsupported
	// job type") until the operator opts in. Wired from the persisted `desktop`
	// node permission.
	DesktopDisabled bool
	// DesktopEnabled is the live desktop-permission source. When non-nil,
	// desktop handlers stay registered behind a per-dispatch fail-closed gate so
	// APPLY_DEVICE_CONFIG changes take effect without restarting the worker.
	DesktopEnabled func() bool
	// BrowserEnabled reads the isolated-browser grant, including its deadline.
	// Nil retains the legacy Desktop source for existing embedders.
	BrowserEnabled func() bool
	// DesktopPasscodeState reads the node's passcode state once per desktop job
	// (jobs.DesktopGate.Load). It must return an error, never Set=false, when the
	// state cannot be read. Required whenever desktop handlers are registered:
	// nil refuses every desktop job.
	DesktopPasscodeState func() (jobs.PasscodeState, error)
	// SetupPostureEnabled reports a locally enrolled, public-only browser posture.
	// It permits COBROWSE_SESSION without Desktop, but never the legacy browser.
	SetupPostureEnabled func() bool
	// ShellPasscodeState, when set, replaces ShellHasPasscode and
	// ShellVerifyPasscode for SHELL_COMMAND with one strict read of the node's
	// passcode state (jobs.ShellGate.State).
	ShellPasscodeState func() (jobs.PasscodeState, error)
	// PasscodeThrottle is the node's shared wrong-passcode throttle, applied to
	// SHELL_COMMAND and the desktop handlers (and, through the workflow
	// executor's ShellGate, to the WORKFLOW_RUN Shell gate). Nil never throttles.
	PasscodeThrottle *jobs.PasscodeThrottle
	// FilesDisabled, when true, SKIPS registration of the file browse/host job
	// handlers (FILE_READ/READ_BYTES/WRITE/EDIT/LIST/SEARCH/INDEX/
	// SEMANTIC_SEARCH). FILE_WRITE_BYTES stays registered in a refusing state
	// so uploads report the missing permission. A fresh node has Files disabled.
	// Note this gates ONLY the file-browser surface: TRANSCRIBE_AUDIO and
	// MEETING_JOIN share the workspace but belong to the default-ON meeting
	// capability and are NOT gated here. Wired from the persisted `files`
	// node permission.
	FilesDisabled bool
	// FilesEnabled is the live files-permission source. When non-nil, file
	// handlers stay registered behind a per-dispatch fail-closed gate so both
	// capability advertisement and execution track permission revocation.
	FilesEnabled func() bool
	// FileFetchOrigin overrides the trusted coordinator origin resolver. Nil
	// reloads the existing converged device configuration on each dispatch.
	// It must never come from job payloads.
	FileFetchOrigin func() string
	// MeetingEnabled is the live meeting-permission source. When nil the
	// persisted meeting configuration is loaded for each dispatch. Tests may
	// inject it to prove that disabling new joins does not disable exact-attempt
	// teardown recovery.
	MeetingEnabled func() bool
	// GOOS overrides the host OS for handler-registration tests. Empty uses the
	// running binary's OS.
	GOOS string
	// MeetingProfileDir overrides the persistent, signed-in bot Chrome profile
	// directory used by MEETING_JOIN (issue #5122). If empty, the handler falls
	// back to platform.EnvMeetingProfileDir, then platform's ConfigDir()-rooted
	// default — see jobs.MeetingJoinHandler.ProfileDir and
	// docs/meeting-bot-profile-seeding.md.
	MeetingProfileDir string
}

// CreateLegacyHandlers creates JobHandler adapters for all existing Nexus job handlers.
// If logFn is provided, job output will be routed through it instead of stdout.
func CreateLegacyHandlers(logFn ...func(level, msg string)) []JobHandler {
	var fn func(level, msg string)
	if len(logFn) > 0 {
		fn = logFn[0]
	}
	return CreateLegacyHandlersWithOpts(LegacyHandlerOpts{LogFn: fn})
}

// CreateLegacyHandlersWithOpts is like CreateLegacyHandlers but accepts a
// structured options value for richer configuration (e.g. workspace directory
// for file-operation handlers).
func CreateLegacyHandlersWithOpts(opts LegacyHandlerOpts) []JobHandler {
	shellHandler := jobs.NewShellCommandHandler(opts.WorkspaceDir)
	shellHandler.Disabled = opts.ShellDisabled
	shellHandler.Enabled = opts.ShellEnabled
	shellHandler.HasPasscode = opts.ShellHasPasscode
	shellHandler.VerifyPasscode = opts.ShellVerifyPasscode
	shellHandler.State = opts.ShellPasscodeState
	shellHandler.Throttle = opts.PasscodeThrottle
	configHandler := jobs.NewConfigHandler(opts.ConfigDir)
	configHandler.PermissionsDir = opts.PermissionsDir
	configHandler.WorkspaceDir = opts.WorkspaceDir
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	meetingEnabled := opts.MeetingEnabled
	if meetingEnabled == nil {
		meetingEnabled = func() bool {
			return config.LoadMeeting(platform.ConfigDir()).MeetingEnabled
		}
	}

	// Embedding handler as fail-closed dispatched work when a signer is wired
	// (aceteam#10876 C7). Without a signer (legacy/diagnostic paths) it stays
	// unsigned, exactly as before.
	embeddingHandler := &jobs.EmbeddingHandler{}
	if opts.WorkReceiptSigner != nil {
		embeddingHandler.Signer = opts.WorkReceiptSigner
		embeddingHandler.NodeID = opts.WorkReceiptNodeID
		embeddingHandler.Dispatched = true
		embeddingHandler.Origin = jobs.OriginDispatched
	}

	handlers := []*LegacyHandlerAdapter{
		NewLegacyHandlerAdapter(JobTypeDownloadModel, &jobs.DownloadModelHandler{}),
		NewLegacyHandlerAdapter(JobTypeOllamaPull, &jobs.OllamaPullHandler{}),
		NewLegacyHandlerAdapter(JobTypeLlamaCppInference, &jobs.LlamaCppInferenceHandler{}),
		NewLegacyHandlerAdapter(JobTypeVLLMInference, &jobs.VLLMInferenceHandler{}),
		NewLegacyHandlerAdapter(JobTypeOllamaInference, &jobs.OllamaInferenceHandler{}),
		// Text-embedding jobs route to the local TEI service's OpenAI-compatible
		// /v1/embeddings endpoint (issue #351). Registered unconditionally — like
		// the other inference engines it needs no workspace sandbox; nodes that
		// don't run TEI simply never receive `embedding` jobs (they only land on
		// nodes carrying the task:embedding capability tag).
		NewLegacyHandlerAdapter(JobTypeEmbedding, embeddingHandler),
		// Thread both resolved paths into ConfigHandler: ConfigDir owns the
		// manifest, while PermissionsDir owns the machine-level policy enforced
		// by this worker.
		NewLegacyHandlerAdapter(JobTypeApplyDeviceConfig, configHandler),
		NewLegacyHandlerAdapter(JobTypeExtraction, &jobs.ExtractionHandler{}),
		NewLegacyHandlerAdapter(JobTypeHTTPProxy, &jobs.HTTPProxyHandler{}),
		// WEB_FETCH is the SSRF-guarded successor to HTTP_PROXY (aceteam#5995).
		// HTTP_PROXY stays registered for WeChat provisioning + fleet back-compat;
		// new consumers (youtube egress, web tools) use WEB_FETCH.
		NewLegacyHandlerAdapter(JobTypeWebFetch, &jobs.WebFetchHandler{}),
		NewLegacyHandlerAdapter(JobTypeSandboxSuspend, &jobs.SandboxSuspendHandler{}),
		NewLegacyHandlerAdapter(JobTypeSandboxResume, &jobs.SandboxResumeHandler{}),
		NewLegacyHandlerAdapter(JobTypeModelCachePull, &jobs.ModelCachePullHandler{}),
		NewLegacyHandlerAdapter(JobTypeModelCacheEvict, &jobs.ModelCacheEvictHandler{}),
		NewLegacyHandlerAdapter(JobTypeAndroidBuild, jobs.NewAndroidBuildHandler(opts.WorkspaceDir)),
		NewLegacyHandlerAdapter(JobTypeGomobileBuild, jobs.NewGomobileBuildHandler(opts.WorkspaceDir)),
		newBrowserLegacyHandlerAdapter(JobTypeCobrowse, jobs.NewCobrowseHandler(), opts),
		newBrowserLegacyHandlerAdapter(JobTypeCobrowseSession, cobrowseSessionHandlerFor(opts), opts),
		// Resource snapshot (issue #427): returns the node's full GPU/host
		// resource-consumer picture over the fabric. Registered unconditionally
		// like the inference handlers — it needs no workspace sandbox, and gating
		// it would leave the backend's node-resource pull timing out on nodes
		// without a configured workspace.
		NewLegacyHandlerAdapter(JobTypeResourceSnapshot, &jobs.ResourceSnapshotHandler{}),
		// Declared-session toolchain check (citadel-cli#1701). It reads exactly
		// one payload field ("session") and resolves the manifest from this
		// node's own sessions.yaml. Registered unconditionally: the handler
		// refuses at execute time when the declaration is absent or unsafe, and
		// gating it would leave a controller unable to ask a node what its
		// declared session still needs. TOOLCHAIN_ENSURE is execution-class and
		// is registered below behind the Shell gate.
		newToolchainAdapter(JobTypeToolchainCheck, jobs.NewToolchainCheckHandler(), nil),
		// Node-local speech synthesis (kokoro TTS sidecar, aceteam#6104; the
		// omnivoice backend, citadel-cli#1007). The synthesis counterpart to
		// TRANSCRIBE_AUDIO, but registered UNCONDITIONALLY like the other
		// inference handlers: it takes text inline and returns audio inline
		// (base64), touching no workspace file, so gating it behind WorkspaceDir
		// would needlessly bar workspace-less nodes from TTS. SYNTHESIZE_SPEECH
		// is routed by target_node, NOT by an engine:tts capability tag (stale
		// claim corrected by citadel-cli#1007's design doc §1.4 #4) -- so a node
		// that never started the relevant sidecar simply fails the job's
		// waitForReady/resolveServiceURL step rather than never receiving it.
		NewLegacyHandlerAdapter(JobTypeSynthesizeSpeech, jobs.NewSynthesizeSpeechHandler()),
		// Node-local image/video generation (diffusers sidecar, issue #968/#970).
		// The image/video counterpart to SYNTHESIZE_SPEECH, registered
		// UNCONDITIONALLY for the same reason: prompt in, media out (base64),
		// no workspace file touched. Nodes that don't run the diffusers sidecar
		// simply never receive MEDIA_GENERATE jobs (they only land on nodes
		// carrying the relevant engine tag).
		NewLegacyHandlerAdapter(JobTypeMediaGenerate, jobs.NewMediaGenerateHandler()),
		// Turn delivery to a payload-launched BYOC instance (aceteam#5241).
		// Registered unconditionally: it resolves the target from its own
		// on-disk instance store (~/.citadel/instances/state.json, shared with
		// the service handler) rather than the citadel.yaml manifest, so it
		// needs neither a workspace nor a config dir. On a node that never
		// launched an instance the store lookup misses and the handler fails
		// closed rather than mis-delivering.
		NewLegacyHandlerAdapter(JobTypeInstanceMessage, jobs.NewInstanceMessageHandler()),
	}
	// /bin/sh is not a native Windows execution surface. On other platforms the
	// live gate keeps routing and advertised capabilities synchronized with
	// APPLY_DEVICE_CONFIG permission changes, including immediate revocation.
	if goos != "windows" && (opts.ShellEnabled != nil || !opts.ShellDisabled) {
		handlers = append(handlers, newGatedLegacyHandlerAdapter(JobTypeShellCommand, shellHandler, opts.ShellEnabled))
	}
	// TOOLCHAIN_ENSURE runs `nix build` of a pinned flake, which fetches from
	// the network and runs build code as the worker user. That is execution,
	// so it follows the live Shell permission like SHELL_COMMAND (and stays out
	// of the advertised capability set while Shell is off) and accepts only
	// this node's own per-node stream, never a shared org pool.
	if opts.ShellEnabled != nil || !opts.ShellDisabled {
		handlers = append(handlers, newToolchainAdapter(JobTypeToolchainEnsure, jobs.NewToolchainEnsureHandler(), opts.ShellEnabled))
	}
	// IOS_BUILD itself rejects every job off macOS. Keep other build and
	// read-only handlers available on all supported platforms.
	if goos == "darwin" {
		handlers = append(handlers, NewLegacyHandlerAdapter(JobTypeIOSBuild, jobs.NewIOSBuildHandler(opts.WorkspaceDir)))
	}

	// Screen/VNC/desktop handlers (issue #4179, #4180) — the screen-share
	// surface. Default-DENY (aceteam#6524): registered ONLY when the operator has
	// opted the node's `desktop` permission in. A fresh node does not register
	// them, so a dispatched desktop_screenshot / vnc_* / desktop_click fabric job
	// is refused ("unsupported job type") rather than silently capturing the
	// operator's screen. FILE_SCREENSHOT and VNC_SCREENSHOT share one capture
	// path (the internal/desktop X11 capture); there is no separate VNC
	// framebuffer source.
	// Each desktop job also honors the node passcode, like SHELL_COMMAND: on a
	// node with a passcode set, the job must present it in its payload
	// `passcode` field. A node without a passcode is unchanged.
	if opts.DesktopEnabled != nil || !opts.DesktopDisabled {
		gate := opts.DesktopEnabled
		passcode := jobs.DesktopGate{Load: opts.DesktopPasscodeState, Throttle: opts.PasscodeThrottle}
		handlers = append(handlers,
			newDesktopLegacyHandlerAdapter(JobTypeFileScreenshot, &jobs.ScreenshotHandler{}, gate, passcode),
			newDesktopLegacyHandlerAdapter(JobTypeVNCScreenshot, &jobs.ScreenshotHandler{}, gate, passcode),
			newDesktopLegacyHandlerAdapter(JobTypeVNCType, &jobs.TypeHandler{}, gate, passcode),
			newDesktopLegacyHandlerAdapter(JobTypeVNCKeys, &jobs.KeysHandler{}, gate, passcode),
			newDesktopLegacyHandlerAdapter(JobTypeVNCActions, &jobs.ActionsHandler{}, gate, passcode),
		)
	}

	// Register file-operation handlers when a workspace is configured.
	if opts.WorkspaceDir != "" {
		origin := opts.FileFetchOrigin
		if origin == nil {
			origin = func() string { return config.LoadDeviceCredsConverged().APIBaseURL }
		}
		fetchHandler := jobs.NewFileFetchHandler(opts.WorkspaceDir, origin)
		fetchHandler.Disabled = opts.FilesDisabled
		fetchHandler.Enabled = opts.FilesEnabled
		fetchEnabled := func() bool {
			files := !opts.FilesDisabled
			if opts.FilesEnabled != nil {
				files = opts.FilesEnabled()
			}
			return files && fetchHandler.Configured()
		}
		handlers = append(handlers, newGatedLegacyHandlerAdapter(JobTypeFileFetch, fetchHandler, fetchEnabled))
		pullHandler := jobs.NewObjectPullHandler(opts.WorkspaceDir)
		pullHandler.RequiredQueue = "jobs:v1:shell:org_" + opts.ServiceOrgID + ":node:" + opts.ServiceNodeID
		pullHandler.Disabled = opts.FilesDisabled
		pullHandler.Enabled = opts.FilesEnabled
		pullEnabled := func() bool {
			files := !opts.FilesDisabled
			if opts.FilesEnabled != nil {
				files = opts.FilesEnabled()
			}
			return files && pullHandler.Configured()
		}
		handlers = append(handlers, newGatedLegacyHandlerAdapter(JobTypeObjectPull, pullHandler, pullEnabled))
		chunkHandler := jobs.NewFileWriteChunkHandler(opts.WorkspaceDir)
		chunkHandler.RequiredQueue = pullHandler.RequiredQueue
		chunkHandler.Disabled = opts.FilesDisabled
		chunkHandler.Enabled = opts.FilesEnabled
		handlers = append(handlers, newGatedLegacyHandlerAdapter(JobTypeFileWriteChunk, chunkHandler, func() bool {
			return permissionEnabled(opts.FilesEnabled, opts.FilesDisabled) && chunkHandler.Configured()
		}))

		writeBytesHandler := jobs.NewFileWriteBytesHandler(opts.WorkspaceDir)
		writeBytesHandler.Disabled = opts.FilesDisabled
		writeBytesHandler.Enabled = opts.FilesEnabled
		handlers = append(handlers,
			NewLegacyHandlerAdapter(JobTypeFileWriteBytes, writeBytesHandler),
		)

		// File browse/host handlers — the node-filesystem surface. Default-DENY
		// (aceteam#6524): registered ONLY when the operator has opted the node's
		// `files` permission in. A fresh node does not register them, so a
		// dispatched FILE_* fabric job is refused rather than serving the
		// operator's filesystem. NOTE: TRANSCRIBE_AUDIO and MEETING_JOIN below
		// also use the workspace but belong to the default-ON meeting capability,
		// so they are deliberately OUTSIDE this gate.
		if opts.FilesEnabled != nil || !opts.FilesDisabled {
			gate := opts.FilesEnabled
			readHandler := jobs.NewFileReadHandler(opts.WorkspaceDir)
			readHandler.AllowOutsideWorkspace = opts.AllowReadOutsideWorkspace
			readHandler.AuthorizedRoots = opts.AuthorizedRoots

			readBytesHandler := jobs.NewFileReadBytesHandler(opts.WorkspaceDir)
			readBytesHandler.AllowOutsideWorkspace = opts.AllowReadOutsideWorkspace
			readBytesHandler.AuthorizedRoots = opts.AuthorizedRoots
			readBytesRangeHandler := jobs.NewFileReadBytesRangeHandler(opts.WorkspaceDir)
			readBytesRangeHandler.AllowOutsideWorkspace = opts.AllowReadOutsideWorkspace
			readBytesRangeHandler.AuthorizedRoots = opts.AuthorizedRoots
			if artifact.Supported() {
				conditional := jobs.NewFileReadBytesRangeV2Handler(opts.WorkspaceDir)
				conditional.AllowOutsideWorkspace = opts.AllowReadOutsideWorkspace
				conditional.AuthorizedRoots = opts.AuthorizedRoots
				handlers = append(handlers, newGatedLegacyHandlerAdapter(JobTypeFileReadRangeV2, conditional, gate))
			}

			listHandler := jobs.NewFileListHandler(opts.WorkspaceDir)
			listHandler.AllowOutsideWorkspace = opts.AllowReadOutsideWorkspace
			listHandler.AuthorizedRoots = opts.AuthorizedRoots

			searchHandler := jobs.NewFileSearchHandler(opts.WorkspaceDir)
			searchHandler.AllowOutsideWorkspace = opts.AllowReadOutsideWorkspace
			searchHandler.AuthorizedRoots = opts.AuthorizedRoots

			// Node-local semantic index (aceteam#6087). FILE_INDEX walks the
			// workspace and (re)embeds changed files via the node's TEI service;
			// FILE_SEMANTIC_SEARCH runs a KNN over that index. The DB path is
			// resolved by the handler (CITADEL_INDEX_DB or index.db beside the
			// workspace). FILE_INDEX honors the read-outside-workspace relaxation
			// like the other read handlers.
			indexHandler := jobs.NewFileIndexHandler(opts.WorkspaceDir, "")
			indexHandler.AllowOutsideWorkspace = opts.AllowReadOutsideWorkspace
			indexHandler.AuthorizedRoots = opts.AuthorizedRoots
			indexHandler.IndexesDir = opts.IndexesDir
			// Fail-closed dispatched-work signing (aceteam#10876 C7) when a signer
			// is wired; unsigned otherwise (legacy/diagnostic path).
			if opts.WorkReceiptSigner != nil {
				indexHandler.Signer = opts.WorkReceiptSigner
				indexHandler.NodeID = opts.WorkReceiptNodeID
				indexHandler.Dispatched = true
				indexHandler.Origin = jobs.OriginDispatched
			}

			semanticSearchHandler := jobs.NewFileSemanticSearchHandler(opts.WorkspaceDir, "")
			semanticSearchHandler.IndexesDir = opts.IndexesDir

			handlers = append(handlers,
				newGatedLegacyHandlerAdapter(JobTypeFileRead, readHandler, gate),
				newGatedLegacyHandlerAdapter(JobTypeFileReadBytes, readBytesHandler, gate),
				newGatedLegacyHandlerAdapter(JobTypeFileReadRangeV1, readBytesRangeHandler, gate),
				newGatedLegacyHandlerAdapter(JobTypeFileWrite, jobs.NewFileWriteHandler(opts.WorkspaceDir), gate),
				newGatedLegacyHandlerAdapter(JobTypeFileWriteIfUnchanged, &jobs.FileWriteIfUnchangedHandler{WorkspaceDir: opts.WorkspaceDir}, gate),
				newGatedLegacyHandlerAdapter(JobTypeFileEdit, jobs.NewFileEditHandler(opts.WorkspaceDir), gate),
				newGatedLegacyHandlerAdapter(JobTypeFileList, listHandler, gate),
				newGatedLegacyHandlerAdapter(JobTypeFileSearch, searchHandler, gate),
				newGatedLegacyHandlerAdapter(JobTypeFileIndex, indexHandler, gate),
				newGatedLegacyHandlerAdapter(JobTypeFileSemanticSearch, semanticSearchHandler, gate),
			)
		}

		// Node-local meeting transcription (faster-whisper sidecar). Part of the
		// default-ON meeting capability, NOT the files surface — registered with
		// the workspace (so it can validate audio paths the way file handlers do)
		// but OUTSIDE the FilesDisabled gate.
		//
		// ConfigDir is wired so citadel#891's readiness-failure diagnosis and
		// VRAM preflight (meeting_vram_diagnosis.go) can collect live node
		// status; empty opts.ConfigDir (no service handlers registered) leaves
		// both pieces inert (no ConfigDir => no status source => skip), same as
		// today's behavior.
		transcribeHandler := jobs.NewTranscribeAudioHandler(opts.WorkspaceDir)
		transcribeHandler.ConfigDir = opts.ConfigDir
		handlers = append(handlers,
			NewLegacyHandlerAdapter(JobTypeTranscribeAudio, transcribeHandler),
		)

		// Auto-join meeting notetaker (aceteam#5098): records the call into a
		// per-meeting null sink, then transcribes it via the handler above. Needs
		// the workspace both to write the recording and to validate the audio path
		// for transcription, so it lives inside this workspace gate. Gated on the
		// live meeting toggle shared with HUDDLE_JOIN and registration refusals.
		// Retain the adapter while disabled so enabling new joins does not need
		// a worker restart; CanHandle and Execute both recheck the same gate.
		handlers = append(handlers,
			newGatedLegacyHandlerAdapter(JobTypeMeetingJoin, newMeetingJoinHandler(opts), meetingEnabled),
		)
	}

	// Native-huddle agent join (aceteam#7081). Part of the SAME default-on meeting
	// capability as MEETING_JOIN, but registered OUTSIDE the workspace gate above:
	// HUDDLE_JOIN records nothing (join + presence confirmation only), so it needs
	// no workspace — a meeting-enabled node without a configured workspace must
	// still take it. It drives the meeting-service container's headless Chromium to
	// the aceteam huddle-bot page over CDP.
	// Always register the adapter so its restart-safe lifecycle outbox remains
	// owned by the Runner lifespan even after meeting work is disabled. The live
	// gate still removes HUDDLE_JOIN from dispatchability/capability advertising.
	huddleHandler := jobs.NewHuddleJoinHandler(opts.WorkspaceDir)
	huddleTeardown := NewLegacyHandlerAdapter(JobTypeHuddleTeardown, huddleHandler)
	huddleTeardown.backgroundOwner = false
	handlers = append(handlers,
		newGatedLegacyHandlerAdapter(JobTypeHuddleJoin, huddleHandler, meetingEnabled),
		huddleTeardown,
	)

	// Register service-management handlers when a config directory is available.
	if opts.ConfigDir != "" {
		svcHandler := jobs.NewServiceHandlerWithWorkspace(opts.ConfigDir, opts.WorkspaceDir)
		handlers = append(handlers,
			newServiceLegacyHandlerAdapter(JobTypeServiceStart, svcHandler, opts),
			newServiceLegacyHandlerAdapter(JobTypeServiceStop, svcHandler, opts),
			newServiceLegacyHandlerAdapter(JobTypeServiceStatus, svcHandler, opts),
		)
	}

	// Set log function on all handlers.
	if opts.LogFn != nil {
		for _, h := range handlers {
			h.SetLogFn(opts.LogFn)
		}
	}

	// Convert to []JobHandler.
	result := make([]JobHandler, len(handlers))
	refusals := &registrationRefusals{opts: opts, goos: goos}
	refusals.opts.MeetingEnabled = meetingEnabled
	for i, h := range handlers {
		jobType := h.jobType
		h.refusal = func() *jobs.ShellRefusal { return refusals.RefusalFor(jobType) }
		result[i] = h
	}
	result = append(result, newContainerJobHandlers(opts.PermissionsDir, goos)...)
	return append(result, NewSynthesizeSpeechStreamHandler(SynthesizeSpeechStreamConfig{}),
		&CobrowseTaskHandler{
			orgID: opts.CobrowseRecoveryOrgID, nodeID: opts.CobrowseRecoveryNodeID,
			desktopEnabled: func() bool { return browserPermissionEnabled(opts) },
			passcode:       jobs.ShellGate{State: opts.DesktopPasscodeState, Throttle: opts.PasscodeThrottle},
		}, refusals)
}

// newMeetingJoinHandler wires opts.MeetingProfileDir into the handler so a
// node's startup config can pin the persistent, signed-in bot Chrome profile
// (issue #5122) without relying solely on the platform.EnvMeetingProfileDir
// env var. Leaving it unset (the common case) preserves the handler's own
// env-var-then-ConfigDir()-default resolution.
func newMeetingJoinHandler(opts LegacyHandlerOpts) *jobs.MeetingJoinHandler {
	h := jobs.NewMeetingJoinHandler(opts.WorkspaceDir)
	h.ProfileDir = opts.MeetingProfileDir
	// citadel#891: see the ConfigDir comment on the TRANSCRIBE_AUDIO
	// registration above -- same wiring, same inert-when-empty behavior.
	h.SetConfigDir(opts.ConfigDir)
	// Wire the during-call interactive layer (issue #5435) from the persisted
	// meeting config (default-on, opt-out — same house convention as the meeting
	// capability itself). The config accessors clamp non-positive cadence values
	// to sane defaults.
	m := config.LoadMeeting(platform.ConfigDir())
	h.Timing, h.TimingError = m.TimingProfile()
	h.StreamingEnabled = m.StreamingEnabled
	h.StreamingInterval = m.StreamingInterval()
	h.StreamingWindow = m.StreamingWindow()

	// Sovereign audio backup (aceteam#5097): default-on Opus upload + local
	// retention. Creds (device token + API base) are loaded FRESH on each upload
	// via the closure so a token rotated by the worker's in-place reauth is
	// honored — not frozen at handler construction. LoadDeviceCredsConverged
	// (not LoadDeviceCreds(platform.ConfigDir())) so this agrees with a
	// root-owned citadel work vs. any other invocation context that wrote the
	// creds (citadel-cli#845).
	h.SetAudioBackup(m.AudioBackupEnabled, m.RetentionAge(), func() (string, string) {
		creds := config.LoadDeviceCredsConverged()
		return creds.APIBaseURL, creds.Token
	})
	return h
}

// cobrowseSessionHandlerFor wires the live Files permission into the session
// handler, so file staging and set_file_input follow the same switch as
// FILE_WRITE_BYTES (citadel-cli#1721).
func cobrowseSessionHandlerFor(opts LegacyHandlerOpts) *jobs.CobrowseSessionHandler {
	h := jobs.NewCobrowseSessionHandlerForNode(opts.CobrowseRecoveryNodeID, opts.CobrowseRecoveryOrgID)
	h.Enabled = opts.FilesEnabled
	return h
}
