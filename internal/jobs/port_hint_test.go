package jobs

import (
	"strings"
	"testing"
)

// TestServiceStartComposeFailure_AppendsPortOwnerHint pins the SERVICE_START
// half of aceteam-ai/citadel-cli#1782: a compose publish that collided on a host
// port carries the port-owner hint, so the operator is told which container
// holds the port and whether citadel manages it.
func TestServiceStartComposeFailure_AppendsPortOwnerHint(t *testing.T) {
	prev := composePortConflictHintFn
	t.Cleanup(func() { composePortConflictHintFn = prev })

	var gotEngine, gotConfigDir string
	composePortConflictHintFn = func(engineBin, output, configDir string) string {
		gotEngine, gotConfigDir = engineBin, configDir
		return "  port 8207 is held by container \"citadel-meeting\" (unmanaged: not a citadel service on this node)\n" +
			"  to free it: podman stop citadel-meeting && podman rm citadel-meeting"
	}

	output := "Error response from daemon: failed to bind host port 127.0.0.1:8207/tcp: address already in use"
	err := serviceStartComposeFailure("podman", output, "/node")
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	for _, want := range []string{
		"docker compose up failed:",
		"address already in use",
		`"citadel-meeting"`,
		"unmanaged",
		"podman stop citadel-meeting",
		"podman rm citadel-meeting",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
	if gotEngine != "podman" || gotConfigDir != "/node" {
		t.Errorf("hint lookup got engine=%q configDir=%q, want podman /node", gotEngine, gotConfigDir)
	}
}

// TestServiceStartComposeFailure_NoHintForUnrelatedFailure keeps the hint
// strictly additive: a non-port failure keeps the original single-line error.
func TestServiceStartComposeFailure_NoHintForUnrelatedFailure(t *testing.T) {
	err := serviceStartComposeFailure("docker", "Error response from daemon: pull access denied", t.TempDir())
	if err == nil {
		t.Fatal("expected an error")
	}
	if got := err.Error(); got != "docker compose up failed: Error response from daemon: pull access denied" {
		t.Errorf("unrelated failure changed shape: %q", got)
	}
}

// TestComposePortConflictHint_IgnoresNonPortErrors pins the "is this even a
// collision?" gate of composePortConflictHint without a live container engine:
// a non-collision output never reaches the runtime lookup.
func TestComposePortConflictHint_IgnoresNonPortErrors(t *testing.T) {
	if hint := composePortConflictHint("docker", "Error: something else broke", t.TempDir()); hint != "" {
		t.Errorf("expected no hint for a non-port error, got %q", hint)
	}
}
