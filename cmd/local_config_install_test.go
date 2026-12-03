package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func writeTestExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func copilotCommand(t *testing.T, env harnessEnv) string {
	t.Helper()
	h, _ := findHarness("copilot")
	b, err := os.ReadFile(h.path(env))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		MCPServers map[string]struct {
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.MCPServers[localServerName].Command
}

func TestStandardInstallPathUsesWindowsLocalAppData(t *testing.T) {
	root := t.TempDir()
	want := filepath.Join(root, "Citadel", "citadel.exe")
	if got := standardInstallPaths("windows", root, t.TempDir()); len(got) != 1 || got[0] != want {
		t.Fatalf("windows install paths = %v, want %s", got, want)
	}
	if got := preferredInstallPath("windows", root, t.TempDir()); got != want {
		t.Fatalf("default install path = %s, want %s", got, want)
	}
	writeTestExecutable(t, want)
	if got := preferredInstallPath("windows", root, t.TempDir()); got != want {
		t.Fatalf("existing install path = %s, want %s", got, want)
	}
	if !sameExecutablePath(strings.ToUpper(want), want, "windows") {
		t.Fatal("Windows install paths must compare case-insensitively")
	}
}

func TestLocalConfigPrefersInstalledCopy(t *testing.T) {
	home := t.TempDir()
	installed := filepath.Join(t.TempDir(), "citadel")
	writeTestExecutable(t, installed)
	running := filepath.Join(home, "Downloads", "citadel_v2.242.0_linux_amd64", "citadel")
	writeTestExecutable(t, running)
	env := harnessEnv{goos: "linux", home: home, installedExe: installed}

	var out bytes.Buffer
	if err := runLocalConfig("copilot", running, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := copilotCommand(t, env); got != installed {
		t.Fatalf("entry command = %q, want the installed copy %q", got, installed)
	}
	for _, want := range []string{"installed", installed} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not say the installed path was used (%q):\n%s", want, out.String())
		}
	}
}

func TestLocalConfigWarnsWhenNoInstalledCopy(t *testing.T) {
	home := t.TempDir()
	running := filepath.Join(home, "Downloads", "citadel_v2.242.0_linux_amd64", "citadel")
	writeTestExecutable(t, running)
	installed := filepath.Join(t.TempDir(), "missing", "citadel")
	env := harnessEnv{goos: "linux", home: home, installedExe: installed}

	var out bytes.Buffer
	if err := runLocalConfig("copilot", running, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := copilotCommand(t, env); got != running {
		t.Fatalf("entry command = %q, want the running binary %q", got, running)
	}
	if !strings.Contains(out.String(), "Updates will not reach") {
		t.Fatalf("output must warn that updates will not reach the entry:\n%s", out.String())
	}
}

func TestLocalConfigDoesNotWarnForInstalledBinary(t *testing.T) {
	home := t.TempDir()
	installed := filepath.Join(home, "bin", "citadel")
	writeTestExecutable(t, installed)
	env := harnessEnv{goos: "linux", home: home, installedExe: installed}

	var out bytes.Buffer
	if err := runLocalConfig("copilot", installed, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := copilotCommand(t, env); got != installed {
		t.Fatalf("entry command = %q, want %q", got, installed)
	}
	for _, unwanted := range []string{"Updates will not reach", "not the install location"} {
		if strings.Contains(out.String(), unwanted) {
			t.Fatalf("installed binary must not warn %q:\n%s", unwanted, out.String())
		}
	}
}

func TestLocalConfigWindowsFallbackIsNotManagedWhenLocalAppDataDiffers(t *testing.T) {
	home := t.TempDir()
	localAppData := t.TempDir()
	installed := filepath.Join(localAppData, "Citadel", "citadel.exe")
	fallback := filepath.Join(home, "AppData", "Local", "Citadel", "citadel.exe")
	writeTestExecutable(t, installed)
	writeTestExecutable(t, fallback)
	env := harnessEnv{goos: "windows", home: home, localAppData: localAppData, installedExe: installed}

	got, note := localConfigExecutable(fallback, env)
	if got != installed || !strings.Contains(note, "installed copy") {
		t.Fatalf("stale fallback selected: path=%q note=%q", got, note)
	}
}

func detectCopilot(env harnessEnv, bins harnessBinaries) harnessConfigStatus {
	for _, st := range detectHarnessConfigsWith(env, bins) {
		if st.Harness == "copilot" {
			return st
		}
	}
	return harnessConfigStatus{}
}

func TestDetectHarnessFlagsForeignAndOlderBinary(t *testing.T) {
	home := t.TempDir()
	installed := filepath.Join(home, "install", "citadel")
	running := filepath.Join(home, "run", "citadel")
	foreign := filepath.Join(home, "Downloads", "citadel_v2.242.0_linux_amd64", "citadel")
	for _, p := range []string{installed, running, foreign} {
		writeTestExecutable(t, p)
	}
	env := harnessEnv{goos: "linux", home: home, installedExe: installed}
	h, _ := findHarness("copilot")
	if err := os.MkdirAll(filepath.Dir(h.path(env)), 0o700); err != nil {
		t.Fatal(err)
	}
	bins := harnessBinaries{
		goos: "linux", running: running, installed: installed, version: "v2.0.0",
		readVersion: func(string) (string, error) { return "v2.0.0", nil },
	}

	if err := os.WriteFile(h.path(env), []byte(renderBlock(h, foreign)), 0o600); err != nil {
		t.Fatal(err)
	}
	st := detectCopilot(env, bins)
	if !st.Points || !strings.Contains(st.Warning, "not this Citadel") {
		t.Fatalf("foreign binary must be flagged: %+v", st)
	}

	if err := os.WriteFile(h.path(env), []byte(renderBlock(h, installed)), 0o600); err != nil {
		t.Fatal(err)
	}
	bins.readVersion = func(string) (string, error) { return "v1.0.0", nil }
	st = detectCopilot(env, bins)
	if !st.Points || !strings.Contains(st.Warning, "older") || !strings.Contains(st.Warning, "v1.0.0") {
		t.Fatalf("an older installed binary must be flagged: %+v", st)
	}

	bins.readVersion = func(string) (string, error) { return "v2.0.0", nil }
	if st = detectCopilot(env, bins); st.Warning != "" {
		t.Fatalf("the current installed binary must not warn: %+v", st)
	}
}

func TestLocalDoctorFlagsHarnessWarning(t *testing.T) {
	base := localDoctorDeps{
		goos:     "windows",
		runner:   "headless",
		discover: func() (platform.BrowserInfo, error) { return platform.BrowserInfo{Path: "x", Kind: "edge"}, nil },
		bindTest: func() error { return nil },
		vault:    func() (bool, error) { return false, nil },
		owner:    func() error { return nil },
		audit:    func() (localaudit.VerifyResult, error) { return localaudit.VerifyResult{}, nil },
		harnesses: []harnessConfigStatus{{
			Harness: "copilot", Path: "mcp-config.json", Found: true, Points: true,
			Command: "C:\\Downloads\\citadel.exe",
			Warning: "runs C:\\Downloads\\citadel.exe, which is not this Citadel or the installed copy",
		}},
	}
	var out bytes.Buffer
	if err := runLocalDoctor(base, &out); err != nil {
		t.Fatalf("a stale harness entry is a note, not a failure: %v\n%s", err, out.String())
	}
	for _, want := range []string{"[note] Harness", "not this Citadel", "local config copilot --write"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("doctor output missing %q:\n%s", want, out.String())
		}
	}
}
