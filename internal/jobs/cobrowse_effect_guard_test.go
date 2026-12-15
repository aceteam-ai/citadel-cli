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

// No job reaches a held effect: an agent action cannot claim to be the human's
// decision, and there is no separate decision job type. The viewer stream is
// the only caller (TestOnlyTheViewerStreamDecidesEffects in cobrowsestream).
func TestNoJobResolvesHeldEffect(t *testing.T) {
	ordinary := NewCobrowseSessionHandler()
	for _, action := range []string{"effect_decision", "decide_effect", "approve_effect"} {
		payload := map[string]string{"action": action, "session_id": "s", "effect_id": strings.Repeat("a", 32), "decision": "allow"}
		if _, err := ordinary.Execute(JobContext{}, &nexus.Job{Type: "COBROWSE_SESSION", Payload: payload}); err == nil {
			t.Fatalf("agent action %q resolved an effect", action)
		}
	}
}
