package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
)

func TestWorkspaceDiskLimit(t *testing.T) {
	for value, want := range map[string]uint64{"": 100 << 30, "1g": 1 << 30, "250G": 250 << 30} {
		if got, err := workspaceDiskLimit(map[string]string{"WORKSPACE_DISK": value}); err != nil || got != want {
			t.Errorf("%q = %d, %v; want %d", value, got, err, want)
		}
	}
	for _, value := range []string{"0g", "-1g", "10", "10m", "1.5g", "unlimited", "999999g", " 1g", "1g,x"} {
		if _, err := workspaceDiskLimit(map[string]string{"WORKSPACE_DISK": value}); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestDecideWorkspaceDisk(t *testing.T) {
	const reason = "quota size requested but no quota support"
	docker := catalog.ContainerRuntime{EngineBin: "docker"}
	noQuota := func(_ context.Context, _ catalog.ContainerRuntime, options map[string]string) error {
		if len(options) > 0 {
			return errors.New(reason)
		}
		return nil
	}
	works := func(context.Context, catalog.ContainerRuntime, map[string]string) error { return nil }
	down := func(context.Context, catalog.ContainerRuntime, map[string]string) error {
		return errors.New("engine is down")
	}
	capped := workspaceDisk{limitBytes: 5 << 30, seccompProfile: "/p.json"}
	for _, tc := range []struct {
		name    string
		probe   workspaceVolumeProbe
		optIn   bool
		want    workspaceDisk
		wantErr []string
	}{
		{"enforceable", works, false, capped, nil},
		{"opt-in never removes an enforceable cap", works, true, capped, nil},
		{"unenforceable is refused with the reason", noQuota, false, workspaceDisk{}, []string{reason, "5 GiB", "pquota", "workspace-uncapped-disk enable"}},
		{"unenforceable with opt-in", noQuota, true, workspaceDisk{uncapped: true}, nil},
		{"an engine outage is not a missing quota", down, true, workspaceDisk{}, []string{"engine is down"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decideWorkspaceDisk(context.Background(), docker, 5<<30, "/p.json", tc.optIn, tc.probe)
			if got != tc.want || (err != nil) != (tc.wantErr != nil) {
				t.Fatalf("got %+v, %v", got, err)
			}
			for _, part := range tc.wantErr {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q lacks %q", err, part)
				}
			}
		})
	}
}

func TestWorkspaceComposeRefusesUndecidedDiskAndHonorsUncapped(t *testing.T) {
	docker := catalog.ContainerRuntime{EngineBin: "docker"}
	for _, disk := range []workspaceDisk{
		{}, {limitBytes: 1 << 30}, {seccompProfile: "/p"}, {limitBytes: 1 << 30, seccompProfile: "p"},
		{limitBytes: 1 << 30, seccompProfile: "/p", uncapped: true},
	} {
		if _, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage), nil, docker, workspaceTestVolume, disk); err == nil {
			t.Errorf("accepted %+v", disk)
		}
	}
	data, err := workspaceCompose(workspaceCatalogFixture(workspaceTestImage), nil, docker, workspaceTestVolume, workspaceDisk{uncapped: true})
	if err != nil || strings.Contains(string(data), "driver_opts") || strings.Contains(string(data), "seccomp") {
		t.Fatalf("uncapped compose: %v, %s", err, data)
	}
}

func TestWorkspaceInstallRefusesUnenforceableDiskBeforeNodeMutation(t *testing.T) {
	configDir := writeManifestWithServices(t, nil)
	compose := filepath.Join(t.TempDir(), "compose.yml")
	if err := os.WriteFile(compose, workspaceCatalogFixture(workspaceTestImage), 0600); err != nil {
		t.Fatal(err)
	}
	ops := &liveModuleOps{
		log: func(string, ...any) {},
		resolveWorkspace: func() (*catalog.ResolvedCatalogService, error) {
			return &catalog.ResolvedCatalogService{SourceName: catalog.DefaultSourceName, Manifest: &catalog.ServiceManifest{Name: workspaceModuleName}, ComposePath: compose}, nil
		},
		probeWorkspaceVolume: func(_ context.Context, _ catalog.ContainerRuntime, options map[string]string) error {
			return errors.New("no quota support")
		},
		startFn: func(string, string) error { t.Error("workspace started"); return nil },
	}
	// The assignment cannot opt in for the owner.
	err := ops.Install(context.Background(), reconcile.ModuleAssignment{Source: workspaceModuleName, Config: map[string]string{
		"WORKSPACE_DISK": "5g", "WORKSPACE_UNCAPPED_DISK": "true", "workspace_uncapped_disk": "true",
	}})
	if err == nil || !strings.Contains(err.Error(), "no quota support") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(workspaceSeccompPath(configDir)); !os.IsNotExist(err) {
		t.Fatalf("refused install wrote node files: %v", err)
	}
}

// evalIoctl applies the allow rules the way the kernel filter does.
func evalIoctl(rules []seccompArg, command uint64) bool {
	for _, rule := range rules {
		if command&rule.Value == rule.ValueTwo {
			return true
		}
	}
	return false
}

func TestAllowIoctlsExceptIsExact(t *testing.T) {
	rules := allowIoctlsExcept(workspaceDeniedIoctls)
	denied := map[uint32]bool{}
	for _, command := range workspaceDeniedIoctls {
		denied[command] = true
	}
	for _, command := range workspaceDeniedIoctls {
		for _, high := range []uint64{0, 1 << 32, 0xffffffff << 32} {
			if evalIoctl(rules, high|uint64(command)) {
				t.Errorf("denied ioctl %#x allowed with high bits %#x", command, high)
			}
		}
		for i := 0; i < 32; i++ {
			for j := i; j < 32; j++ {
				near := command ^ 1<<i ^ 1<<j
				if i == j {
					near = command ^ 1<<i
				}
				if !denied[near] && !evalIoctl(rules, uint64(near)) {
					t.Errorf("unrelated ioctl %#x refused", near)
				}
			}
		}
	}
	for _, command := range []uint64{0, 0x5401, 0x801c581f, 0xffffffff} {
		if !evalIoctl(rules, command) {
			t.Errorf("unrelated ioctl %#x refused", command)
		}
	}
}

func TestWorkspaceSeccompProfileNarrowsTheEngineDefault(t *testing.T) {
	data, err := workspaceSeccompProfile()
	if err != nil {
		t.Fatal(err)
	}
	var profile struct {
		DefaultAction string `json:"defaultAction"`
		Syscalls      []struct {
			Names    []string       `json:"names"`
			Action   string         `json:"action"`
			Args     []seccompArg   `json:"args"`
			Includes map[string]any `json:"includes"`
		} `json:"syscalls"`
	}
	if err := json.Unmarshal(data, &profile); err != nil {
		t.Fatal(err)
	}
	if profile.DefaultAction != "SCMP_ACT_ERRNO" {
		t.Fatalf("default action = %q", profile.DefaultAction)
	}
	var ioctls []seccompArg
	for _, rule := range profile.Syscalls {
		for _, name := range rule.Names {
			switch name {
			case "ioctl":
				if len(rule.Args) != 1 {
					t.Fatal("unconditional ioctl rule")
				}
				ioctls = append(ioctls, rule.Args[0])
			case "unshare", "chroot":
				if len(rule.Includes) == 0 {
					t.Errorf("%s allowed without a capability", name)
				}
			case "file_setattr":
				t.Error("file_setattr can change the quota project")
			}
		}
	}
	if !reflect.DeepEqual(ioctls, allowIoctlsExcept(workspaceDeniedIoctls)) {
		t.Fatalf("ioctl rules = %v", ioctls)
	}
}

func TestPermissionWorkspaceUncappedDiskIsLocalAndSurvivesStaleSaves(t *testing.T) {
	dir := t.TempDir()
	if workspaceUncappedAllowed(dir) {
		t.Fatal("opt-in is on by default")
	}
	stale := config.LoadPermissions(dir)
	cmd := newPermissionWorkspaceUncappedDiskCommand(func() string { return dir })
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"enable"})
	if err := cmd.Execute(); err != nil || !workspaceUncappedAllowed(dir) {
		t.Fatalf("enable: %v", err)
	}
	if err := savePermissionsChecked(dir, stale); err != nil || !workspaceUncappedAllowed(dir) {
		t.Fatalf("stale save changed the setting: %v", err)
	}
	cmd.SetArgs([]string{"disable"})
	if err := cmd.Execute(); err != nil || workspaceUncappedAllowed(dir) {
		t.Fatalf("disable: %v", err)
	}
}

func TestFormatWorkspaceUsage(t *testing.T) {
	uncapped, capped := "citadel-gpu-workspace_"+workspaceTestVolume, "citadel-gpu-workspace-8899aabbccddeeff"
	got := formatWorkspaceUsage(strings.Join([]string{uncapped, capped, "other_data", "evil-" + workspaceTestVolume}, "\n"),
		"VOLUME NAME   LINKS  SIZE\n"+uncapped+"   1   1.074GB\nother_data   0   5MB\n")
	want := uncapped + "\t1.074GB\n" + capped + "\tsize not reported by the engine (disk limit set)\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := formatWorkspaceUsage("other_data\n", ""); !strings.Contains(got, "No GPU workspace") {
		t.Fatalf("got %q", got)
	}
}
