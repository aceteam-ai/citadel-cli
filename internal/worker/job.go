// Package worker provides a unified job processing framework for Citadel.
//
// This package abstracts the differences between job sources (Nexus HTTP, Redis Streams)
// and provides a common interface for job handlers. It enables a single `citadel run`
// command that can operate in different modes.
//
// Architecture:
//
//	JobSource (nexus/redis) → Runner → JobHandler → StreamWriter (optional)
//
// The Runner orchestrates the job processing loop:
//  1. Connect to job source
//  2. Fetch next job (blocking)
//  3. Dispatch to appropriate handler
//  4. Ack/Nack based on result
//  5. Repeat
package worker

import (
	"strconv"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/clockstate"
	"github.com/aceteam-ai/citadel-cli/internal/deliverymetadata"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/workercontrol"
)

// Job represents a unit of work to be processed.
// This is the common job format used internally, regardless of source.
type Job struct {
	// Owned execution fields, separate from passive delivery observations.
	media *jobprivacy.MediaPayload
	// Runtime GPU selection is trusted execution state, not diagnostic input.
	mediaGPU *int
	// Set only by the dedicated authenticated control source, never from payload.
	control         *workerControlBinding
	controlSession  *workercontrol.Session
	controlEnvelope *workercontrol.Envelope
	// Opaque capture prevents reflective formatting from walking into the
	// delivery control client, credential, terminal bytes or publisher.
	delivery func() *durableDelivery `json:"-"`
	// Passive delivery-scoped wall observations, never scheduling authority.
	clock *deliveryClock `json:"-"`
	// Passive original delivery snapshot, not handler execution authority.
	observation *deliverymetadata.Observation `json:"-"`
	// ID uniquely identifies this job
	ID string

	// Type determines which handler processes this job
	Type string

	// Payload contains job-specific data
	Payload map[string]any

	// RawPayload is the original queue payload, never a reserialization of Payload.
	// Nil means this source did not provide digest input. It is internal only.
	RawPayload []byte `json:"-"`

	// Source identifies where this job came from (for logging/debugging)
	Source string

	// MessageID is the source-specific message identifier (for ack/nack)
	MessageID string

	// Metadata contains additional source-specific information
	Metadata JobMetadata

	// SourceQueue is the queue this job was read from (for multi-queue ACK)
	SourceQueue string

	// RayID is the tracing/correlation ID for distributed tracing (JQS-Core)
	RayID string
}

// JobMetadata contains optional job metadata.
type JobMetadata struct {
	// CreatedAt is when the job was created
	CreatedAt time.Time

	// Attempts is the number of times this job has been attempted
	Attempts int

	// MaxAttempts is the maximum retry count before DLQ
	MaxAttempts int

	// Priority is the job priority (source-specific interpretation)
	Priority int

	// Tags are arbitrary labels for routing/filtering
	Tags []string
}

// JobResult contains the outcome of job processing.
type JobResult struct {
	TClaimWallNs *int64           `json:"t_claim_wall_ns,string,omitempty"`
	TDoneWallNs  *int64           `json:"t_done_wall_ns,string,omitempty"`
	ClockState   clockstate.State `json:"clock_state,omitempty"`
	// Status is the job outcome (success, failure, retry)
	Status JobStatus

	// Output is the result data (handler-specific)
	Output map[string]any

	// Error contains error details if status is not success
	Error error

	// Duration is how long the job took to process
	Duration time.Duration
}

// deliveryClock belongs to an attempt, not a job ID. A handler may emit its
// terminal before returning; that first carrier is an observation boundary,
// not a claim that resource teardown has completed. Publication retries reuse
// these values. RawPayload and the existing monotonic duration are untouched.
type deliveryClock struct {
	mu       sync.Mutex
	claim    int64
	done     *int64
	state    clockstate.State
	now      func() time.Time
	provider clockstate.Provider
}

func newDeliveryClock(now func() time.Time, provider clockstate.Provider) *deliveryClock {
	return &deliveryClock{claim: now().UnixNano(), now: now, provider: provider}
}

func (c *deliveryClock) finish(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done != nil {
		return
	}
	ns := at.UnixNano()
	c.done = &ns
	c.state = clockstate.Unknown
	if c.provider != nil {
		c.state = clockstate.Normalize(c.provider.Snapshot())
	}
}

func (c *deliveryClock) finishNow() {
	if c != nil {
		c.finish(c.now())
	}
}

func (c *deliveryClock) data(data map[string]any, terminal bool) map[string]any {
	if c == nil {
		return data
	}
	if terminal {
		c.finishNow()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	data["t_claim_wall_ns"] = strconv.FormatInt(c.claim, 10)
	if terminal {
		data["t_done_wall_ns"] = strconv.FormatInt(*c.done, 10)
		data["clock_state"] = c.state
	}
	return data
}

func (c *deliveryClock) populate(result *JobResult) {
	if c == nil || result == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	claim := c.claim
	result.TClaimWallNs = &claim
	if c.done != nil {
		done := *c.done
		result.TDoneWallNs = &done
		result.ClockState = c.state
	}
}

// JobStatus represents the outcome of job processing.
type JobStatus string

const (
	// JobStatusSuccess indicates the job completed successfully
	JobStatusSuccess JobStatus = "success"

	// JobStatusFailure indicates the job failed (will not retry)
	JobStatusFailure JobStatus = "failure"

	// JobStatusRetry indicates the job should be retried
	JobStatusRetry           JobStatus = "retry"
	JobStatusCancelled       JobStatus = "cancelled"
	JobStatusTerminalFailure JobStatus = "terminal_failure"
)

// JobTypeFileReadRangeV1 is the bounded binary range contract for large files.
const JobTypeFileReadRangeV1 = "FILE_READ_BYTES_RANGE_V1"
const JobTypeFileReadRangeV2 = "FILE_READ_BYTES_RANGE_V2"
const JobTypeSynthesizeSpeechStream = "SYNTHESIZE_SPEECH_STREAM" // Stream framed voice-clone audio for a live turn.

// Common job types used across sources.
//
// This const block is the source of truth for job types. When adding a new type
// here, also add it to allKnownJobTypes below so it is reported in a node's
// supported job-type set (issue #382).
const (
	JobTypeShellCommand         = "SHELL_COMMAND"
	JobTypeTmuxSession          = "TMUX_SESSION" // Create/list/attach a named tmux session (issue #302)
	JobTypeDownloadModel        = "DOWNLOAD_MODEL"
	JobTypeOllamaPull           = "OLLAMA_PULL"
	JobTypeLlamaCppInference    = "LLAMACPP_INFERENCE"
	JobTypeVLLMInference        = "VLLM_INFERENCE"
	JobTypeOllamaInference      = "OLLAMA_INFERENCE"
	JobTypeLLMInference         = "llm_inference"           // Redis worker format
	JobTypeEmbedding            = "embedding"               // Redis worker format
	JobTypeApplyDeviceConfig    = "APPLY_DEVICE_CONFIG"     // Device config from onboarding
	JobTypeExtraction           = "GLINER_EXTRACTION"       // Entity/relation extraction via GLiNER2
	JobTypeHTTPProxy            = "HTTP_PROXY"              // Proxy HTTP requests through the local node
	JobTypeWebFetch             = "WEB_FETCH"               // Native HTTP fetch from node egress with SSRF guards (aceteam#5995)
	JobTypeFileRead             = "FILE_READ"               // Read a file from the workspace
	JobTypeFileReadBytes        = "FILE_READ_BYTES"         // Read a file as raw base64-encoded bytes (binary-safe)
	JobTypeFileWrite            = "FILE_WRITE"              // Write a file to the workspace
	JobTypeFileWriteIfUnchanged = "FILE_WRITE_IF_UNCHANGED" // Save only when node file metadata and digest match
	JobTypeFileWriteBytes       = "FILE_WRITE_BYTES"        // Write a file from raw base64-encoded bytes (binary-safe)
	JobTypeFileFetch            = "FILE_FETCH"              // Stage an exact coordinator capability into the workspace
	JobTypeObjectPull           = "OBJECT_PULL"             // Stream a private HTTPS object into the workspace
	JobTypeFileWriteChunk       = "FILE_WRITE_CHUNK"        // Assemble a large file from ordered chunks, then verify and publish it once
	JobTypeFileEdit             = "FILE_EDIT"               // Edit (string replace) a file in the workspace
	JobTypeFileList             = "FILE_LIST"               // List directory contents in the workspace
	JobTypeFileSearch           = "FILE_SEARCH"             // Search for text across files in the workspace
	JobTypeFileIndex            = "FILE_INDEX"              // (Re)build the node-local semantic index over workspace files (aceteam#6087)
	JobTypeFileSemanticSearch   = "FILE_SEMANTIC_SEARCH"    // KNN over the node-local semantic index (aceteam#6087)
	JobTypeServiceStart         = "SERVICE_START"           // Start a service on the node
	JobTypeServiceStop          = "SERVICE_STOP"            // Stop a service on the node
	JobTypeServiceStatus        = "SERVICE_STATUS"          // Check if a service is running
	JobTypeSandboxSuspend       = "SANDBOX_SUSPEND"         // Pause a Docker container (sandbox suspend)
	JobTypeSandboxResume        = "SANDBOX_RESUME"          // Unpause a Docker container (sandbox resume)
	JobTypeContainerCreate      = "CONTAINER_CREATE"
	JobTypeContainerStart       = "CONTAINER_START"
	JobTypeContainerStop        = "CONTAINER_STOP"
	JobTypeContainerExec        = "CONTAINER_EXEC"
	JobTypeContainerFileList    = "CONTAINER_FILE_LIST"
	JobTypeContainerFileRead    = "CONTAINER_FILE_READ"
	JobTypeContainerFileWrite   = "CONTAINER_FILE_WRITE"
	JobTypeContainerUsage       = "CONTAINER_USAGE"
	JobTypeContainerExport      = "CONTAINER_EXPORT_CHUNK"
	JobTypeContainerImport      = "CONTAINER_IMPORT_CHUNK"
	JobTypeContainerDestroy     = "CONTAINER_DESTROY"

	JobTypeModelCachePull    = "MODEL_CACHE_PULL"   // Pull model weights into local cache
	JobTypeModelCacheEvict   = "MODEL_CACHE_EVICT"  // Evict model weights from local cache
	JobTypeIOSBuild          = "IOS_BUILD"          // Build an iOS app via xcodebuild (macOS only)
	JobTypeAndroidBuild      = "ANDROID_BUILD"      // Build an Android app via the Gradle wrapper
	JobTypeGomobileBuild     = "GOMOBILE_BUILD"     // Cross-compile a Go package via gomobile bind
	JobTypeFileScreenshot    = "FILE_SCREENSHOT"    // Capture the node's display, return base64 PNG (issue #4179)
	JobTypeVNCScreenshot     = "VNC_SCREENSHOT"     // Capture the node's display via the VNC tool path (issue #4179)
	JobTypeVNCType           = "VNC_TYPE"           // Type text on the node's display (issue #4179)
	JobTypeVNCKeys           = "VNC_KEYS"           // Send a key combo to the node's display (issue #4179)
	JobTypeVNCActions        = "VNC_ACTIONS"        // Execute pointer/keyboard actions (click, move, drag) on the node's display (issue #4180)
	JobTypeCobrowse          = "COBROWSE"           // Human-in-the-loop co-browse over CDP (#4079)
	JobTypeCobrowseSession   = "COBROWSE_SESSION"   // Isolated, concurrent interactive browser sessions (start/status/stop) (#793)
	JobTypeCobrowseTask      = "COBROWSE_TASK"      // Bounded node-local read-only browser goal
	JobTypeTranscribeAudio   = "TRANSCRIBE_AUDIO"   // Transcribe workspace audio node-locally via the faster-whisper sidecar
	JobTypeSynthesizeSpeech  = "SYNTHESIZE_SPEECH"  // Synthesize speech node-locally via the kokoro TTS sidecar (aceteam#6104)
	JobTypeMediaGenerate     = "MEDIA_GENERATE"     // Generate an image or video node-locally via the diffusers sidecar (issue #968/#970)
	JobTypeAgentUpdate       = "AGENT_UPDATE"       // Remotely update + restart this node's own citadel agent (aceteam#4427)
	JobTypeWorkerControl     = "WORKER_CONTROL"     // Acknowledged, node-targeted worker restart (aceteam#9974)
	JobTypeWhatsAppProvision = "WHATSAPP_PROVISION" // Remotely deploy + provision the WhatsApp bridge on this node (aceteam#4454)
	JobTypeResourceSnapshot  = "RESOURCE_SNAPSHOT"  // Return the node's full GPU/host resource-consumer snapshot, managed and unmanaged (issue #427)
	JobTypeInstanceMessage   = "INSTANCE_MESSAGE"   // Deliver a turn to a BYOC instance's loopback container (aceteam#5241)
	JobTypeModuleSet         = "MODULE_SET"         // Set the desired state of a single module on this node (interim, aceteam#5280)
	JobTypeReconcile         = "RECONCILE"          // Request one debounced desired-state pass on this node
	JobTypeFineTuneStart     = "FINETUNE_START"     // Train a node-local adapter on the pinned GPU node
	JobTypeExposeSet         = "EXPOSE_SET"         // Expose a local service on the gateway with private/org/link visibility (issue #598)
	JobTypeExposeList        = "EXPOSE_LIST"        // Read back this node's durable exposure inventory (issue #944)
	JobTypeLaneInventory     = "LANE_INVENTORY"     // Bounded read-only lane inventory, exact own-node stream only (#1699)
	JobTypeToolchainCheck    = "TOOLCHAIN_CHECK"    // Verify a declared session's toolchain manifest against its runtime (#1701)
	JobTypeToolchainEnsure   = "TOOLCHAIN_ENSURE"   // Materialize a host-mode declaration's pinned flake as the worker's user (#1701)
	JobTypeLaneOperation     = "LANE_OPERATION"     // Scrubbed capture or guarded once-per-offer send on a tmux lane pane (#1659)
	JobTypeUnexpose          = "UNEXPOSE"           // Remotely revoke a gateway exposure (issue #944)
	JobTypeMeetingJoin       = "MEETING_JOIN"       // Auto-join a video call, record + transcribe it node-locally (aceteam#5098)
	JobTypeHuddleJoin        = "HUDDLE_JOIN"        // Join a native AceTeam huddle AS the agent (headless bot page) + confirm presence (aceteam#7081)
	JobTypeHuddleTeardown    = "HUDDLE_TEARDOWN"    // Exact-attempt meetingd cleanup; always routable for durable lifecycle recovery
	JobTypeDocumentRasterize = "document_rasterize" // Render selected PDF pages to images on this node so a scan can reach an OCR model (issue #675)
	JobTypeDocumentParse     = "DOCUMENT_PARSE"     // Parse one page image or PDF page into Markdown + blocks with a node document_parse engine (citadel-cli#2298)
	JobTypeShowPairingCode   = "SHOW_PAIRING_CODE"  // Render a node:exec pairing code on this node's console (issue #659)
	JobTypeClearPairingCode  = "CLEAR_PAIRING_CODE" // Clear a displayed node:exec pairing code (issue #659)
	JobTypeVoiceManage       = "VOICE_MANAGE"       // Enroll/list/delete consented voices on the local voice-clone module (issue #1248). Per-node stream only, fail closed.

	// Hosted-app pod-per-app runner (CRAM slice A1, aceteam#9672). Privileged in
	// the EXPOSE_SET sense: honored only on the per-node stream, fail closed on
	// the shared pool. See internal/worker/app_deploy.go.
	JobTypeAppDeploy  = "APP_DEPLOY"  // Deploy a hosted app as a pod-per-app and wire its gateway route
	JobTypeAppStop    = "APP_STOP"    // Stop a hosted app's pod (release memory; keep the route + volumes)
	JobTypeAppStart   = "APP_START"   // Start a stopped hosted app's pod
	JobTypeAppStatus  = "APP_STATUS"  // Report a hosted app pod's live state
	JobTypeAppLogs    = "APP_LOGS"    // Tail a hosted app pod's logs
	JobTypeAppDestroy = "APP_DESTROY" // Remove a hosted app's pod, its volumes, and its gateway route

	// Node-side runner for the platform job-template registry (aceteam#10288).
	// Privileged in the EXPOSE_SET sense: honored only on the per-node stream,
	// fail closed on the shared pool. The node recomputes the template manifest
	// hash and refuses on mismatch, and only "builtin" runner kinds (never shell)
	// dispatch to a compiled-in handler. See internal/worker/run_job_template.go.
	JobTypeRunJobTemplate = "RUN_JOB_TEMPLATE" // Run one approved, content-hash-pinned platform job template

	// Return a declared bridge's pending reauth artifact (the pairing QR image)
	// from memory. Per-node stream only, fail closed. See
	// internal/worker/integration_reauth.go.
	JobTypeIntegrationReauthArtifact = "INTEGRATION_REAUTH_ARTIFACT"

	// Fabric instance provisioning on a local hypervisor (aceteam#5963). These
	// act on hypervisor VMs; JobTypeInstanceMessage above predates this family
	// and addresses hosted agent instances, not VMs.
	JobTypeInstanceProvision = "INSTANCE_PROVISION" // Clone + size + mesh-enroll + start a new instance VM
	JobTypeInstanceStart     = "INSTANCE_START"     // Start an existing instance VM
	JobTypeInstanceStop      = "INSTANCE_STOP"      // Stop an existing instance VM
	JobTypeInstanceSuspend   = "INSTANCE_SUSPEND"   // Suspend an instance VM (qm suspend), optionally to disk
	JobTypeInstanceResume    = "INSTANCE_RESUME"    // Resume a suspended instance VM (qm resume)
	JobTypeInstanceSnapshot  = "INSTANCE_SNAPSHOT"  // Convert an instance VM into a forkable template (qm template)
	JobTypeInstanceDestroy   = "INSTANCE_DESTROY"   // Destroy an instance VM and its resources
	JobTypeInstanceStatus    = "INSTANCE_STATUS"    // Report an instance VM's live status
)

// allKnownJobTypes enumerates every job type this citadel build knows about.
// It is probed against the runner's registered handlers to report the node's
// supported job-type set in the unsupported-type failure (issue #382). Handlers
// only answer CanHandle(type) for a single type each, so there is no way to
// enumerate what a node supports without a canonical list to probe.
var allKnownJobTypes = []string{
	JobTypeShellCommand,
	JobTypeTmuxSession,
	JobTypeDownloadModel,
	JobTypeOllamaPull,
	JobTypeLlamaCppInference,
	JobTypeVLLMInference,
	JobTypeOllamaInference,
	JobTypeLLMInference,
	JobTypeEmbedding,
	JobTypeApplyDeviceConfig,
	JobTypeExtraction,
	JobTypeHTTPProxy,
	JobTypeWebFetch,
	JobTypeFileRead,
	JobTypeFileReadBytes,
	JobTypeFileReadRangeV1,
	JobTypeFileReadRangeV2,
	JobTypeFileWrite,
	JobTypeFileWriteIfUnchanged,
	JobTypeFileWriteBytes,
	JobTypeFileFetch,
	JobTypeObjectPull,
	JobTypeFileWriteChunk,
	JobTypeFileEdit,
	JobTypeFileList,
	JobTypeFileSearch,
	JobTypeFileIndex,
	JobTypeFileSemanticSearch,
	JobTypeServiceStart,
	JobTypeServiceStop,
	JobTypeServiceStatus,
	JobTypeSandboxSuspend,
	JobTypeSandboxResume,
	JobTypeContainerCreate,
	JobTypeContainerStart,
	JobTypeContainerStop,
	JobTypeContainerExec,
	JobTypeContainerFileList,
	JobTypeContainerFileRead,
	JobTypeContainerFileWrite,
	JobTypeContainerUsage,
	JobTypeContainerExport,
	JobTypeContainerImport,
	JobTypeContainerDestroy,
	JobTypeModelCachePull,
	JobTypeModelCacheEvict,
	JobTypeIOSBuild,
	JobTypeAndroidBuild,
	JobTypeGomobileBuild,
	JobTypeFileScreenshot,
	JobTypeVNCScreenshot,
	JobTypeVNCType,
	JobTypeVNCKeys,
	JobTypeVNCActions,
	JobTypeCobrowse,
	JobTypeCobrowseSession,
	JobTypeCobrowseTask,
	JobTypeTranscribeAudio,
	JobTypeSynthesizeSpeech,
	JobTypeSynthesizeSpeechStream,
	JobTypeMediaGenerate,
	JobTypeAgentUpdate,
	JobTypeWorkerControl,
	JobTypeWhatsAppProvision,
	JobTypeIntegrationReauthArtifact,
	JobTypeResourceSnapshot,
	JobTypeInstanceMessage,
	JobTypeModuleSet,
	JobTypeReconcile,
	JobTypeFineTuneStart,
	JobTypeExposeSet,
	JobTypeExposeList,
	JobTypeLaneInventory,
	JobTypeToolchainCheck,
	JobTypeToolchainEnsure,
	JobTypeLaneOperation,
	JobTypeSessionTranscriptRead,
	JobTypeSessionSearch,
	JobTypeUnexpose,
	JobTypeMeetingJoin,
	JobTypeHuddleJoin,
	JobTypeHuddleTeardown,
	JobTypeDocumentRasterize,
	JobTypeDocumentParse,
	JobTypeShowPairingCode,
	JobTypeClearPairingCode,
	JobTypeVoiceManage,
	JobTypeAppDeploy,
	JobTypeAppStop,
	JobTypeAppStart,
	JobTypeAppStatus,
	JobTypeAppLogs,
	JobTypeAppDestroy,
	JobTypeRunJobTemplate,
	JobTypeInstanceProvision,
	JobTypeInstanceStart,
	JobTypeInstanceStop,
	JobTypeInstanceSuspend,
	JobTypeInstanceResume,
	JobTypeInstanceSnapshot,
	JobTypeInstanceDestroy,
	JobTypeInstanceStatus,
}

// gatedJobTypeReasons names, for a job type this build knows about (it is in
// allKnownJobTypes) but that CreateLegacyHandlersWithOpts (handler_adapter.go)
// registers only conditionally, the runtime condition that must be satisfied
// for this node to serve it. It exists so failUnsupportedJobType (runner.go)
// can tell an operator "this node's files permission is disabled" instead of
// "update the node" -- the two have completely different remedies, and
// conflating them sent operators chasing a binary update for what was really a
// permission toggle (aceteam#9962).
//
// Keep this in sync with the registration gates in handler_adapter.go:
//   - files: FILE_READ/READ_BYTES/WRITE/EDIT/LIST/SEARCH/INDEX/
//     SEMANTIC_SEARCH register only when WorkspaceDir != "" and !FilesDisabled.
//     FilesDisabled tracks the node's `files` permission, default-DENY on a
//     fresh node (aceteam#6524).
//   - FILE_WRITE_BYTES registers whenever WorkspaceDir != "" (NOT gated on
//     !FilesDisabled): when Files is disabled it stays registered and refuses
//     with a structured `files_disabled` error at execute time (#1112). So the
//     ONLY way it reaches failUnsupportedJobType is a node with no workspace
//     configured -- which is why its gate reason names the workspace, not the
//     files permission (a permission toggle cannot help there).
//   - desktop: FILE_SCREENSHOT/VNC_SCREENSHOT/VNC_TYPE/VNC_KEYS/VNC_ACTIONS
//     register only when !DesktopDisabled. DesktopDisabled tracks the node's
//     `desktop` permission, also default-DENY.
//   - config dir: SERVICE_START/SERVICE_STOP/SERVICE_STATUS register only when
//     ConfigDir != "" (a resolved citadel.yaml manifest directory).
//   - meeting: MEETING_JOIN is dispatchable only when WorkspaceDir != "" and the
//     node's live meeting capability is enabled (MeetingEnabled, falling back to
//     config.LoadMeeting(...).MeetingEnabled,
//     default-on). HUDDLE_JOIN does not need a workspace, but it is gated by the
//     same meeting-capability toggle.
//
// Current registrationRefusals take precedence over this fallback catalog.
// Any other known type with no runnable handler is a handler_unavailable
// refusal. Only a type absent from allKnownJobTypes receives the update hint.
var gatedJobTypeReasons = map[string]string{
	JobTypeShellCommand:         "shell execution requires a supported Unix platform and the node's Shell permission; enable Shell in the AceTeam control center on a supported node",
	JobTypeToolchainEnsure:      "TOOLCHAIN_ENSURE runs a pinned flake build and requires the node's Shell permission and its own per-node stream; enable Shell in the AceTeam control center",
	JobTypeFileRead:             "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileReadBytes:        "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileReadRangeV1:      "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileReadRangeV2:      "conditional ranges require Linux artifact observations and the node's Files permission",
	JobTypeFileWrite:            "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileWriteIfUnchanged: "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileWriteBytes:       "this node has no workspace directory configured",
	JobTypeFileFetch:            "FILE_FETCH requires supported Linux anonymous staging, a workspace, Files permission and a trusted HTTPS coordinator origin",
	JobTypeFileWriteChunk:       "FILE_WRITE_CHUNK requires supported Linux create-only staging, a workspace and Files permission",
	JobTypeObjectPull:           "OBJECT_PULL requires supported Linux anonymous staging, a workspace and Files permission",
	JobTypeFileEdit:             "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileList:             "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileSearch:           "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileIndex:            "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileSemanticSearch:   "the node's \"files\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeFileScreenshot:       "the node's \"desktop\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeVNCScreenshot:        "the node's \"desktop\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeVNCType:              "the node's \"desktop\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeVNCKeys:              "the node's \"desktop\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeVNCActions:           "the node's \"desktop\" permission is disabled (default-deny on a fresh node; enable it with citadel_set_worker_permission)",
	JobTypeServiceStart:         "this node has no citadel.yaml manifest / config directory configured",
	JobTypeServiceStop:          "this node has no citadel.yaml manifest / config directory configured",
	JobTypeServiceStatus:        "this node has no citadel.yaml manifest / config directory configured",
	JobTypeMeetingJoin:          "this node has no workspace directory configured, or its meeting capability is toggled off",
	JobTypeHuddleJoin:           "this node's meeting capability is toggled off",
	JobTypeDocumentParse:        "no document_parse engine (unlimited-ocr or granite-docling) is installed on this node",
}
