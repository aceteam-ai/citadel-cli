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

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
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
		"goal": "return a name", "session_id": "fixture-session", "model": "fixture",
		"output_schema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []string{"name"}},
	}}
	h := &CobrowseTaskHandler{browser: &fixtureTaskBrowser{url: "https://example.test/"}, orgID: "example", nodeID: "node-1",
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

type fixtureTaskModel struct{ calls int }

func (m *fixtureTaskModel) Next(context.Context, cobrowsetask.StepRequest) ([]byte, int, error) {
	m.calls++
	if m.calls == 1 {
		return []byte(`{"action":"navigate","url":"https://example.test/ada"}`), 4, nil
	}
	return []byte(`{"action":"done","result":{"name":"Ada"}}`), 5, nil
}

func TestRegisteredCobrowseTaskRunsReadOnlyFixture(t *testing.T) {
	var registered bool
	for _, handler := range CreateLegacyHandlersWithOpts(LegacyHandlerOpts{}) {
		if handler.CanHandle(JobTypeCobrowseTask) {
			registered = true
			break
		}
	}
	if !registered {
		t.Fatal("COBROWSE_TASK is not registered")
	}
	model := &fixtureTaskModel{}
	handler := &CobrowseTaskHandler{browser: &fixtureTaskBrowser{url: "https://example.test/"}, model: model, orgID: "example", nodeID: "node-1"}
	job := &Job{Type: JobTypeCobrowseTask, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_example:node:node-1", Payload: map[string]any{
		"goal": "return the person's name", "start_url": "https://example.test/", "model": "fixture",
		"output_schema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []string{"name"}},
	}}
	result, err := handler.Execute(context.Background(), job, nil)
	if err != nil || result.Status != JobStatusSuccess || result.Output["status"] != "done" || model.calls != 2 {
		t.Fatalf("job result = %+v, error = %v", result, err)
	}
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
