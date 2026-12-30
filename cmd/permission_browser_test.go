package cmd

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

func TestPermissionBrowserCommand(t *testing.T) {
	dir := t.TempDir()
	p := config.DefaultPermissions()
	p.CobrowsePublicOnly = true
	p.SetupPosture = config.SetupPostureCobrowseOnly
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	var audit bytes.Buffer
	old := log.Writer()
	log.SetOutput(&audit)
	defer log.SetOutput(old)
	for _, arg := range []string{"on", "off"} {
		cmd := newPermissionBrowserCommand(func() string { return dir })
		cmd.SetArgs([]string{arg})
		cmd.SetOut(&bytes.Buffer{})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		got := config.LoadPermissions(dir)
		if got.Browser != (arg == "on") || got.Desktop || !got.CobrowsePublicOnly || got.SetupPosture != p.SetupPosture {
			t.Fatalf("policy = %+v", got)
		}
		if !strings.Contains(audit.String(), "[permission] audit browser="+arg+" actor=human via=cli") {
			t.Fatalf("audit = %s", audit.String())
		}
	}
	for _, policy := range []string{"browser: [broken", "browser: true\n"} {
		if err := os.WriteFile(filepath.Join(dir, "permissions.yaml"), []byte(policy), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := newPermissionBrowserCommand(func() string { return dir })
		arg := "on"
		if policy == "browser: true\n" {
			arg = "invalid"
		}
		cmd.SetArgs([]string{arg})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		if err := cmd.Execute(); err == nil {
			t.Fatal("invalid policy/input accepted")
		}
		got, err := os.ReadFile(filepath.Join(dir, "permissions.yaml"))
		if err != nil || string(got) != policy {
			t.Fatal("invalid request rewrote policy")
		}
	}
}

func TestBrowserControlCenterToggle(t *testing.T) {
	dir := t.TempDir()
	if err := toggleNodePermission(dir, "Browser", true); err != nil {
		t.Fatal(err)
	}
	p := config.LoadPermissions(dir)
	if !p.Browser || p.Desktop {
		t.Fatalf("policy = %+v", p)
	}
	f := &fakeSurfaces{connected: true}
	state, err := ccApplyPermissionToggle(f.ops(), "Browser", true)
	if err != nil || state != ccApplyLive || len(f.calls) != 0 {
		t.Fatalf("apply = %q %v %v", state, err, f.calls)
	}
}

func TestBrowserHeartbeatSeparatesDesiredAndAppliedPermission(t *testing.T) {
	applied := config.DefaultPermissions()
	desired := *applied
	desired.Browser = true
	state := permissionsToHeartbeatWithApplied(&desired, applied)
	if !state.Browser || state.Desktop || state.Applied == nil || state.Applied.Browser {
		t.Fatalf("heartbeat = %+v", state)
	}
	desired.Browser = false
	applied.Browser = true
	state = permissionsToHeartbeatWithApplied(&desired, applied)
	if state.Browser || !state.Applied.Browser {
		t.Fatal("desired and applied permissions were conflated")
	}
}

func TestBrowserStartupPasscodeWarning(t *testing.T) {
	p := config.DefaultPermissions()
	p.Browser = true
	if got := sensitiveCapabilityPasscodeWarning(p); !strings.Contains(got, "Browser") {
		t.Fatalf("missing Browser passcode reminder: %q", got)
	}
	p.SetupPosture = config.SetupPostureCobrowseOnly
	if got := sensitiveCapabilityPasscodeWarning(p); got != "" {
		t.Fatalf("setup session does not need a passcode: %q", got)
	}
}
