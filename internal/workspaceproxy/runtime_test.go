package workspaceproxy

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This opt-in fixture verifies that an unprivileged helper inside a networkless
// container can reach an owner-only node socket. The release gate remains held
// until the helper's canary arrives through that socket.
func TestRuntimeSocketCanary(t *testing.T) {
	engine := os.Getenv("WORKSPACE_PROXY_RUNTIME_ENGINE")
	if engine == "" {
		t.Skip("set WORKSPACE_PROXY_RUNTIME_ENGINE to docker or podman")
	}
	if engine != "docker" && engine != "podman" {
		t.Fatalf("unsupported runtime %q", engine)
	}
	image := os.Getenv("WORKSPACE_PROXY_RUNTIME_IMAGE")
	binary := os.Getenv("WORKSPACE_PROXY_BINARY")
	if image == "" || binary == "" || !filepath.IsAbs(binary) {
		t.Fatal("a pinned image and absolute static Citadel binary are required")
	}
	if _, err := os.Stat(binary); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath(engine); err != nil {
		t.Fatal(err)
	}

	guard, err := StartNodeGuard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	info, err := os.Stat(guard.Directory())
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("guard directory lost owner-only mode: %v, %v", info, err)
	}
	info, err = os.Lstat(guard.Socket())
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("guard socket lost owner-only mode: %v, %v", info, err)
	}
	if err := guard.ReleaseAfterCanary(); err == nil {
		t.Fatal("guard released before container canary")
	}

	uid := strconv.Itoa(os.Getuid())
	gid := strconv.Itoa(os.Getgid())
	name := fmt.Sprintf("workspace-proxy-fixture-%d", time.Now().UnixNano())
	args := []string{"run", "--rm", "--name", name, "--network", "none", "--user", uid + ":" + gid}
	if engine == "podman" {
		args = append(args, "--userns=keep-id")
	}
	args = append(args,
		"--volume", guard.Directory()+":/run/workspace:ro",
		"--volume", binary+":/run/citadel:ro",
		"--entrypoint", "/run/citadel", image,
		"workspace-proxy-shim", "/run/workspace/egress.sock", guard.CanaryURL(),
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, engine, args...)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		cancel()
		cleanupCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = exec.CommandContext(cleanupCtx, engine, "rm", "-f", name).Run()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	})
	deadline := time.After(30 * time.Second)
	for !guard.CanarySeen() {
		select {
		case <-done:
			t.Fatalf("%s helper exited before canary: %v: %s", engine, waitErr, strings.TrimSpace(output.String()))
		case <-deadline:
			t.Fatalf("%s helper did not reach owner-only socket", engine)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := guard.ReleaseAfterCanary(); err != nil {
		t.Fatal(err)
	}
}
