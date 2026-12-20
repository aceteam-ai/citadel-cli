package cirunner

import (
	"context"
	"strings"
	"testing"
)

func TestPodmanEngineForUserDropsCredentials(t *testing.T) {
	e, ok := NewPodmanEngineForUser(PodmanRuntime(), 990, 991, "/var/lib/citadel-ci").(podmanEngine)
	if !ok {
		t.Fatal("unexpected engine type")
	}
	cmd := e.command(context.Background(), "ps", "--all")
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil ||
		cmd.SysProcAttr.Credential.Uid != 990 || cmd.SysProcAttr.Credential.Gid != 991 {
		t.Fatalf("Podman command did not drop to the job account: %+v", cmd.SysProcAttr)
	}
	env := strings.Join(cmd.Env, "\n")
	if !strings.Contains(env, "HOME=/var/lib/citadel-ci") || !strings.Contains(env, "XDG_RUNTIME_DIR=/run/user/990") {
		t.Fatalf("Podman command does not point to the job account runtime")
	}
}
