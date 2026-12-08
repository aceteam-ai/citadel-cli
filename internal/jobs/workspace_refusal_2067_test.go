// Tests for the #2067 fail-closed workspace guard: citadel compose-up paths
// must REFUSE to run compose when the node workspace cannot be resolved, so a
// workspace-binding compose (meeting's ${CITADEL_WORKSPACE:-...} default)
// never falls back to the home default of whoever runs compose.
package jobs

import (
	"path/filepath"
	"testing"
)

// TestComposeEnvForEngineStartRefusesEmptyWorkspace pins the SERVICE_START
// compose-up env builder: an unresolved workspace is a hard start failure, not
// a silent fall-through to a compose default.
func TestComposeEnvForEngineStartRefusesEmptyWorkspace(t *testing.T) {
	h := &ServiceHandler{ConfigDir: t.TempDir()}
	if _, err := h.composeEnvForEngineStart("ollama", "", nil, nil, nil, nil); err == nil {
		t.Fatal("empty WorkspaceDir must refuse compose up (#2067)")
	}
	h.WorkspaceDir = t.TempDir()
	if _, err := h.composeEnvForEngineStart("ollama", "", nil, nil, nil, nil); err != nil {
		t.Fatalf("resolved WorkspaceDir must not be refused: %v", err)
	}
}

// TestConfigHandlerRefuseEmptyWorkspaceForComposeUp pins the APPLY_DEVICE_CONFIG
// start guard with the same contract.
func TestConfigHandlerRefuseEmptyWorkspaceForComposeUp(t *testing.T) {
	h := NewConfigHandler(t.TempDir())
	if err := h.refuseEmptyWorkspaceForComposeUp("meeting"); err == nil {
		t.Fatal("empty WorkspaceDir must refuse compose up (#2067)")
	}
	h.WorkspaceDir = t.TempDir()
	if err := h.refuseEmptyWorkspaceForComposeUp("meeting"); err != nil {
		t.Fatalf("resolved WorkspaceDir must not be refused: %v", err)
	}
}

// TestLlamaCppComposeWorkspaceRefusal pins the llamacpp model-swap workspace
// resolution: the env value wins, the home default applies when set, and an
// unresolved workspace (no env, no home) is a hard refusal -- never a silent
// fall-through to a compose default (#2067).
func TestLlamaCppComposeWorkspaceRefusal(t *testing.T) {
	t.Setenv("CITADEL_WORKSPACE", "")
	if _, err := llamacppComposeWorkspace("model.gguf", ""); err == nil {
		t.Fatal("no CITADEL_WORKSPACE and no home must refuse the model-swap compose up (#2067)")
	}
	got, err := llamacppComposeWorkspace("model.gguf", "/home/operator")
	if err != nil || got != filepath.Join("/home/operator", "citadel-node", "workspace") {
		t.Fatalf("home default: got %q, err %v", got, err)
	}
	t.Setenv("CITADEL_WORKSPACE", "/ws/explicit")
	if got, err := llamacppComposeWorkspace("model.gguf", "/home/operator"); err != nil || got != "/ws/explicit" {
		t.Fatalf("explicit env must win: got %q, err %v", got, err)
	}
}
