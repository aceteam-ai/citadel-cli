package jobs

import (
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

func TestParseEffectSites(t *testing.T) {
	valid, err := parseEffectSites(`["https://example.com","http://example.org"]`)
	if err != nil || len(valid) != 2 {
		t.Fatalf("valid sites: %v, %v", valid, err)
	}
	for _, raw := range []string{
		``, `[]`, `["https://example.com/path"]`, `["https://example.com:443"]`,
		`["https://sub.example.com"]`, `["https://example.com?secret=x"]`,
		`["javascript:alert(1)"]`, `["https://user@example.com"]`,
	} {
		if _, err := parseEffectSites(raw); err == nil {
			t.Errorf("accepted site list %q", raw)
		}
	}
}

func TestEffectGuardStartPayloadRefusedBeforeLaunch(t *testing.T) {
	h := NewCobrowseSessionHandler()
	for _, payload := range []map[string]string{
		{"action": "start", "url": "https://example.com", "effect_guard": "unknown"},
		{"action": "start", "url": "https://example.com", "granted_sites": `["https://example.com"]`},
		{"action": "start", "url": "https://example.com", "effect_guard": "held_effects_v1", "granted_sites": `[]`},
	} {
		if _, err := h.Execute(JobContext{}, &nexus.Job{Type: "COBROWSE_SESSION", Payload: payload}); err == nil {
			t.Fatalf("accepted invalid start: %v", payload)
		}
	}
}

func TestEffectDecisionRejectsMalformedPayload(t *testing.T) {
	ordinary := NewCobrowseSessionHandler()
	if _, err := ordinary.Execute(JobContext{}, &nexus.Job{Type: "COBROWSE_SESSION", Payload: map[string]string{"action": "effect_decision", "decision": "allow"}}); err == nil {
		t.Fatal("ordinary agent action accepted an effect decision")
	}
	h := &CobrowseEffectDecisionHandler{NodeID: "node", OrgID: "org"}
	if _, err := h.Execute(JobContext{}, &nexus.Job{Type: CobrowseEffectDecisionJob, SourceQueue: "jobs:v1:shell:org_org", Payload: map[string]string{"session_id": "s", "effect_id": "e", "decision": "allow"}}); err == nil {
		t.Fatal("effect decision accepted an unbound stream")
	}
	for _, payload := range []map[string]string{
		{},
		{"session_id": "s", "effect_id": "e", "decision": "maybe"},
		{"session_id": "s", "decision": "allow"},
	} {
		_, err := h.Execute(JobContext{}, &nexus.Job{Type: CobrowseEffectDecisionJob, SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: payload})
		if err == nil || !strings.Contains(err.Error(), "effect decision requires") {
			t.Fatalf("malformed decision: %v", err)
		}
	}
}
