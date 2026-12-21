package workspaceproxy

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var pinnedWorkspaceImage = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[0-9a-fA-F]{64}$`)

func TestPinnedWorkspaceImage(t *testing.T) {
	for _, tc := range []struct {
		image string
		valid bool
	}{
		{"registry.example/workspace@sha256:" + strings.Repeat("a", 64), true},
		{"registry.example/workspace:latest", false},
		{"registry.example/workspace@sha256:", false},
		{"registry.example/workspace@sha256:xyz", false},
		{"-bad@sha256:" + strings.Repeat("a", 64), false},
	} {
		if got := pinnedWorkspaceImage.MatchString(tc.image); got != tc.valid {
			t.Errorf("image %q: valid=%v, want %v", tc.image, got, tc.valid)
		}
	}
}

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
	if !pinnedWorkspaceImage.MatchString(image) || binary == "" || !filepath.IsAbs(binary) {
		t.Fatal("a pinned image and absolute static Citadel binary are required")
	}
	if os.Getuid() <= 0 || os.Getgid() <= 0 {
		t.Fatal("runtime fixture requires a non-root UID and GID")
	}
	if _, err := os.Stat(binary); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath(engine); err != nil {
		t.Fatal(err)
	}
	if engine == "podman" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		rootless, err := exec.CommandContext(ctx, "podman", "info", "--format", "{{.Host.Security.Rootless}}").Output()
		if err != nil || strings.TrimSpace(string(rootless)) != "true" {
			t.Fatalf("Podman runtime fixture requires rootless Podman: %v", err)
		}
	}

	guard, err := StartNodeGuard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(guard.Close)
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
	args := []string{"run", "--rm", "--name", name, "--network", "none", "--user", uid + ":" + gid,
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only"}
	if engine == "podman" {
		args = append(args, "--userns=keep-id")
	}
	args = append(args,
		"--mount", "type=bind,src="+guard.Directory()+",dst=/run/workspace,readonly",
		"--mount", "type=bind,src="+binary+",dst=/run/citadel,readonly",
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
