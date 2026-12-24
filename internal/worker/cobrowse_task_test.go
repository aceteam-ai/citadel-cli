package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

type fixtureTaskBrowser struct {
	url, stopped string
	failSnapshot bool
}

func TestCobrowseTaskUsesOnlyDiscoveredNodeModel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			t.Errorf("unexpected model request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"action\":\"done\",\"result\":{\"name\":\"Ada\"}}"}}]}`)
	}))
	defer server.Close()
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	job := &Job{Type: JobTypeCobrowseTask, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_example:node:node-1", Payload: map[string]any{
		"goal": "return a name", "session_id": "fixture-session", "model": "fixture", "passcode": testNodePasscode,
		"output_schema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []string{"name"}},
	}}
	h := &CobrowseTaskHandler{browser: &fixtureTaskBrowser{url: "https://example.test/"}, orgID: "example", nodeID: "node-1",
		desktopEnabled: func() bool { return true }, passcode: jobs.ShellGate{State: passcodeState(true)},
		engines: func(context.Context) []status.LocalEngine {
			return []status.LocalEngine{{Name: "fixture", Port: port, Models: []string{"fixture"}}}
		},
	}
	result, err := h.Execute(context.Background(), job, nil)
	if err != nil || result.Output["status"] != "done" {
		t.Fatalf("trusted model task = %+v, %v", result, err)
	}
	h.engines = func(context.Context) []status.LocalEngine { return nil }
	if _, err := h.Execute(context.Background(), job, nil); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("task used an undiscovered model: %v", err)
	}
}

func (b *fixtureTaskBrowser) Start(context.Context, string) (string, error) {
	return "fixture-session", nil
}
func (b *fixtureTaskBrowser) Snapshot(context.Context, string) (cobrowsetask.Snapshot, error) {
	if b.failSnapshot {
		return cobrowsetask.Snapshot{}, errors.New("private page text")
	}
	return cobrowsetask.Snapshot{URL: b.url, Title: "People", Text: "Ada engineer"}, nil
}
func (b *fixtureTaskBrowser) Stop(_ context.Context, id string) error { b.stopped = id; return nil }
func (b *fixtureTaskBrowser) Navigate(_ context.Context, _, url string) error {
	b.url = url
	return nil
}
func (b *fixtureTaskBrowser) Extract(context.Context, string, string) (string, error) {
	return "Ada", nil
}
func (b *fixtureTaskBrowser) Scroll(context.Context, string, float64) error { return nil }

type fixtureTaskModel struct{ calls int }

func (m *fixtureTaskModel) Next(context.Context, cobrowsetask.StepRequest) ([]byte, int, error) {
	m.calls++
	if m.calls == 1 {
		return []byte(`{"action":"navigate","url":"https://example.test/ada"}`), 4, nil
	}
	return []byte(`{"action":"done","result":{"name":"Ada"}}`), 5, nil
}

func TestRegisteredCobrowseTaskRunsReadOnlyFixture(t *testing.T) {
	var desktop bool
	var registered *CobrowseTaskHandler
	for _, handler := range CreateLegacyHandlersWithOpts(LegacyHandlerOpts{
		DesktopEnabled: func() bool { return desktop }, DesktopPasscodeState: passcodeState(true),
	}) {
		if task, ok := handler.(*CobrowseTaskHandler); ok {
			registered = task
		}
	}
	if registered == nil || registered.CanHandle(JobTypeCobrowseTask) {
		t.Fatal("COBROWSE_TASK was missing or advertised while Desktop was disabled")
	}
	desktop = true
	if !registered.CanHandle(JobTypeCobrowseTask) {
		t.Fatal("COBROWSE_TASK was not advertised after Desktop was enabled")
	}
	model := &fixtureTaskModel{}
	registered.browser = &fixtureTaskBrowser{url: "https://example.test/"}
	registered.model = model
	registered.orgID, registered.nodeID = "example", "node-1"
	handler := registered
	job := &Job{Type: JobTypeCobrowseTask, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_example:node:node-1", Payload: map[string]any{
		"goal": "return the person's name", "start_url": "https://example.test/", "model": "fixture", "passcode": testNodePasscode,
		"output_schema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []string{"name"}},
	}}
	result, err := handler.Execute(context.Background(), job, nil)
	if err != nil || result.Status != JobStatusSuccess || result.Output["status"] != "done" || model.calls != 2 {
		t.Fatalf("job result = %+v, error = %v", result, err)
	}
	if job.Payload["passcode"] != testNodePasscode {
		t.Fatal("authorization mutated the delivered payload")
	}
	desktop = false
	if handler.CanHandle(JobTypeCobrowseTask) {
		t.Fatal("task remained advertised after Desktop was revoked")
	}
	if _, err := handler.Execute(context.Background(), job, nil); err == nil || model.calls != 2 {
		t.Fatal("revoked task reached the model")
	}
	desktop = true
	delete(job.Payload, "passcode")
	if _, err := handler.Execute(context.Background(), job, nil); !isPasscodeRefusal(err) || model.calls != 2 {
		t.Fatalf("task without passcode reached model: %v", err)
	}
	job.Payload["passcode"] = testNodePasscode
	if retained, changed := jobprivacy.Retained(JobTypeCobrowseTask, job.Payload); !changed || len(retained) != 0 {
		t.Fatal("task goal or schema survived retained job privacy")
	}
	job.SourceQueue = "jobs:v1:shell:org_example:node:node-2"
	if _, err := handler.Execute(context.Background(), job, nil); err == nil {
		t.Fatal("task accepted a different node's stream")
	}
	job.SourceQueue = "jobs:v1:shell:org_example:node:node-1"
	job.Payload["mode"] = "write"
	if _, err := handler.Execute(context.Background(), job, nil); err == nil {
		t.Fatal("task silently accepted a write mode request")
	}
	job.Payload["mode"] = "read_only"
	job.Payload["endpoint"] = "http://127.0.0.1:9999"
	if _, err := handler.Execute(context.Background(), job, nil); err == nil || !strings.Contains(err.Error(), "controlled by this node") {
		t.Fatalf("job-selected loopback endpoint was accepted: %v", err)
	}
	delete(job.Payload, "endpoint")
	failedBrowser := &fixtureTaskBrowser{url: "https://example.test/", failSnapshot: true}
	handler.browser = failedBrowser
	if _, err := handler.Execute(context.Background(), job, nil); err == nil || failedBrowser.stopped != "fixture-session" {
		t.Fatalf("failed task leaked its new session: stopped=%q, err=%v", failedBrowser.stopped, err)
	}
}

func TestCobrowseTaskFailsClosedWithoutLiveDesktopAndPasscode(t *testing.T) {
	job := &Job{Type: JobTypeCobrowseTask, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_example:node:node-1", Payload: map[string]any{
		"goal": "read a page", "session_id": "fixture-session", "passcode": testNodePasscode,
	}}
	for _, tc := range []struct {
		name   string
		opts   LegacyHandlerOpts
		reason string
	}{
		{"unwired", LegacyHandlerOpts{}, "desktop_disabled"},
		{"setup posture", LegacyHandlerOpts{SetupPostureEnabled: func() bool { return true }}, "desktop_disabled"},
		{"missing state", LegacyHandlerOpts{DesktopEnabled: func() bool { return true }}, jobs.ReasonPasscodeUnavailable},
		{"unconfigured", LegacyHandlerOpts{DesktopEnabled: func() bool { return true }, DesktopPasscodeState: passcodeState(false)}, jobs.ReasonPasscodeNotSet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.CobrowseRecoveryOrgID = "example"
			tc.opts.CobrowseRecoveryNodeID = "node-1"
			var task *CobrowseTaskHandler
			for _, handler := range CreateLegacyHandlersWithOpts(tc.opts) {
				if candidate, ok := handler.(*CobrowseTaskHandler); ok {
					task = candidate
				}
			}
			if task == nil {
				t.Fatal("task handler was not registered")
			}
			if got := task.CanHandle(JobTypeCobrowseTask); got != (tc.reason != "desktop_disabled") {
				t.Fatalf("advertised = %v", got)
			}
			result, err := task.Execute(context.Background(), job, nil)
			var refusal *jobs.ShellRefusal
			if !errors.As(err, &refusal) || refusal.Reason != tc.reason || result == nil || result.Status != JobStatusFailure {
				t.Fatalf("result = %+v, refusal = %v, want %s", result, err, tc.reason)
			}
		})
	}
}

func TestCobrowseTaskWrongStreamDoesNotCheckPasscode(t *testing.T) {
	state := passcodeState(true)
	for _, tc := range []struct {
		name, source, queue string
	}{
		{"other node", "redis-api", "jobs:v1:shell:org_example:node:other"},
		{"shared source", "api", "jobs:v1:shell:org_example:node:node-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateCalls := 0
			throttle := &jobs.PasscodeThrottle{MaxFailures: 1, Window: time.Minute, Cooldown: time.Minute}
			h := &CobrowseTaskHandler{
				orgID: "example", nodeID: "node-1", desktopEnabled: func() bool { return true },
				passcode: jobs.ShellGate{State: func() (jobs.PasscodeState, error) {
					stateCalls++
					return state()
				}, Throttle: throttle},
			}
			job := &Job{Type: JobTypeCobrowseTask, Source: tc.source, SourceQueue: tc.queue,
				Payload: map[string]any{"passcode": "wrong"}}
			if _, err := h.Execute(context.Background(), job, nil); err == nil || !strings.Contains(err.Error(), "own job stream") {
				t.Fatalf("wrong-stream refusal = %v", err)
			}
			if stateCalls != 0 || throttle.Throttled() {
				t.Fatalf("wrong-stream job checked passcode: state calls=%d, throttled=%v", stateCalls, throttle.Throttled())
			}
			if reason := jobs.ShellGateReason(h.passcode, testNodePasscode); reason != "" {
				t.Fatalf("wrong-stream job affected the valid passcode: %s", reason)
			}
		})
	}
}
