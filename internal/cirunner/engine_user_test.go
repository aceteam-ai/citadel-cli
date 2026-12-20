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
	cmd, err := e.command(context.Background(), "ps", "--all")
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(cmd.Args, " ")
	for _, want := range []string{"systemd-run", "--scope", "--slice=user-990.slice", "--uid=990", "--gid=991", "--setenv=HOME=/var/lib/citadel-ci", "--setenv=XDG_RUNTIME_DIR=/run/user/990", "podman ps --all"} {
		if !strings.Contains(args, want) {
			t.Errorf("job command missing %q: %s", want, args)
		}
	}
	if strings.Contains(args, "--pipe") || strings.Contains(args, "--pty") {
		t.Fatalf("scope cannot use systemd-run pipe or pty flags: %s", args)
	}
	if cmd.WaitDelay <= 0 {
		t.Fatal("job command must bound inherited output pipe waits")
	}
}
