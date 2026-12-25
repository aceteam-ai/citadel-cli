package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

// A Podman that cannot take the seccomp profile must be found out here, before
// any teardown: its volume accepts the cap, and only the container fails.
func TestDecideWorkspaceDiskNeedsPodmanInlineSeccomp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake engine is a shell script")
	}
	capped := workspaceDisk{limitBytes: 5 << 30, seccompProfile: "/p.json"}
	uncapped := workspaceDisk{uncapped: true}
	const quotaRefused = "quota size requested but no quota support"
	for _, tc := range []struct {
		name, info string
		volume     string
		capped     bool
		reasons    []string
	}{
		{name: "4.9.3", info: "echo 4.9.3", reasons: []string{"this engine is 4.9.3"}},
		{name: "6.1.4", info: "echo 6.1.4", reasons: []string{"this engine is 6.1.4"}},
		{name: "6.2.0 prerelease", info: "echo 6.2.0-rc1", reasons: []string{"6.2.0-rc1"}},
		{name: "6.2.0", info: "echo 6.2.0", capped: true},
		{name: "6.2.1", info: "echo 6.2.1; echo warning >&2", capped: true},
		{name: "6.10.0", info: "echo 6.10.0", capped: true},
		{name: "7.0.0", info: "echo 7.0.0", capped: true},
		{name: "no version", info: "true", reasons: []string{"could not be read"}},
		{name: "unknown version", info: "echo unknown", reasons: []string{"could not be read"}},
		{name: "failed query", info: "echo 6.2.1; exit 1", reasons: []string{"could not be read"}},
		{name: "old and no quota", info: "echo 5.4.0", volume: "case \"$*\" in *size=*) echo '" + quotaRefused + "' >&2; exit 1;; esac",
			reasons: []string{quotaRefused, "this engine is 5.4.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			script := "#!/bin/sh\ncase \"$1\" in\ninfo) " + tc.info + ";;\nvolume) true; " + tc.volume + "\n;;\n*) exit 2;;\nesac\n"
			if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			podman := catalog.ContainerRuntime{EngineBin: "podman"}
			decide := func(optIn bool) (workspaceDisk, error) {
				return decideWorkspaceDisk(context.Background(), podman, 5<<30, "/p.json", optIn, probeWorkspaceVolume)
			}
			if tc.capped {
				for _, optIn := range []bool{false, true} {
					if got, err := decide(optIn); err != nil || got != capped {
						t.Errorf("opt-in %v: got %+v, %v; want the cap", optIn, got, err)
					}
				}
				return
			}
			if got, err := decide(true); err != nil || got != uncapped {
				t.Errorf("opt-in: got %+v, %v; want uncapped", got, err)
			}
			got, err := decide(false)
			if err == nil || got != (workspaceDisk{}) {
				t.Fatalf("got %+v, %v; want a refusal", got, err)
			}
			for _, part := range append(tc.reasons, "Use Podman 6.2.0 or newer", "workspace-uncapped-disk enable") {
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
