package platform_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// One COBROWSE_SESSION job fills a whole form: one Execute, one page
// connection, every field typed once, and no value in the output.
func TestFillDispatchIsOneJobForAMultiFieldForm(t *testing.T) {
	const secret = "SYNTHETIC-DISPATCH-FILL-SECRET-2554"
	f := platform.NewFillFixture(t)
	h := jobs.NewCobrowseSessionHandlerWithManager(f.Manager)
	fields, _ := json.Marshal([]map[string]any{
		{"selector": "#name", "value": secret},
		{"selector": "#country", "option_label": secret},
		{"selector": "#terms", "checked": true},
		{"selector": "#notes", "value": secret, "clear": false},
	})
	var logged []string
	ctx := jobs.JobContext{LogFn: func(level, msg string) {
		logged = append(logged, level+" "+msg)
	}}
	dials := f.Dials()
	out, err := h.Execute(ctx, &nexus.Job{ID: "fill-job", Type: "COBROWSE_SESSION", Payload: map[string]string{
		"action": "fill", "session_id": f.ID, "fields": string(fields), "timeout_ms": "30000",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Dials() - dials; got != 1 {
		t.Fatalf("dials = %d", got)
	}
	if got := strings.Count(f.Steps(), "insert"); got != 2 {
		t.Fatalf("inserts = %d (%s)", got, f.Steps())
	}
	if strings.Contains(string(out), secret) || strings.Contains(strings.Join(logged, "\n"), secret) {
		t.Fatal("a field value reached the result or the log")
	}
	var result map[string]any
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	if result["outcome"] != "filled" || result["filled_count"] != float64(4) || result["total_count"] != float64(4) || result["done"] != true {
		t.Fatalf("result = %s", out)
	}
	if result["batch_fill"] != platform.BatchFillV1 {
		t.Fatalf("batch_fill = %v", result["batch_fill"])
	}
	items, _ := result["results"].([]any)
	if len(items) != 4 {
		t.Fatalf("results = %v", result["results"])
	}
	kinds := []string{"text", "select", "checkbox", "text"}
	for i, item := range items {
		r := item.(map[string]any)
		if r["index"] != float64(i) || r["kind"] != kinds[i] || r["status"] != "filled" {
			t.Fatalf("field %d = %v", i, r)
		}
		if _, ok := r["selector"]; ok {
			t.Fatalf("field %d echoes its selector: %v", i, r)
		}
	}
}

// target_id on a session without page tracking is refused, not ignored.
func TestFillDispatchRefusesTargetIDOnAnUntrackedSession(t *testing.T) {
	f := platform.NewFillFixture(t)
	h := jobs.NewCobrowseSessionHandlerWithManager(f.Manager)
	_, err := h.Execute(jobs.JobContext{}, &nexus.Job{ID: "fill-job", Type: "COBROWSE_SESSION", Payload: map[string]string{
		"action": "fill", "session_id": f.ID, "target_id": "p1", "fields": `[{"selector":"#a","checked":true}]`,
	}})
	if err == nil {
		t.Fatal("target_id was ignored")
	}
	if f.Steps() != "" {
		t.Fatalf("steps = %s", f.Steps())
	}
}
