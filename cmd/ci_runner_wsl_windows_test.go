//go:build windows

package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
)

var ciAcceptanceImage = regexp.MustCompile(`^[a-z0-9._/-]+@sha256:[a-f0-9]{64}$`)

// TestCIWSLHostAcceptance is opt-in because it imports and removes a dedicated
// WSL2 distro. Run it only on a disposable Windows 11 Home test installation.
func TestCIWSLHostAcceptance(t *testing.T) {
	if os.Getenv("CITADEL_CI_WSL_HOST_ACCEPTANCE") != "1" {
		t.Skip("set CITADEL_CI_WSL_HOST_ACCEPTANCE=1 on a disposable Windows test installation")
	}
	required := func(key string) string {
		t.Helper()
		value := os.Getenv(key)
		if value == "" {
			t.Fatalf("%s is required", key)
		}
		return value
	}
	image := required("CITADEL_CI_WSL_POSTGRES_IMAGE")
	if !ciAcceptanceImage.MatchString(image) {
		t.Fatal("Postgres image must have a pinned sha256 digest")
	}
	p := cirunner.WSLProvision{
		Rootfs:     required("CITADEL_CI_WSL_ROOTFS"),
		Checksums:  required("CITADEL_CI_WSL_CHECKSUMS"),
		Signature:  required("CITADEL_CI_WSL_SIGNATURE"),
		ReleaseTag: required("CITADEL_CI_WSL_RELEASE_TAG"),
	}
	installDir, err := ciWSLInstallDir()
	if err != nil {
		t.Fatal(err)
	}
	p.InstallDir = installDir
	runner := hostWSL{}
	list, err := runner.Run("--list", "--verbose")
	if err != nil {
		t.Fatalf("list WSL distributions: %v", err)
	}
	distros, err := cirunner.WSLDistributions(list)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := distros[cirunner.CIDistro]; exists {
		t.Fatal("dedicated CI distro already exists; refusing to replace it")
	}
	if err := cirunner.ProvisionWSL(runner, p); err != nil {
		t.Fatalf("provision WSL2: %v", err)
	}
	h := &cirunner.WSLHost{
		Runner: runner, InstallDir: installDir,
		ImageDir:        filepath.Join(filepath.Dir(installDir), "image"),
		StartSupervisor: startCIWSLSupervisor,
		Egress:          refreshCIWSLEgress,
	}
	t.Cleanup(func() {
		if err := h.Remove(context.Background()); err != nil {
			t.Errorf("remove test CI distro: %v", err)
			return
		}
		if err := h.ForgetImage(); err != nil {
			t.Errorf("remove retained test image: %v", err)
		}
	})
	if err := h.RetainImage(p); err != nil {
		t.Fatalf("retain verified image: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := h.Reimage(ctx, "acceptance"); err != nil {
		t.Fatalf("start confined supervisor: %v", err)
	}
	if !h.SupervisorAlive() {
		t.Fatal("WSL2 supervisor did not stay running")
	}

	const service = "citadel-ci-acceptance-db"
	if _, err := runCIWSLDocker(ctx, "run", "--pull=never", "-d", "--name", service,
		"--network=none", "-e", "POSTGRES_HOST_AUTH_METHOD=trust", image); err != nil {
		t.Fatalf("start job service container: %v", err)
	}
	ready := false
	for attempt := 0; attempt < 30 && ctx.Err() == nil; attempt++ {
		if _, err := runCIWSLDocker(ctx, "exec", service, "pg_isready", "-U", "postgres"); err == nil {
			ready = true
			break
		}
		time.Sleep(time.Second)
	}
	if !ready {
		t.Fatal("job service did not accept docker exec readiness check")
	}

	// With no active slots, retire_all runs the same in-distro account reset
	// used after a job. The service container must disappear before another arm.
	response, err := cirunner.Call(ctx, cirunner.WSLHandoffSocket, cirunner.Request{Op: cirunner.OpRetireAll})
	if err != nil || !response.OK {
		t.Fatalf("reset CI account: %v (%s)", err, response.Error)
	}
	if _, err := runCIWSLDocker(ctx, "info"); err != nil {
		t.Fatalf("container engine unavailable after reset: %v", err)
	}
	if _, err := runCIWSLDocker(ctx, "container", "inspect", service); err == nil {
		t.Fatal("service container survived the account reset")
	}
}

func runCIWSLDocker(ctx context.Context, args ...string) (string, error) {
	argv := append([]string{"-d", cirunner.CIDistro, "-u", "citadel-ci", "--exec", "docker"}, args...)
	output, err := exec.CommandContext(ctx, "wsl.exe", argv...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}
