//go:build windows

package cmd

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
)

func ciWindowsTestOps(t *testing.T) *liveModuleOps {
	t.Helper()
	useCmdFixtureHome(t, t.TempDir())
	writeLockfile(t, nil)
	prev := ciProvisionStateFn
	ciProvisionStateFn = func() cirunner.ProvisionState { return cirunner.ProvisionState{Status: cirunner.ProvisionReady} }
	t.Cleanup(func() { ciProvisionStateFn = prev })
	o := newTestModuleOps(nil)
	o.resolveSource = func(catalog.Source) (*catalog.ServiceManifest, string, *catalog.ResolvedModule, error) {
		t.Fatal("the native ci-runner module must never resolve through the catalog")
		return nil, "", nil, errors.New("unreachable")
	}
	return o
}

func TestCIRunnerModuleInstallsOnWindows(t *testing.T) {
	o := ciWindowsTestOps(t)
	cfg := map[string]string{"policy_version": "1", "policy": `{"role":"runner","enabled":true,"pools":["arc-runner-set"],"max_jobs":1,"site":"test","repos":["example/project"]}`}
	if err := o.Install(context.Background(), reconcile.ModuleAssignment{Source: cirunner.ModuleName, Config: cfg}); err != nil {
		t.Fatalf("install on Windows: %v", err)
	}
	e, ok, err := ciLockEntry()
	if err != nil || !ok || e.ManagedBy != reconcile.ManagedByDesiredState {
		t.Fatalf("lock entry = %+v ok=%v err=%v", e, ok, err)
	}
	if err := o.Uninstall(context.Background(), cirunner.ModuleName); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := ciLockEntry(); ok {
		t.Fatal("uninstall kept the module record")
	}
}

func TestCIRunnerWindowsSlotsAreLinuxContainers(t *testing.T) {
	// Slots run in the WSL2 distro, so the heartbeat and job facts keep the
	// Linux container contract.
	osName, arch := runnerPlatform()
	if osName != "Linux" || !slices.Contains([]string{"X64", "ARM64"}, arch) {
		t.Fatalf("runner platform = %s/%s", osName, arch)
	}
}

func TestCIRunnerWindowsWiresDistroLifecycle(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	reimage, remove := ciRuntimeHooks()
	if reimage == nil || remove == nil {
		t.Fatal("the Windows controller must re-import and remove the CI distro")
	}
	args := ciWSLSupervisorArgs()
	if !slices.Equal(args[:4], []string{"-d", cirunner.CIDistro, "-u", "root"}) || args[len(args)-1] != "serve" {
		t.Fatalf("supervisor args = %v", args)
	}
}
