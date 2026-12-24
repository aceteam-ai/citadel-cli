//go:build linux

package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

type fixturePageModel struct {
	t       *testing.T
	baseURL string
	step    int
}

func (m *fixturePageModel) Next(_ context.Context, req cobrowsetask.StepRequest) ([]byte, int, error) {
	m.t.Helper()
	paths := []string{"/", "/ada", "/grace", "/linus"}
	if m.step >= len(paths) || req.Snapshot.URL != m.baseURL+paths[m.step] {
		return nil, 0, fmt.Errorf("unexpected page at step %d: %q", m.step, req.Snapshot.URL)
	}
	if m.step == 0 {
		if len(req.Snapshot.Links) != 3 {
			return nil, 0, fmt.Errorf("search page has %d profile links", len(req.Snapshot.Links))
		}
	} else if !strings.Contains(req.Snapshot.Text, "Degree:") || !strings.Contains(req.Snapshot.Text, "Mutuals:") {
		return nil, 0, fmt.Errorf("profile text was not visible at step %d", m.step)
	}
	m.step++
	if m.step == len(paths) {
		return []byte(`{"action":"done","result":{"people":[{"name":"Ada","degree":"BSc","mutuals":2},{"name":"Grace","degree":"MSc","mutuals":3},{"name":"Linus","degree":"PhD","mutuals":4}]}}`), 7, nil
	}
	return []byte(fmt.Sprintf(`{"action":"navigate","url":%q}`, m.baseURL+paths[m.step])), 5, nil
}

// TestCobrowseRealBrowserTaskFixture exercises the worker, browser snapshot,
// navigation, local-model seam, and result schema on static fixture pages.
func TestCobrowseRealBrowserTaskFixture(t *testing.T) {
	if os.Getenv("CITADEL_REAL_BROWSER_TESTS") != "1" {
		t.Skip("real-browser fixture is opt-in")
	}
	if !platform.ChromiumAvailable() || !platform.XvfbAvailable() {
		t.Fatal("real-browser fixture requested without Chromium and Xvfb")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<title>Search</title><a href="/ada">Ada</a><a href="/grace">Grace</a><a href="/linus">Linus</a>`)
		case "/ada", "/grace", "/linus":
			name := strings.TrimPrefix(r.URL.Path, "/")
			fmt.Fprintf(w, `<title>%s</title><h1>%s</h1><p>Degree: BSc</p><p>Mutuals: 2</p>`, name, name)
		case "/sensitive":
			fmt.Fprint(w, `<h1>Private</h1><input type="text" autocomplete="one-time-code">`)
		case "/frame":
			fmt.Fprint(w, `<h1>Frame</h1><iframe srcdoc="<input type='password'>"></iframe>`)
		case "/shadow":
			fmt.Fprint(w, `<h1>Shadow</h1><div id="host"></div><script>const r=document.getElementById('host').attachShadow({mode:'closed'});r.innerHTML='<input type="password">';</script>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	manager := platform.NewCobrowseSessionManager(t.TempDir(), 1)
	defer manager.StopAll()
	model := &fixturePageModel{t: t, baseURL: server.URL}
	handler := &CobrowseTaskHandler{browser: taskSessionBrowser{manager: manager}, model: model, orgID: "example", nodeID: "node-1",
		desktopEnabled: func() bool { return true }, passcode: jobs.ShellGate{State: passcodeState(true)}}
	job := &Job{Type: JobTypeCobrowseTask, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_example:node:node-1", Payload: map[string]any{
		"goal": "return names, degrees, and mutuals", "start_url": server.URL + "/", "model": "fixture", "passcode": testNodePasscode,
		"output_schema": map[string]any{"type": "object", "properties": map[string]any{"people": map[string]any{"type": "array", "minItems": 3}}, "required": []string{"people"}},
	}}
	result, err := handler.Execute(context.Background(), job, nil)
	if err != nil || result.Status != JobStatusSuccess || result.Output["status"] != "done" || model.step != 4 {
		t.Fatalf("task result = %+v, error = %v, model steps = %d", result, err, model.step)
	}
	id, _ := result.Output["session_id"].(string)
	if text, err := manager.TaskExtract(context.Background(), id, "h1"); err != nil || text != "linus" {
		t.Fatalf("isolated visible extraction = %q, %v", text, err)
	}
	for _, path := range []string{"/sensitive", "/frame", "/shadow"} {
		if _, err := manager.Navigate(id, server.URL+path); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.TaskSnapshot(context.Background(), id); !errors.Is(err, cobrowsetask.ErrNeedsHuman) {
			t.Fatalf("%s did not require human control: %v", path, err)
		}
	}
}
