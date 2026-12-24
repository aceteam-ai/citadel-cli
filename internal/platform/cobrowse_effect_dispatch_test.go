package platform_test

import (
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// Every job action that sends browser input must pass the effect guard gate,
// with no target_id, no page tracking and no approval in the payload. A new
// input action left out of the gate reaches the page and fails here.
func TestInputJobsRefuseBeforeInputWhenGuardIsUnarmed(t *testing.T) {
	f := platform.NewFillFixture(t)
	h := jobs.NewCobrowseSessionHandlerWithManager(f.Manager)
	if f.Manager.SessionTargetsEnabled(f.ID) {
		t.Fatal("fixture must be untracked")
	}
	f.RequestUnarmedEffectGuard(t)
	actions := map[string]map[string]string{
		"navigate": {"url": "https://example.com/"},
		"click":    {"selector": "#a"},
		"type":     {"selector": "#a", "text": "x"},
		"select":   {"selector": "#a", "value": "x"},
		"key":      {"key": "Enter"},
		"scroll":   {"delta_y": "10"},
		"fill":     {"fields": `[{"selector":"#a","value":"x"}]`},
	}
	for action, payload := range actions {
		for _, approval := range []string{"", "effect_guard", "human"} {
			t.Run(action+"/"+approval, func(t *testing.T) {
				p := map[string]string{"action": action, "session_id": f.ID}
				for k, v := range payload {
					p[k] = v
				}
				if approval != "" {
					p["approval"] = approval
				}
				dials := f.Dials()
				_, err := h.Execute(jobs.JobContext{LogFn: func(string, string) {}}, &nexus.Job{ID: "j", Type: "COBROWSE_SESSION", Payload: p})
				if !errors.Is(err, platform.ErrEffectGuardUnavailable) {
					t.Fatalf("err = %v, want effect_guard_unavailable", err)
				}
				if f.Dials() != dials {
					t.Fatal("the job connected to the page before the refusal")
				}
			})
		}
	}
}
