//go:build linux

package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCIRunnerUnitsVerifyWithSystemd(t *testing.T) {
	requireCmdNativeOptIn(t, "TestCIRunnerUnitsVerifyWithSystemd")
	verify, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze is not installed")
	}
	dir := t.TempDir()
	units := map[string]string{
		ciRunnerUnitName:   renderCIRunnerUnit(ciUnitSpec{Binary: "/bin/true", CIUID: "990", CIHome: "/var/lib/citadel-ci", WorkerUser: "nobody", MaxSlots: 1}),
		ciFirewallUnitName: renderCIFirewallUnit("/bin/true", "990"),
	}
	var paths []string
	for name, content := range units {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	out, err := exec.Command(verify, append([]string{"verify"}, paths...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("systemd rejected CI units: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "Unknown key") {
		t.Fatalf("systemd ignored a CI unit key: %s", out)
	}
}
