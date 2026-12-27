package apps

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// createRunner turns Install's "docker run -d" into "docker create", so the
// engine produces exactly the container an interrupted install leaves behind:
// created with the full host shape, never started.
type createRunner struct{ ExecRunner }

func (r createRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name == "docker" && len(args) >= 2 && args[0] == "run" && args[1] == "-d" {
		args = append([]string{"create"}, args[2:]...)
	}
	return r.ExecRunner.Run(ctx, name, args...)
}

// TestNativeAcceptancePendingWebUIRealShape checks the recovery shape rules
// against what a real engine reports for the container Install creates. It
// runs only when CITADEL_WEBUI_NATIVE_ACCEPTANCE=1, on Linux, with docker. It
// refuses to run if a container already holds the web UI name, and removes
// only the container it created. CITADEL_WEBUI_NATIVE_IMAGE picks a small,
// already-pulled image (default busybox); the image's own command never runs.
func TestNativeAcceptancePendingWebUIRealShape(t *testing.T) {
	if os.Getenv("CITADEL_WEBUI_NATIVE_ACCEPTANCE") != "1" {
		t.Skip("set CITADEL_WEBUI_NATIVE_ACCEPTANCE=1 to run against a real engine")
	}
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	image := os.Getenv("CITADEL_WEBUI_NATIVE_IMAGE")
	if image == "" {
		image = "docker.io/library/busybox:latest"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	runner := ExecRunner{}
	name := ContainerName(webUIName)
	if output, err := runner.Run(ctx, "docker", "inspect", "--format", "{{.Id}}", name); err == nil || !ContainerAbsent(output, err) {
		t.Fatalf("a container named %s exists or the engine is unavailable; refusing to touch it: %v", name, err)
	}
	present, err := imagePresent(ctx, runner, image)
	if err != nil || !present {
		t.Fatalf("image %s must already be pulled: %v", image, err)
	}

	state := pendingWebUIState(t)
	attempt, err := NewPendingAttempt()
	if err != nil {
		t.Fatal(err)
	}
	installed, _ := state.Get(webUIName)
	installed.Image = image
	installed.PendingAttempt = attempt
	state.Set(installed)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	dataDir, _ := AppDataDir(webUIName)
	if err := os.MkdirAll(dataDir+"/data", 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := PendingWebUIManifest(attempt)
	manifest.Image = image
	id, err := Install(ctx, createRunner{}, manifest, installed.HostPort, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if output, err := runner.Run(context.Background(), "docker", "inspect", "--format", "{{.Id}}", name); err == nil && strings.HasPrefix(output, id) {
			_, _ = runner.Run(context.Background(), "docker", "rm", "-f", name)
		}
	})

	current, exists, err := inspectPendingWebUI(ctx, runner)
	if err != nil || !exists {
		t.Fatalf("real inspect = %v, exists=%v", err, exists)
	}
	if !hostWebUIShape(current, installed, dataDir) {
		t.Fatalf("real created container does not match the host shape rules: %+v", current)
	}

	notice, err := RecoverPendingWebUI(ctx, runner, state, PendingRecoveryOptions{Native: true})
	if err != nil || notice != AdoptedStoppedNotice {
		t.Fatalf("real adoption = %q, %v", notice, err)
	}
	if got, _ := state.Get(webUIName); got.ContainerID != id {
		t.Fatalf("adopted %q, created %q", got.ContainerID, id)
	}
}
