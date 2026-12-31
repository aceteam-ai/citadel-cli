package worker

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"
)

// wantSetupPostureAllowed pins the allowlist. Changing it is a security
// decision: give the new entry a reason in setupPostureAllowedJobTypes.
var wantSetupPostureAllowed = []string{
	JobTypeCobrowseSession,
	JobTypeApplyDeviceConfig, JobTypeAgentUpdate, JobTypeWorkerControl,
	JobTypeShellCommand,
	JobTypeFileRead, JobTypeFileReadBytes, JobTypeFileReadRangeV1, JobTypeFileReadRangeV2,
	JobTypeFileWrite, JobTypeFileWriteIfUnchanged, JobTypeFileWriteBytes, JobTypeFileFetch, JobTypeObjectPull, JobTypeFileWriteChunk, JobTypeFileEdit,
	JobTypeFileList, JobTypeFileSearch, JobTypeFileIndex, JobTypeFileSemanticSearch,
}

// wantSetupPostureCompute pins the types a setup-page PC runs only while the
// human granted compute sharing (citadel-cli#1932). Also a security decision.
var wantSetupPostureCompute = []string{JobTypeEmbedding, JobTypeLLMInference}

// wantSetupPostureRefused is every other job type this build knows, refused on
// a setup-page PC. A job type added later is refused by default, and this
// test fails until it is listed here or, with a reason, in the allowlist.
var wantSetupPostureRefused = []string{
	JobTypeTmuxSession, JobTypeDownloadModel, JobTypeOllamaPull,
	JobTypeLlamaCppInference, JobTypeVLLMInference, JobTypeOllamaInference,
	JobTypeExtraction, JobTypeHTTPProxy, JobTypeWebFetch,
	JobTypeServiceStart, JobTypeServiceStop, JobTypeServiceStatus,
	JobTypeSandboxSuspend, JobTypeSandboxResume, JobTypeModelCachePull, JobTypeModelCacheEvict,
	// Typed container jobs start and run software on the PC.
	JobTypeContainerCreate, JobTypeContainerStart, JobTypeContainerStop, JobTypeContainerExec,
	JobTypeContainerFileList, JobTypeContainerFileRead, JobTypeContainerFileWrite, JobTypeContainerUsage,
	JobTypeContainerExport, JobTypeContainerImport, JobTypeContainerDestroy,
	JobTypeIOSBuild, JobTypeAndroidBuild, JobTypeGomobileBuild,
	JobTypeFileScreenshot, JobTypeVNCScreenshot, JobTypeVNCType, JobTypeVNCKeys, JobTypeVNCActions,
	JobTypeCobrowse, JobTypeCobrowseTask, JobTypeTranscribeAudio, JobTypeSynthesizeSpeech, JobTypeSynthesizeSpeechStream, JobTypeMediaGenerate,
	JobTypeWhatsAppProvision, JobTypeIntegrationReauthArtifact, JobTypeResourceSnapshot, JobTypeInstanceMessage, JobTypeModuleSet, JobTypeReconcile,
	JobTypeFineTuneStart, JobTypeExposeSet, JobTypeExposeList, JobTypeLaneInventory, JobTypeToolchainCheck, JobTypeToolchainEnsure, JobTypeLaneOperation, JobTypeSessionTranscriptRead, JobTypeSessionSearch, JobTypeUnexpose,
	JobTypeMeetingJoin, JobTypeHuddleJoin, JobTypeHuddleTeardown, JobTypeDocumentRasterize, JobTypeDocumentParse,
	JobTypeShowPairingCode, JobTypeClearPairingCode, JobTypeVoiceManage,
	JobTypeAppDeploy, JobTypeAppStop, JobTypeAppStart, JobTypeAppStatus, JobTypeAppLogs, JobTypeAppDestroy,
	JobTypeRunJobTemplate,
	JobTypeInstanceProvision, JobTypeInstanceStart, JobTypeInstanceStop, JobTypeInstanceSuspend, JobTypeInstanceResume, JobTypeInstanceSnapshot, JobTypeInstanceDestroy, JobTypeInstanceStatus,
	// Registered outside this package (internal/workflow imports worker).
	"WORKFLOW_RUN",
}

// postureHandlers is every handler this package registers, built with every
// optional directory set so the conditional registrations are included.
func postureHandlers(t *testing.T) []JobHandler {
	t.Helper()
	return CreateLegacyHandlersWithOpts(LegacyHandlerOpts{
		WorkspaceDir: t.TempDir(), ConfigDir: t.TempDir(), PermissionsDir: t.TempDir(), IndexesDir: t.TempDir(),
		FilesEnabled: func() bool { return true }, ShellEnabled: func() bool { return true },
	})
}

// TestSetupPostureClassifiesEveryJobType: the allowlist is exactly as
// pinned, every job type this build knows (and every type a registered
// handler answers) is classified, and nothing is in both lists.
func TestSetupPostureClassifiesEveryJobType(t *testing.T) {
	var got []string
	for k := range setupPostureAllowedJobTypes {
		got = append(got, k)
	}
	sort.Strings(got)
	want := append([]string(nil), wantSetupPostureAllowed...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("allowlist %v, want %v", got, want)
	}
	var gotCompute []string
	for k := range setupPostureComputeJobTypes {
		gotCompute = append(gotCompute, k)
	}
	sort.Strings(gotCompute)
	wantCompute := append([]string(nil), wantSetupPostureCompute...)
	sort.Strings(wantCompute)
	if strings.Join(gotCompute, ",") != strings.Join(wantCompute, ",") {
		t.Fatalf("compute set %v, want %v", gotCompute, wantCompute)
	}
	classified := map[string]string{}
	for _, jt := range wantSetupPostureAllowed {
		classified[jt] = "allowed"
	}
	for _, jt := range wantSetupPostureCompute {
		if classified[jt] != "" {
			t.Errorf("%s is both allowed and compute-gated", jt)
		}
		classified[jt] = "compute"
	}
	for _, jt := range wantSetupPostureRefused {
		if classified[jt] != "" {
			t.Errorf("%s is both allowed and refused", jt)
		}
		classified[jt] = "refused"
	}
	for _, jt := range allKnownJobTypes {
		if classified[jt] == "" {
			t.Errorf("job type %s is not classified for setup-page PCs: add it to wantSetupPostureRefused, or with a reason to setupPostureAllowedJobTypes", jt)
		}
	}
	// Every handler registered here answers only classified types.
	for _, h := range postureHandlers(t) {
		for _, jt := range allKnownJobTypes {
			if h.CanHandle(jt) && classified[jt] == "" {
				t.Errorf("registered handler for unclassified %s", jt)
			}
		}
	}
}

// recordingHandler counts executions of every job type it is offered.
type recordingHandler struct{ runs int }

func (h *recordingHandler) CanHandle(string) bool { return true }
func (h *recordingHandler) Execute(context.Context, *Job, StreamWriter) (*JobResult, error) {
	h.runs++
	return &JobResult{Status: JobStatusSuccess}, nil
}

// TestSetupPostureRefusesEverythingOutsideTheAllowlist: with the posture on,
// every refused type never reaches its handler and fails once, terminally,
// with the typed reason; every allowed type and every type on a node without
// the posture runs as before.
func TestSetupPostureRefusesEverythingOutsideTheAllowlist(t *testing.T) {
	on := true
	SetSetupPostureSource(func() bool { return on })
	t.Cleanup(func() { SetSetupPostureSource(nil) })

	run := func(jobType string) (*recordingHandler, *MockJobSource, *MockStreamWriter, bool) {
		h := &recordingHandler{}
		source := NewMockJobSource("test", nil)
		runner := NewRunner(source, []JobHandler{h}, RunnerConfig{WorkerID: "test-worker"})
		stream := &MockStreamWriter{}
		ok := runner.executeJob(context.Background(), &Job{ID: "j-" + jobType, Type: jobType, Metadata: JobMetadata{Attempts: 1, MaxAttempts: 3}}, stream, time.Now(), false, 0)
		return h, source, stream, ok
	}

	for _, jt := range append(append([]string(nil), wantSetupPostureRefused...), "SOME_FUTURE_JOB") {
		h, source, stream, ok := run(jt)
		if ok || h.runs != 0 {
			t.Errorf("%s ran on a posture PC: ok=%v runs=%d", jt, ok, h.runs)
			continue
		}
		if stream.errorCount != 1 || stream.erroredRecover || len(source.FailedJobs()) != 1 || len(source.NackedJobs()) != 0 {
			t.Errorf("%s: want one terminal error and a Fail: errors=%d failed=%d nacked=%d", jt, stream.errorCount, len(source.FailedJobs()), len(source.NackedJobs()))
			continue
		}
		var refusal struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(stream.erroredErr.Error()), &refusal); err != nil || refusal.Reason != ReasonSetupPosture {
			t.Errorf("%s: refusal reason %q (%v)", jt, refusal.Reason, err)
		}
	}
	for _, jt := range wantSetupPostureAllowed {
		if jt == JobTypeWorkerControl {
			// WORKER_CONTROL is declined on any unauthenticated delivery before
			// the posture gate, so a mock source cannot run it. Assert the
			// posture itself still allows it.
			if err := setupPostureRefusal(jt); err != nil {
				t.Errorf("allowed %s refused by the posture: %v", jt, err)
			}
			continue
		}
		if h, _, _, ok := run(jt); !ok || h.runs != 1 {
			t.Errorf("allowed %s must still run on a posture PC: ok=%v runs=%d", jt, ok, h.runs)
		}
	}
	on = false
	for _, jt := range []string{JobTypeServiceStart, JobTypeDownloadModel, JobTypeTmuxSession} {
		if h, _, _, ok := run(jt); !ok || h.runs != 1 {
			t.Errorf("a node without the posture must run %s: ok=%v runs=%d", jt, ok, h.runs)
		}
	}
}

// TestSetupPostureComputeNeedsTheLiveGrant (citadel-cli#1932): on a posture
// PC a compute job is refused by default with its own terminal reason, runs
// only while the grant is on, and is refused again at the next job once the
// grant is revoked. Without the posture the grant is not consulted.
func TestSetupPostureComputeNeedsTheLiveGrant(t *testing.T) {
	posture, grant := true, false
	SetSetupPostureSource(func() bool { return posture })
	t.Cleanup(func() { SetSetupPostureSource(nil) })
	SetShareComputeSource(func() bool { return grant })
	t.Cleanup(func() { SetShareComputeSource(nil) })

	run := func(jobType string) (*recordingHandler, *MockJobSource, *MockStreamWriter, bool) {
		h := &recordingHandler{}
		source := NewMockJobSource("test", nil)
		runner := NewRunner(source, []JobHandler{h}, RunnerConfig{WorkerID: "test-worker"})
		stream := &MockStreamWriter{}
		ok := runner.executeJob(context.Background(), &Job{ID: "j-" + jobType, Type: jobType, Metadata: JobMetadata{Attempts: 1, MaxAttempts: 3}}, stream, time.Now(), false, 0)
		return h, source, stream, ok
	}
	wantRefused := func(phase, jt string) {
		t.Helper()
		h, source, stream, ok := run(jt)
		if ok || h.runs != 0 {
			t.Fatalf("%s: %s ran: ok=%v runs=%d", phase, jt, ok, h.runs)
		}
		if stream.errorCount != 1 || len(source.FailedJobs()) != 1 || len(source.NackedJobs()) != 0 {
			t.Fatalf("%s: %s: want one terminal error and a Fail: errors=%d failed=%d nacked=%d", phase, jt, stream.errorCount, len(source.FailedJobs()), len(source.NackedJobs()))
		}
		var refusal struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal([]byte(stream.erroredErr.Error()), &refusal); err != nil || refusal.Reason != ReasonShareComputeOff {
			t.Fatalf("%s: %s: refusal reason %q (%v)", phase, jt, refusal.Reason, err)
		}
	}
	wantRan := func(phase, jt string) {
		t.Helper()
		if h, _, _, ok := run(jt); !ok || h.runs != 1 {
			t.Fatalf("%s: %s must run: ok=%v runs=%d", phase, jt, ok, h.runs)
		}
	}

	for _, jt := range wantSetupPostureCompute {
		wantRefused("default", jt)
	}
	grant = true
	for _, jt := range wantSetupPostureCompute {
		wantRan("granted", jt)
	}
	// The grant opens only the compute set, never another engine type.
	for _, jt := range []string{JobTypeLlamaCppInference, JobTypeOllamaInference, JobTypeServiceStart, JobTypeModelCachePull} {
		if err := setupPostureRefusal(jt); err == nil {
			t.Errorf("the grant must not admit %s", jt)
		}
	}
	grant = false
	for _, jt := range wantSetupPostureCompute {
		wantRefused("revoked", jt)
	}
	// No grant source installed reads as not granted.
	SetShareComputeSource(nil)
	wantRefused("no source", JobTypeEmbedding)
	// A node without the posture runs compute jobs as before.
	posture = false
	for _, jt := range wantSetupPostureCompute {
		wantRan("no posture", jt)
	}
}
