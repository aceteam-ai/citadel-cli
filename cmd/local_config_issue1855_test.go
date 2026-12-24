package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// issue1855BuildCitadel compiles a real Citadel binary so tests can read its
// version through a symlink with the production version reader.
func issue1855BuildCitadel(t *testing.T, out, version string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-mod=readonly", "-modcacherw", "-buildvcs=false", "-o", out,
		"-ldflags", "-s -w -X github.com/aceteam-ai/citadel-cli/cmd.version="+version, "./cmd/citadel")
	cmd.Dir = ".."
	cmd.Env = issue1855BuildEnv(os.Environ())
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build citadel fixture %s: %v\n%s", version, err, data)
	}
}

// issue1855InitialHome is HOME as the test binary started, before TestMain
// points HOME at its fixture tree. Package variables initialize first.
var issue1855InitialHome = os.Getenv("HOME")

// issue1855BuildEnv keeps the nested go build's module and build caches out of
// the cmd fixture home. A module cache written there is read-only and makes
// TestMain's fixture cleanup fail. -modcacherw is the second guard.
func issue1855BuildEnv(environ []string) []string {
	if issue1855InitialHome == "" {
		return environ
	}
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		if !strings.HasPrefix(kv, "HOME=") {
			out = append(out, kv)
		}
	}
	return append(out, "HOME="+issue1855InitialHome)
}

func issue1855WriteExe(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func issue1855Versions(versions map[string]string) func(string) (string, error) {
	return func(path string) (string, error) {
		if v, ok := versions[filepath.Clean(path)]; ok {
			return v, nil
		}
		return "", fmt.Errorf("no injected version for %s", path)
	}
}

func issue1855WriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func issue1855EntryCommand(t *testing.T, path string, h harnessSpec) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	cur := doc
	for _, k := range h.keyPath() {
		cur, _ = cur[k].(map[string]any)
	}
	e, _ := cur[localServerName].(map[string]any)
	cmd, _ := e["command"].(string)
	if list, ok := e["command"].([]any); ok && len(list) > 0 {
		cmd, _ = list[0].(string)
	}
	return cmd
}

func TestIssue1855StandardInstallPaths(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	local := filepath.Join(root, "LocalAppData")
	programFiles := filepath.Join(root, "ProgramFiles")

	win := standardInstallPaths("windows", home, local, programFiles)
	wantWin := []string{
		filepath.Join(local, "Citadel", "citadel.exe"),
		filepath.Join(programFiles, "Citadel", "citadel.exe"),
	}
	if !reflect.DeepEqual(win, wantWin) {
		t.Fatalf("windows install paths: %v want %v", win, wantWin)
	}
	// A set LOCALAPPDATA must win over the home-directory fallback.
	fallback := filepath.Join(home, "AppData", "Local", "Citadel", "citadel.exe")
	for _, p := range win {
		if filepath.Clean(p) == filepath.Clean(fallback) {
			t.Fatalf("home fallback must not be used when LOCALAPPDATA is set: %v", win)
		}
	}

	for _, goos := range []string{"linux", "darwin"} {
		got := standardInstallPaths(goos, home, "", "")
		want := []string{filepath.Join("/usr/local/bin", "citadel"), filepath.Join(home, ".local", "bin", "citadel")}
		if goos == "darwin" {
			want = []string{filepath.Join("/usr/local/bin", "citadel"), filepath.Join("/opt/homebrew/bin", "citadel"), filepath.Join(home, ".local", "bin", "citadel")}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s install paths: %v want %v", goos, got, want)
		}
	}
}

func TestIssue1855WindowsUsesManagedCopyNotHomeFallback(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	local := filepath.Join(root, "LocalAppData")
	managed := filepath.Join(local, "Citadel", "citadel.exe")
	fallback := filepath.Join(home, "AppData", "Local", "Citadel", "citadel.exe")
	running := filepath.Join(root, "Downloads", "citadel.exe")
	for _, p := range []string{managed, fallback, running} {
		issue1855WriteExe(t, p)
	}
	env := harnessEnv{
		goos:         "windows",
		home:         home,
		installPaths: standardInstallPaths("windows", home, local, filepath.Join(root, "ProgramFiles")),
		readVersion: issue1855Versions(map[string]string{
			filepath.Clean(managed):  "v2.0.0",
			filepath.Clean(fallback): "v1.0.0",
			filepath.Clean(running):  "v2.0.0",
		}),
	}
	var out bytes.Buffer
	if err := runLocalConfig("copilot", running, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	h, _ := findHarness("copilot")
	if got := issue1855EntryCommand(t, h.path(env), h); got != managed {
		t.Fatalf("entry command = %q, want managed copy %q", got, managed)
	}
	if !strings.Contains(out.String(), managed) {
		t.Fatalf("output must say which installed copy it used:\n%s", out.String())
	}
}

func TestIssue1855DarwinAppHelperIsInstalled(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	helper := filepath.Join(root, "Citadel.app", "Contents", "MacOS", "citadel")
	system := filepath.Join(root, "usr", "local", "bin", "citadel")
	running := filepath.Join(root, "Downloads", "citadel")
	for _, p := range []string{helper, system, running} {
		issue1855WriteExe(t, p)
	}
	env := harnessEnv{
		goos:         "darwin",
		home:         home,
		installPaths: []string{system},
		readVersion: issue1855Versions(map[string]string{
			filepath.Clean(helper):  "v2.0.0",
			filepath.Clean(system):  "v2.0.0",
			filepath.Clean(running): "v2.0.0",
		}),
	}
	var out bytes.Buffer
	if err := runLocalConfig("claude-desktop", helper, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	h, _ := findHarness("claude-desktop")
	if got := issue1855EntryCommand(t, h.path(env), h); got != helper {
		t.Fatalf("entry command = %q, want app helper %q", got, helper)
	}
	for _, unwanted := range []string{"installed copy", "updates will not reach", "not installed"} {
		if strings.Contains(out.String(), unwanted) {
			t.Fatalf("app helper must not be rewritten or warned about (%q):\n%s", unwanted, out.String())
		}
	}
}

func TestIssue1855PreviewSaysWouldWrite(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	running := filepath.Join(root, "Downloads", "citadel")
	missing := filepath.Join(root, "usr", "local", "bin", "citadel")
	issue1855WriteExe(t, running)
	env := harnessEnv{
		goos:         "linux",
		home:         home,
		installPaths: []string{missing},
		readVersion:  issue1855Versions(map[string]string{filepath.Clean(running): "v2.0.0"}),
	}
	var out bytes.Buffer
	if err := runLocalConfig("copilot", running, env, false, false, false, nil, &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.Contains(s, "Writing") {
		t.Fatalf("preview must not say Writing:\n%s", s)
	}
	if !strings.Contains(s, "Would write") {
		t.Fatalf("preview must say what would be written:\n%s", s)
	}
	if !strings.Contains(s, "updates will not reach") {
		t.Fatalf("missing install copy must warn about updates:\n%s", s)
	}
	if !strings.Contains(s, running) {
		t.Fatalf("preview must show the running path when there is no installed copy:\n%s", s)
	}
}

func TestIssue1855InstallTargets(t *testing.T) {
	type target struct {
		name    string
		goos    string
		running string
		install string
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	linuxSys := filepath.Join(root, "opt", "system", "usr", "local", "bin", "citadel")
	linuxUser := filepath.Join(home, ".local", "bin", "citadel")
	winUser := filepath.Join(root, "LocalAppData", "Citadel", "citadel.exe")
	winMachine := filepath.Join(root, "ProgramFiles", "Citadel", "citadel.exe")
	cases := []target{
		{"install.sh system", "linux", filepath.Join(root, "Downloads", "citadel"), linuxSys},
		{"install.sh user", "linux", filepath.Join(root, "Downloads", "citadel"), linuxUser},
		{"install.ps1 per-user", "windows", filepath.Join(root, "Downloads", "citadel.exe"), winUser},
		{"install.ps1 machine-wide", "windows", filepath.Join(root, "Downloads", "citadel.exe"), winMachine},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := findHarness("copilot")
			rowHome := filepath.Join(home, strings.ReplaceAll(tc.name, " ", "-"))
			issue1855WriteExe(t, tc.running)
			issue1855WriteExe(t, tc.install)
			env := harnessEnv{
				goos:         tc.goos,
				home:         rowHome,
				installPaths: []string{tc.install},
				readVersion: issue1855Versions(map[string]string{
					filepath.Clean(tc.running): "v2.0.0",
					filepath.Clean(tc.install): "v2.0.0",
				}),
			}
			var out bytes.Buffer
			if err := runLocalConfig("copilot", tc.running, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
				t.Fatal(err)
			}
			if got := issue1855EntryCommand(t, h.path(env), h); got != tc.install {
				t.Fatalf("entry command = %q, want install target %q", got, tc.install)
			}
		})
	}
}

func TestIssue1855UserLocalBinIsNotRewrittenOrWarned(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	userBin := filepath.Join(home, ".local", "bin", "citadel")
	system := filepath.Join(root, "usr", "local", "bin", "citadel")
	issue1855WriteExe(t, userBin)
	env := harnessEnv{
		goos:         "linux",
		home:         home,
		installPaths: []string{system, userBin},
		readVersion: issue1855Versions(map[string]string{
			filepath.Clean(userBin): "v2.0.0",
		}),
	}
	var out bytes.Buffer
	if err := runLocalConfig("copilot", userBin, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	h, _ := findHarness("copilot")
	if got := issue1855EntryCommand(t, h.path(env), h); got != userBin {
		t.Fatalf("entry command = %q, want running user install %q", got, userBin)
	}
	for _, unwanted := range []string{"installed copy", "updates will not reach", "not installed"} {
		if strings.Contains(out.String(), unwanted) {
			t.Fatalf("running from ~/.local/bin must be quiet (%q):\n%s", unwanted, out.String())
		}
	}
}

func TestIssue1855OlderInstalledCopyKeepsRunningPath(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	running := filepath.Join(root, "Downloads", "citadel")
	installed := filepath.Join(root, "usr", "local", "bin", "citadel")
	issue1855WriteExe(t, running)
	issue1855WriteExe(t, installed)
	env := harnessEnv{
		goos:         "linux",
		home:         home,
		installPaths: []string{installed},
		readVersion: issue1855Versions(map[string]string{
			filepath.Clean(running):   "v2.0.0",
			filepath.Clean(installed): "v1.0.0",
		}),
	}
	var out bytes.Buffer
	if err := runLocalConfig("copilot", running, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	h, _ := findHarness("copilot")
	if got := issue1855EntryCommand(t, h.path(env), h); got != running {
		t.Fatalf("entry command = %q, want running path %q", got, running)
	}
	for _, want := range []string{"older", "updates will not reach"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestIssue1855DoctorFlagsStaleHarnessEntries(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	running := filepath.Join(root, "bin", "citadel")
	installed := filepath.Join(root, "usr", "local", "bin", "citadel")
	stale := filepath.Join(root, "Downloads", "citadel")
	for _, p := range []string{running, installed, stale} {
		issue1855WriteExe(t, p)
	}
	writeEntry := func(goos, command string) harnessEnv {
		env := harnessEnv{
			goos:         goos,
			home:         home,
			runningExe:   running,
			installPaths: []string{installed},
			readVersion: issue1855Versions(map[string]string{
				filepath.Clean(running):   "v2.0.0",
				filepath.Clean(installed): "v2.0.0",
				filepath.Clean(stale):     "v1.0.0",
			}),
		}
		h, _ := findHarness("claude-code")
		issue1855WriteFile(t, h.path(env), []byte(renderBlock(h, command)))
		return env
	}
	find := func(env harnessEnv) harnessConfigStatus {
		for _, s := range detectHarnessConfigs(env) {
			if s.Harness == "claude-code" {
				return s
			}
		}
		return harnessConfigStatus{}
	}

	env := writeEntry("linux", stale)
	st := find(env)
	if !st.Points || !strings.Contains(st.Warning, "not the current or installed") {
		t.Fatalf("stale download entry must be flagged: %+v", st)
	}

	// The same path is fine once it is the running binary.
	env = writeEntry("linux", running)
	if st := find(env); st.Warning != "" {
		t.Fatalf("running entry must not be flagged: %+v", st)
	}

	// An older installed copy is flagged even though its path is installed.
	older := harnessEnv{
		goos:         "linux",
		home:         home,
		runningExe:   running,
		installPaths: []string{installed},
		readVersion: issue1855Versions(map[string]string{
			filepath.Clean(running):   "v2.0.0",
			filepath.Clean(installed): "v1.0.0",
			filepath.Clean(stale):     "v1.0.0",
		}),
	}
	h, _ := findHarness("claude-code")
	issue1855WriteFile(t, h.path(older), []byte(renderBlock(h, installed)))
	if st := find(older); !strings.Contains(st.Warning, "older") {
		t.Fatalf("older installed entry must be flagged: %+v", st)
	}

	d := localDoctorDeps{
		goos:      "linux",
		runner:    "headless",
		discover:  func() (platform.BrowserInfo, error) { return platform.BrowserInfo{Path: "x", Kind: "edge"}, nil },
		bindTest:  func() error { return nil },
		vault:     func() (bool, error) { return false, nil },
		owner:     func() error { return nil },
		audit:     func() (localaudit.VerifyResult, error) { return localaudit.VerifyResult{}, nil },
		harnesses: detectHarnessConfigs(older),
		exe:       "citadel",
	}
	var out bytes.Buffer
	if err := runLocalDoctor(d, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[note] Harness", "older", "local config claude-code --write"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("doctor output missing %q:\n%s", want, out.String())
		}
	}
}

func TestIssue1855SymlinkedInstallVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Homebrew-style install symlinks are a Unix shape")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cellarV2 := filepath.Join(root, "opt", "homebrew", "Cellar", "citadel", "2.0.0", "bin", "citadel")
	cellarV1 := filepath.Join(root, "opt", "homebrew", "Cellar", "citadel", "1.0.0", "bin", "citadel")
	linkV2 := filepath.Join(root, "opt", "homebrew", "bin", "citadel")
	linkV1 := filepath.Join(root, "opt", "homebrew", "bin", "citadel-v1")
	runningV2 := filepath.Join(root, "Downloads", "citadel")

	issue1855BuildCitadel(t, cellarV2, "v2.0.0")
	data, err := os.ReadFile(cellarV2)
	if err != nil {
		t.Fatal(err)
	}
	issue1855WriteFile(t, runningV2, data)
	if err := os.Chmod(runningV2, 0o700); err != nil {
		t.Fatal(err)
	}
	issue1855BuildCitadel(t, cellarV1, "v1.0.0")
	// The nested builds must not leave a read-only module cache in the
	// fixture home, which TestMain removes after the package's tests.
	if fixtureHome := os.Getenv("HOME"); fixtureHome != issue1855InitialHome {
		if _, err := os.Stat(filepath.Join(fixtureHome, "go", "pkg", "mod")); err == nil {
			t.Fatalf("nested go build wrote a module cache under the fixture home %s", fixtureHome)
		}
	}
	for _, link := range []string{linkV2, linkV1} {
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(cellarV2, linkV2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cellarV1, linkV1); err != nil {
		t.Fatal(err)
	}

	t.Run("write keeps the stable symlink path", func(t *testing.T) {
		env := harnessEnv{goos: "darwin", home: home, installPaths: []string{linkV2}}
		var out bytes.Buffer
		if err := runLocalConfig("copilot", runningV2, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
			t.Fatal(err)
		}
		h, _ := findHarness("copilot")
		if got := issue1855EntryCommand(t, h.path(env), h); got != linkV2 {
			t.Fatalf("entry command = %q, want stable symlink %q", got, linkV2)
		}
		if !strings.Contains(out.String(), "Using the installed copy at "+linkV2) {
			t.Fatalf("output must say it used the symlinked install:\n%s", out.String())
		}
	})

	t.Run("doctor reads through the symlink", func(t *testing.T) {
		env := harnessEnv{goos: "darwin", home: home, runningExe: runningV2, installPaths: []string{linkV1}}
		h, _ := findHarness("claude-code")
		issue1855WriteFile(t, h.path(env), []byte(renderBlock(h, linkV1)))
		var got harnessConfigStatus
		for _, st := range detectHarnessConfigs(env) {
			if st.Harness == "claude-code" {
				got = st
			}
		}
		if !got.Points || !strings.Contains(got.Warning, "older") {
			t.Fatalf("doctor must flag the older symlinked copy: %+v", got)
		}
	})
}

func TestIssue1855InjectedInstallPathsDoNotLeak(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	running := filepath.Join(root, "bin", "citadel")
	injected := filepath.Join(root, "injected", "system", "citadel")
	issue1855WriteExe(t, running)
	issue1855WriteExe(t, injected)
	h, _ := findHarness("claude-code")

	withInjected := harnessEnv{
		goos:         "linux",
		home:         home,
		runningExe:   running,
		installPaths: []string{injected},
		readVersion: issue1855Versions(map[string]string{
			filepath.Clean(running):  "v2.0.0",
			filepath.Clean(injected): "v1.0.0",
		}),
	}
	issue1855WriteFile(t, h.path(withInjected), []byte(renderBlock(h, injected)))
	for _, s := range detectHarnessConfigs(withInjected) {
		if s.Harness == "claude-code" && s.Warning == "" {
			t.Fatal("the injected installed path should be inspected")
		}
	}

	// An env with no injected discovery sees no install locations at all, so the
	// same file cannot make unrelated inspections depend on a real system path.
	without := harnessEnv{goos: "linux", home: home}
	for _, s := range detectHarnessConfigs(without) {
		if s.Harness == "claude-code" && s.Warning != "" {
			t.Fatalf("install discovery leaked into an uninjected env: %+v", s)
		}
	}
}
