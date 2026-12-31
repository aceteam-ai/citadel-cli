package platform

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// powerShellRun is one interpreter the Windows installer verifier test runs
// under, with the edition the interpreter itself reported.
type powerShellRun struct {
	exe     string
	edition string
}

// installerPowerShellEditions are the editions the Windows installer must
// verify under: Windows PowerShell 5.1 (Desktop) and PowerShell 7 (Core).
var installerPowerShellEditions = []string{"Desktop", "Core"}

// powerShellEditionsRequired reports whether a missing edition fails the test
// rather than skipping it. GitHub Actions sets GITHUB_ACTIONS itself, so the
// requirement holds even when a workflow's own environment lines are removed.
func powerShellEditionsRequired(getenv func(string) string) bool {
	return getenv("GITHUB_ACTIONS") == "true" || getenv("CITADEL_REQUIRE_POWERSHELL") != ""
}

// selectPowerShells finds an interpreter for each installer edition. The
// edition comes from asking each interpreter, never from its file name: a
// local "powershell" can be an alias for PowerShell 7.
func selectPowerShells(required bool, lookPath func(string) (string, error), probe func(string) (string, error)) ([]powerShellRun, error) {
	byEdition := map[string]string{}
	for _, name := range []string{"powershell.exe", "pwsh.exe"} {
		exe, err := lookPath(name)
		if err != nil {
			continue
		}
		edition, err := probe(exe)
		if err != nil {
			if required {
				return nil, fmt.Errorf("cannot read the edition of %s: %w", exe, err)
			}
			continue
		}
		if _, seen := byEdition[edition]; !seen {
			byEdition[edition] = exe
		}
	}
	var runs []powerShellRun
	var missing []string
	for _, edition := range installerPowerShellEditions {
		if exe, ok := byEdition[edition]; ok {
			runs = append(runs, powerShellRun{exe: exe, edition: edition})
		} else {
			missing = append(missing, edition)
		}
	}
	if required && len(missing) > 0 {
		return nil, fmt.Errorf("required PowerShell edition is missing: %s", strings.Join(missing, ", "))
	}
	return runs, nil
}

func TestSelectPowerShellsRequiresBothEditionsInActions(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	if !powerShellEditionsRequired(env(map[string]string{"GITHUB_ACTIONS": "true"})) {
		t.Fatal("an unset selector in GitHub Actions must still require both editions")
	}
	if !powerShellEditionsRequired(env(map[string]string{"CITADEL_REQUIRE_POWERSHELL": "both"})) {
		t.Fatal("an explicit selector must require both editions")
	}
	if powerShellEditionsRequired(env(nil)) {
		t.Fatal("a local run without a selector should not require both editions")
	}

	onlyDesktop := func(name string) (string, error) {
		if name == "powershell.exe" {
			return filepath.Join("bin", name), nil
		}
		return "", errors.New("not found")
	}
	desktop := func(string) (string, error) { return "Desktop", nil }
	if _, err := selectPowerShells(true, onlyDesktop, desktop); err == nil || !strings.Contains(err.Error(), "Core") {
		t.Fatalf("missing PowerShell 7 not refused: %v", err)
	}
	runs, err := selectPowerShells(false, onlyDesktop, desktop)
	if err != nil || len(runs) != 1 || runs[0].edition != "Desktop" {
		t.Fatalf("optional run: %v %v", runs, err)
	}
}

func TestSelectPowerShellsDetectsAliasEdition(t *testing.T) {
	both := func(name string) (string, error) { return filepath.Join("bin", name), nil }
	core := func(string) (string, error) { return "Core", nil }
	runs, err := selectPowerShells(false, both, core)
	if err != nil {
		t.Fatal(err)
	}
	want := []powerShellRun{{exe: filepath.Join("bin", "powershell.exe"), edition: "Core"}}
	if !reflect.DeepEqual(runs, want) {
		t.Fatalf("an aliased powershell must count once as Core: %v", runs)
	}
	if _, err := selectPowerShells(true, both, core); err == nil || !strings.Contains(err.Error(), "Desktop") {
		t.Fatalf("an alias must not stand in for Windows PowerShell: %v", err)
	}

	byName := func(exe string) (string, error) {
		if strings.Contains(exe, "pwsh") {
			return "Core", nil
		}
		return "Desktop", nil
	}
	runs, err = selectPowerShells(true, both, byName)
	if err != nil || len(runs) != 2 || runs[0].edition != "Desktop" || runs[1].edition != "Core" {
		t.Fatalf("both editions: %v %v", runs, err)
	}
	broken := func(string) (string, error) { return "", errors.New("exit status 1") }
	if _, err := selectPowerShells(true, both, broken); err == nil {
		t.Fatal("an unreadable edition must fail a required run")
	}
}
