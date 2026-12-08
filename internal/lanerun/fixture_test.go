package lanerun

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// supportedRegistry returns the embedded registry with claude marked supported,
// re-parsed so the registry's own supported rule is exercised. It is the only
// override: the shipped registry has no supported entry yet and its project
// config switch is still VERIFY, so the fixture marks that one not_applicable.
func supportedRegistry(t *testing.T) *harnessregistry.Registry {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(harnessregistry.EmbeddedJSON(), &m); err != nil {
		t.Fatal(err)
	}
	for _, h := range m["harnesses"].([]any) {
		e := h.(map[string]any)
		if e["id"] != "claude" {
			continue
		}
		e["gateway"].(map[string]any)["status"] = "supported"
		e["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "not_applicable"}
		// Observed signals with synthetic patterns, so the end-to-end fixtures can
		// produce each registry-signalled outcome.
		e["signals"] = map[string]any{
			"throttle":      map[string]any{"source": "observed", "stderr_patterns": []any{"synthetic rate limit"}},
			"auth":          map[string]any{"source": "observed", "stderr_patterns": []any{"synthetic bad credential"}},
			"model_missing": map[string]any{"source": "observed", "stderr_patterns": []any{"synthetic no model"}},
			"crash":         map[string]any{"source": "observed", "exit_codes": []any{70}},
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := harnessregistry.Parse(raw)
	if err != nil {
		t.Fatalf("supported fixture does not parse: %v", err)
	}
	return reg
}

func claudeEntry(t *testing.T) *harnessregistry.Entry {
	t.Helper()
	e, ok := supportedRegistry(t).Lookup("claude")
	if !ok {
		t.Fatal("no claude entry")
	}
	return e
}

// withApprovalRow installs a synthetic approval-mode row for the test.
func withApprovalRow(t *testing.T, id string, args ...string) {
	t.Helper()
	old, had := approvalArgs[id]
	approvalArgs[id] = args
	t.Cleanup(func() {
		if had {
			approvalArgs[id] = old
		} else {
			delete(approvalArgs, id)
		}
	})
}

const goodProfileYAML = `version: 1
profiles:
  - name: lane-a
    class: quarantined
    harness: claude
    model: synthetic-model-1
    credential_ref: lane-a-key
    private_repo: false
    keep_repo_instructions: false
    protected_paths:
      - ".github/**"
      - go.mod
      - "**/*.sum"
    caps:
      max_wall_seconds: 600
      max_log_bytes: 1048576
      max_worktree_bytes: 104857600
      max_patch_bytes: 65536
      max_report_bytes: 16384
      max_changed_files: 20
    repo:
      toolchain: go
      size_cap_bytes: 104857600
      offline: true
`

func mustProfile(t *testing.T) Profile {
	t.Helper()
	set, err := ParseProfiles([]byte(goodProfileYAML), supportedRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	p, err := set.Lookup("lane-a")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// yamlWith replaces one line of the good profile.
func yamlWith(t *testing.T, old, repl string) []byte {
	t.Helper()
	if !strings.Contains(goodProfileYAML, old) {
		t.Fatalf("fixture has no %q", old)
	}
	return []byte(strings.Replace(goodProfileYAML, old, repl, 1))
}

func shippedRegistry(t *testing.T) *harnessregistry.Registry {
	t.Helper()
	r, err := harnessregistry.Default()
	if err != nil {
		t.Fatal(err)
	}
	return r
}
