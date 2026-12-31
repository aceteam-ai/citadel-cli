package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/update"
)

const winExe = `C:\Users\demo\AppData\Local\Citadel\citadel.exe`

func TestHarnessPaths(t *testing.T) {
	win := harnessEnv{goos: "windows", home: `C:\Users\demo`, appData: `C:\Users\demo\AppData\Roaming`}
	mac := harnessEnv{goos: "darwin", home: "/Users/demo"}
	want := map[string][2]string{
		"copilot":        {filepath.Join(win.home, ".copilot", "mcp-config.json"), filepath.Join(mac.home, ".copilot", "mcp-config.json")},
		"claude-desktop": {filepath.Join(win.appData, "Claude", "claude_desktop_config.json"), filepath.Join(mac.home, "Library", "Application Support", "Claude", "claude_desktop_config.json")},
		"codex":          {filepath.Join(win.home, ".codex", "config.toml"), filepath.Join(mac.home, ".codex", "config.toml")},
	}
	for name, paths := range want {
		h, ok := findHarness(name)
		if !ok {
			t.Fatalf("missing harness %s", name)
		}
		if got := h.path(win); got != paths[0] {
			t.Errorf("%s windows: %s", name, got)
		}
		if got := h.path(mac); got != paths[1] {
			t.Errorf("%s macOS: %s", name, got)
		}
	}
}

func TestRenderBlocks(t *testing.T) {
	cp, _ := findHarness("copilot")
	var doc map[string]map[string]map[string]any
	if err := json.Unmarshal([]byte(renderBlock(cp, winExe)), &doc); err != nil {
		t.Fatal(err)
	}
	e := doc["mcpServers"]["citadel"]
	if e["command"] != winExe || e["type"] != "local" || len(e["args"].([]any)) != 2 {
		t.Fatalf("copilot entry: %v", e)
	}
	cx, _ := findHarness("codex")
	got := renderBlock(cx, winExe)
	want := "[mcp_servers.citadel]\ncommand = '" + winExe + "'\nargs = ['local', 'mcp']\n"
	if got != want {
		t.Fatalf("codex block:\n%s\nwant\n%s", got, want)
	}
	if !strings.Contains(renderBlock(cx, `C:\it's\citadel.exe`), `"C:\\it's\\citadel.exe"`) {
		t.Fatal("a path with a quote needs a basic TOML string")
	}
}

func TestMergeJSONKeepsOtherServersAndBacksUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude_desktop_config.json")
	orig := `{"theme":"dark","mcpServers":{"other":{"command":"x"}}}`
	_ = os.WriteFile(path, []byte(orig), 0o600)
	h, _ := findHarness("claude-desktop")
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if _, err := mergeHarnessConfig(h, path, winExe, func(string) bool { return false }, false, now); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	b, _ := os.ReadFile(path)
	_ = json.Unmarshal(b, &doc)
	servers := doc["mcpServers"].(map[string]any)
	if doc["theme"] != "dark" || servers["other"] == nil || servers["citadel"] == nil {
		t.Fatalf("merge lost settings: %s", b)
	}
	if bak, err := os.ReadFile(path + ".bak-20261108T100000Z"); err != nil || string(bak) != orig {
		t.Fatalf("backup: %v", err)
	}
	// A different existing entry is replaced only with confirmation.
	_ = os.WriteFile(path, []byte(`{"mcpServers":{"citadel":{"command":"old"}}}`), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, func(string) bool { return false }, false, now); !errors.Is(err, errWriteDeclined) {
		t.Fatalf("declined replace: %v", err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"old"`) {
		t.Fatal("declined replace must not write")
	}
	_ = os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, func(string) bool { return true }, false, now); err == nil {
		t.Fatal("invalid JSON must not be overwritten")
	}
}

func TestMergeCodexAppendsOnceAndRerunIsNoOp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	_ = os.WriteFile(path, []byte("model = \"x\""), 0o644)
	h, _ := findHarness("codex")
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), "model = \"x\"\n\n[mcp_servers.citadel]") {
		t.Fatalf("codex append: %q", b)
	}
	if fi, _ := os.Stat(path); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o644 {
		t.Fatalf("the file mode must be kept, got %o", fi.Mode().Perm())
	}
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); !errors.Is(err, errAlreadyConfigured) {
		t.Fatalf("re-running with the same entry must be a no-op, got %v", err)
	}
}

func TestMergeCodexFindsEveryTOMLForm(t *testing.T) {
	h, _ := findHarness("codex")
	for name, body := range map[string]string{
		"parent table": "[mcp_servers]\ncitadel = { command = 'C:\\old.exe', args = ['local', 'mcp'] }\n",
		"quoted key":   "[mcp_servers.\"citadel\"]\ncommand = 'C:\\old.exe'\nargs = ['local', 'mcp']\n",
		"dotted key":   "mcp_servers.citadel.command = 'C:\\old.exe'\n",
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		_ = os.WriteFile(path, []byte(body), 0o600)
		if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err == nil || errors.Is(err, errAlreadyConfigured) {
			t.Errorf("%s: a different existing citadel entry must be refused, got %v", name, err)
		}
		if b, _ := os.ReadFile(path); string(b) != body {
			t.Errorf("%s: the file must not change", name)
		}
	}
	// An inline mcp_servers table cannot be extended by appending a table.
	path := filepath.Join(t.TempDir(), "config.toml")
	_ = os.WriteFile(path, []byte("mcp_servers = { other = { command = 'x' } }\n"), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err == nil {
		t.Fatal("appending after an inline table must be refused, not written")
	}
	// An identical entry in another form is a no-op.
	path = filepath.Join(t.TempDir(), "config.toml")
	_ = os.WriteFile(path, []byte("[mcp_servers]\ncitadel = { command = '"+winExe+"', args = ['local', 'mcp'] }\n"), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); !errors.Is(err, errAlreadyConfigured) {
		t.Fatalf("identical inline entry: %v", err)
	}
}

// The parsed document prevents a string or nested assignment from being
// mistaken for a top-level mcp_servers table (#1585).
func TestMergeCodexInlineRefusalAnchorsToTopLevel(t *testing.T) {
	h, _ := findHarness("codex")
	// A multi-line string mentioning the assignment is just a string.
	str := "model = \"x\"\nnote = \"\"\"\nmcp_servers = { other = { command = 'y' } }\n\"\"\"\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	_ = os.WriteFile(path, []byte(str), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err != nil {
		t.Fatalf("a string containing the text must merge: %v", err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "[mcp_servers.citadel]") {
		t.Fatalf("merge result: %q", b)
	}
	// An assignment under a [table] header defines that table's own key.
	path = filepath.Join(t.TempDir(), "config.toml")
	_ = os.WriteFile(path, []byte("[other]\nmcp_servers = { a = 1 }\n"), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err != nil {
		t.Fatalf("a nested assignment must merge: %v", err)
	}
	// A real top-level inline table is still refused, indented or not.
	for _, body := range []string{"mcp_servers = { other = { command = 'x' } }\n", "  mcp_servers = { other = { command = 'x' } }\n"} {
		path = filepath.Join(t.TempDir(), "config.toml")
		_ = os.WriteFile(path, []byte(body), 0o600)
		if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err == nil || !strings.Contains(err.Error(), "inline table") {
			t.Fatalf("a top-level inline table must be refused: %v", err)
		}
	}
}

func TestMergeCodexInlineRefusalWithMisleadingLines(t *testing.T) {
	h, _ := findHarness("codex")
	for name, body := range map[string]string{
		"triple quotes in comment": "# literal strings use ''' quotes\nmcp_servers = { other = { command = \"x\" } }\n",
		"nested array element":     "notify = [\n  [\"a\"],\n]\nmcp_servers = { other = { command = \"x\" } }\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err == nil || !strings.Contains(err.Error(), "inline table") {
				t.Fatalf("top-level inline table must be refused: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != body {
				t.Fatalf("refused merge changed config: %q", got)
			}
		})
	}
}

func TestMergeJSONIsLossless(t *testing.T) {
	h, _ := findHarness("claude-desktop")
	path := filepath.Join(t.TempDir(), "c.json")
	orig := `{"zeta":1,"big":12345678901234567890,"html":"a&b<c>","mcpServers":{"other":{"command":"x"}},"alpha":true}`
	_ = os.WriteFile(path, []byte(orig), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, func(string) bool { return false }, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	out := string(b)
	for _, want := range []string{"12345678901234567890", `"a&b<c>"`, `"other"`, `"citadel"`} {
		if !strings.Contains(out, want) {
			t.Errorf("merge lost %s:\n%s", want, out)
		}
	}
	if !(strings.Index(out, `"zeta"`) < strings.Index(out, `"big"`) && strings.Index(out, `"mcpServers"`) < strings.Index(out, `"alpha"`)) {
		t.Errorf("key order changed:\n%s", out)
	}
	if _, err := mergeHarnessConfig(h, path, winExe, func(string) bool { return false }, false, time.Now()); !errors.Is(err, errAlreadyConfigured) {
		t.Fatalf("re-run: %v", err)
	}
}

func TestMergeWritesThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	// macOS temp dirs sit under a symlinked /var; compare resolved paths.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "dotfiles", "c.json")
	_ = os.MkdirAll(filepath.Dir(real), 0o700)
	_ = os.WriteFile(real, []byte(`{"mcpServers":{}}`), 0o640)
	link := filepath.Join(dir, "c.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	h, _ := findHarness("claude-desktop")
	written, err := mergeHarnessConfig(h, link, winExe, nil, false, time.Now())
	if err != nil || written != real {
		t.Fatalf("write-through: %q %v", written, err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink must stay a symlink")
	}
	if b, _ := os.ReadFile(real); !strings.Contains(string(b), "citadel") {
		t.Fatal("the target was not updated")
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode: %o", fi.Mode().Perm())
	}
}

func TestHarnessHomesAndUnverifiedNotes(t *testing.T) {
	env := harnessEnv{goos: "linux", home: "/h", codexHome: "/c", copilotDir: "/p"}
	cx, _ := findHarness("codex")
	cp, _ := findHarness("copilot")
	cd, _ := findHarness("claude-desktop")
	if cx.path(env) != filepath.Join("/c", "config.toml") || cp.path(env) != filepath.Join("/p", "mcp-config.json") {
		t.Fatalf("CODEX_HOME / COPILOT_HOME not honored: %s %s", cx.path(env), cp.path(env))
	}
	if cd.unverified(env) == "" || cd.unverified(harnessEnv{goos: "windows"}) != "" {
		t.Fatal("only the Linux Claude Desktop path is unverified")
	}
	var out bytes.Buffer
	_ = runLocalConfig("claude-desktop", "/opt/citadel", env, false, false, false, nil, &out, time.Now())
	if !strings.Contains(out.String(), "unverified") {
		t.Fatalf("an unverified path must say so:\n%s", out.String())
	}
}

func TestRunLocalConfigWriteAsksFirst(t *testing.T) {
	home := t.TempDir()
	env := harnessEnv{goos: "linux", home: home}
	var out bytes.Buffer
	if err := runLocalConfig("copilot", winExe, env, true, false, false, strings.NewReader("n\n"), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".copilot", "mcp-config.json")); !os.IsNotExist(err) {
		t.Fatal("declining must not write")
	}
	out.Reset()
	if err := runLocalConfig("copilot", winExe, env, true, false, false, strings.NewReader("y\n"), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	st := detectHarnessConfigs(env)
	if !st[0].Found {
		t.Fatalf("detect after write: %+v", st[0])
	}
	if err := runLocalConfig("unknown", winExe, env, false, false, false, nil, &out, time.Now()); err == nil {
		t.Fatal("unknown harness")
	}
}

func TestDetectHarnessConfigs(t *testing.T) {
	home := t.TempDir()
	env := harnessEnv{goos: "linux", home: home}
	exe := filepath.Join(home, "bin", "citadel")
	_ = os.MkdirAll(filepath.Dir(exe), 0o700)
	_ = os.WriteFile(exe, []byte("x"), 0o700)
	_ = os.MkdirAll(filepath.Join(home, ".codex"), 0o700)
	h, _ := findHarness("codex")
	_ = os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte(renderBlock(h, exe)), 0o600)
	_ = os.MkdirAll(filepath.Join(home, ".config", "Claude"), 0o700)
	// Mentions citadel, local and mcp, but runs nothing of ours.
	_ = os.WriteFile(filepath.Join(home, ".config", "Claude", "claude_desktop_config.json"),
		[]byte(`{"mcpServers":{"notes":{"command":"/usr/bin/notes","args":["local","mcp"],"env":{"X":"citadel"}}}}`), 0o600)
	_ = os.MkdirAll(filepath.Join(home, ".copilot"), 0o700)
	_ = os.WriteFile(filepath.Join(home, ".copilot", "mcp-config.json"),
		[]byte(`{"mcpServers":{"citadel":{"command":"`+filepath.Join(home, "gone", "citadel")+`","args":["local","mcp"]}}}`), 0o600)
	got := map[string]harnessConfigStatus{}
	for _, s := range detectHarnessConfigs(env) {
		got[s.Harness] = s
	}
	if !got["codex"].Points || got["codex"].Command != exe {
		t.Fatalf("codex: %+v", got["codex"])
	}
	if !got["claude-desktop"].Found || got["claude-desktop"].Points {
		t.Fatalf("a look-alike entry must not count: %+v", got["claude-desktop"])
	}
	if !got["copilot"].Found || got["copilot"].Points {
		t.Fatalf("an entry whose exe no longer exists must not count: %+v", got["copilot"])
	}
}

// A bare command relying on PATH reports as configured (#1585).
func TestDetectHarnessConfigsBareCommandOnPATH(t *testing.T) {
	home := t.TempDir()
	bin := t.TempDir()
	name := "citadel"
	if runtime.GOOS == "windows" {
		name = "citadel.exe"
	}
	if err := os.WriteFile(filepath.Join(bin, name), []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	env := harnessEnv{goos: "linux", home: home}
	_ = os.MkdirAll(filepath.Join(home, ".copilot"), 0o700)
	_ = os.WriteFile(filepath.Join(home, ".copilot", "mcp-config.json"),
		[]byte(`{"mcpServers":{"gone":{"command":"citadel-not-on-path","args":["local","mcp"]},"citadel":{"type":"local","command":"citadel","args":["local","mcp"],"tools":["*"]}}}`), 0o600)
	got := map[string]harnessConfigStatus{}
	for _, s := range detectHarnessConfigs(env) {
		got[s.Harness] = s
	}
	if !got["copilot"].Found || !got["copilot"].Points || got["copilot"].Command != "citadel" {
		t.Fatalf("a bare command on PATH must report as configured: %+v", got["copilot"])
	}
}

func TestLocalDoctorBinaryOwner(t *testing.T) {
	base := localDoctorDeps{
		goos:     "windows",
		runner:   "headless",
		discover: func() (platform.BrowserInfo, error) { return platform.BrowserInfo{Path: "x", Kind: "edge"}, nil },
		bindTest: func() error { return nil },
		vault:    func() (bool, error) { return false, nil },
		owner:    func() error { return nil },
		audit:    func() (localaudit.VerifyResult, error) { return localaudit.VerifyResult{}, nil },
	}
	exe := `C:\Users\a\AppData\Local\Citadel\citadel.exe`
	bad := base
	bad.binaryOwner = func() (update.OwnerInfo, string, error) {
		return update.OwnerInfo{OwnerSID: "S-1-5-32-544", OwnerName: `BUILTIN\Administrators`, UserSID: "S-1-5-21-1", UserName: `PC\a`}, exe, nil
	}
	var out bytes.Buffer
	if err := runLocalDoctor(bad, &out); err == nil {
		t.Fatalf("Administrators-owned binary must fail:\n%s", out.String())
	}
	for _, want := range []string{"[FAIL] Self-update", `BUILTIN\Administrators`, "self-update will be refused", "/setowner"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q:\n%s", want, out.String())
		}
	}
	good := base
	good.binaryOwner = func() (update.OwnerInfo, string, error) {
		return update.OwnerInfo{OwnerSID: "S-1-5-21-1", UserSID: "S-1-5-21-1", UserName: `PC\a`}, exe, nil
	}
	out.Reset()
	if err := runLocalDoctor(good, &out); err != nil || !strings.Contains(out.String(), "[ok  ] Self-update") {
		t.Fatalf("matching owner must pass: %v\n%s", err, out.String())
	}
	unread := base
	unread.binaryOwner = func() (update.OwnerInfo, string, error) { return update.OwnerInfo{}, exe, errors.New("denied") }
	out.Reset()
	if err := runLocalDoctor(unread, &out); err != nil || !strings.Contains(out.String(), "[note] Self-update") {
		t.Fatalf("unreadable owner is a note: %v\n%s", err, out.String())
	}
}

func TestLocalDoctor(t *testing.T) {
	base := localDoctorDeps{
		goos:   "windows",
		runner: "headless",
		discover: func() (platform.BrowserInfo, error) {
			return platform.BrowserInfo{Path: `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`, Kind: "edge"}, nil
		},
		launchTest: func() (string, string, error) { return "edge", "Edg/131.0.2903.70", nil },
		bindTest:   func() error { return nil },
		vault:      func() (bool, error) { return false, nil },
		owner:      func() error { return nil },
		audit:      func() (localaudit.VerifyResult, error) { return localaudit.VerifyResult{}, nil },
	}
	var out bytes.Buffer
	if err := runLocalDoctor(base, &out); err != nil {
		t.Fatalf("healthy doctor failed: %v\n%s", err, out.String())
	}
	for _, want := range []string{"Microsoft Edge at C:\\Program Files (x86)", "(Edg/131.0.2903.70) started hidden", "127.0.0.1", "signed release", "only when you ask", "public addresses", "local config copilot"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor output missing %q:\n%s", want, out.String())
		}
	}

	broken := base
	broken.discover = func() (platform.BrowserInfo, error) {
		return platform.BrowserInfo{}, errors.New("no supported browser found. Install Microsoft Edge or Google Chrome")
	}
	out.Reset()
	if err := runLocalDoctor(broken, &out); err == nil || !strings.Contains(out.String(), "[FAIL] Browser") || !strings.Contains(out.String(), "Install Microsoft Edge") {
		t.Fatalf("missing browser must fail with a fix:\n%s", out.String())
	}

	blocked := base
	blocked.launchTest = func() (string, string, error) { return "", "", platform.ErrBrowserAutomationBlocked }
	out.Reset()
	if err := runLocalDoctor(blocked, &out); err == nil || !strings.Contains(out.String(), "per-user") {
		t.Fatalf("policy-blocked launch must name the fix:\n%s", out.String())
	}

	old := base
	old.launchTest = func() (string, string, error) { return "edge", "Edg/101.0.1210.53", nil }
	out.Reset()
	if err := runLocalDoctor(old, &out); err == nil || !strings.Contains(out.String(), "too old") {
		t.Fatalf("a browser older than 109 must fail with an update fix:\n%s", out.String())
	}
	if browserMajor("HeadlessChrome/131.0.6778.86") != 131 || browserMajor("") != 0 {
		t.Fatal("browserMajor")
	}
}

func TestOpencodePathsAndBlock(t *testing.T) {
	oc, ok := findHarness("opencode")
	if !ok {
		t.Fatal("opencode harness missing")
	}
	home := t.TempDir()
	env := harnessEnv{goos: "linux", home: home}
	if got := oc.path(env); got != filepath.Join(home, ".config", "opencode", "opencode.json") {
		t.Fatalf("default path: %s", got)
	}
	_ = os.MkdirAll(filepath.Join(home, ".config", "opencode"), 0o700)
	_ = os.WriteFile(filepath.Join(home, ".config", "opencode", "opencode.jsonc"), []byte("{}"), 0o600)
	if got := oc.path(env); !strings.HasSuffix(got, "opencode.jsonc") {
		t.Fatalf("an existing .jsonc must be used: %s", got)
	}
	if oc.unverified(env) != "" || oc.unverified(harnessEnv{goos: "windows"}) != "" {
		t.Fatal("the opencode location is confirmed on every OS")
	}
	// Env overrides: OPENCODE_CONFIG_DIR beats XDG_CONFIG_HOME beats ~/.config.
	for _, c := range []struct {
		env  harnessEnv
		want string
	}{
		{harnessEnv{goos: "windows", home: "/u"}, filepath.Join("/u", ".config", "opencode", "opencode.json")},
		{harnessEnv{home: "/h", xdgConfig: "/x"}, filepath.Join("/x", "opencode", "opencode.json")},
		{harnessEnv{home: "/h", xdgConfig: "/x", opencodeDir: "/o"}, filepath.Join("/o", "opencode.json")},
	} {
		if got := oc.path(c.env); got != c.want {
			t.Fatalf("path %+v: %s want %s", c.env, got, c.want)
		}
	}
	// opencode.jsonc wins over opencode.json when both exist.
	_ = os.WriteFile(filepath.Join(home, ".config", "opencode", "opencode.json"), []byte("{}"), 0o600)
	if got := oc.path(env); !strings.HasSuffix(got, "opencode.jsonc") {
		t.Fatalf("jsonc must take precedence: %s", got)
	}
	// Windows path quoting: backslashes survive JSON encoding and round-trip.
	var doc struct {
		MCP struct {
			Servers map[string]struct {
				Type    string   `json:"type"`
				Command []string `json:"command"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	block := renderBlock(oc, winExe)
	if !strings.Contains(block, `C:\\Users\\demo`) {
		t.Fatalf("backslashes must be escaped in JSON: %s", block)
	}
	if err := json.Unmarshal([]byte(block), &doc); err != nil {
		t.Fatal(err)
	}
	e := doc.MCP.Servers["citadel"]
	if e.Type != "local" || len(e.Command) != 3 || e.Command[0] != winExe || e.Command[1] != "local" || e.Command[2] != "mcp" {
		t.Fatalf("entry: %+v", e)
	}
}

func TestMergeOpencode(t *testing.T) {
	h, _ := findHarness("opencode")
	now := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
	no := func(string) bool { return false }
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	// Fresh file in a missing directory.
	dir := t.TempDir()
	fresh := filepath.Join(dir, "new", "opencode.json")
	if _, err := mergeHarnessConfig(h, fresh, winExe, no, false, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(fresh), `"servers"`) || !strings.Contains(read(fresh), `"type": "local"`) {
		t.Fatalf("fresh: %s", read(fresh))
	}
	// Identical re-run is a no-op and writes no backup.
	if _, err := mergeHarnessConfig(h, fresh, winExe, no, false, now); !errors.Is(err, errAlreadyConfigured) {
		t.Fatalf("rerun: %v", err)
	}
	if m, _ := filepath.Glob(fresh + ".bak-*"); len(m) != 0 {
		t.Fatalf("no-op wrote a backup: %v", m)
	}

	// Existing file with other servers and settings.
	path := filepath.Join(dir, "opencode.jsonc")
	orig := `{"$schema":"https://opencode.ai/config.json","model":"a/b","mcp":{"timeout":{"startup":45000},"servers":{"other":{"type":"remote","url":"https://x.example/mcp"}}}}`
	_ = os.WriteFile(path, []byte(orig), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, no, false, now); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal([]byte(read(path)), &doc)
	mcp := doc["mcp"].(map[string]any)
	servers := mcp["servers"].(map[string]any)
	if doc["model"] != "a/b" || mcp["timeout"] == nil || servers["other"] == nil || servers["citadel"] == nil {
		t.Fatalf("merge lost settings: %s", read(path))
	}
	if read(path+".bak-20261109T100000Z") != orig {
		t.Fatal("backup missing or wrong")
	}

	// A different citadel entry is refused unless confirmed.
	_ = os.WriteFile(path, []byte(`{"mcp":{"servers":{"citadel":{"type":"local","command":["old"]}}}}`), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, no, false, now); !errors.Is(err, errWriteDeclined) {
		t.Fatalf("conflict: %v", err)
	}
	if !strings.Contains(read(path), `"old"`) {
		t.Fatal("declined replace must not write")
	}

	// JSONC with comments, trailing commas or trailing garbage is refused,
	// untouched.
	for _, jc := range []string{"{\n // c\n \"model\": \"x\"\n}", `{"model":"x",}`, `{"model":"x"}}`, `{"model":"x"]`} {
		_ = os.WriteFile(path, []byte(jc), 0o600)
		if _, err := mergeHarnessConfig(h, path, winExe, func(string) bool { return true }, false, now); err == nil || !strings.Contains(err.Error(), "strict JSON") {
			t.Fatalf("jsonc must be refused: %v", err)
		}
		if read(path) != jc {
			t.Fatal("refused file was modified")
		}
	}

	// The older flat mcp layout is refused, not corrupted.
	flat := `{"mcp":{"playwright":{"type":"local","command":["x"],"enabled":true}}}`
	_ = os.WriteFile(path, []byte(flat), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, no, false, now); err == nil {
		t.Fatal("flat mcp layout must be refused")
	}
	if read(path) != flat {
		t.Fatal("flat layout was modified")
	}
	// Non-object mcp is refused.
	_ = os.WriteFile(path, []byte(`{"mcp":[]}`), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, no, false, now); err == nil {
		t.Fatal("non-object mcp must be refused")
	}
}

func TestMergeOpencodeWritesThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	// macOS temp dirs sit under a symlinked /var; compare resolved paths.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "dotfiles", "opencode.json")
	_ = os.MkdirAll(filepath.Dir(real), 0o700)
	_ = os.WriteFile(real, []byte(`{"model":"a/b"}`), 0o640)
	link := filepath.Join(dir, "opencode.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	h, _ := findHarness("opencode")
	written, err := mergeHarnessConfig(h, link, winExe, nil, false, time.Now())
	if err != nil || written != real {
		t.Fatalf("write-through: %q %v", written, err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink must stay a symlink")
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode: %o", fi.Mode().Perm())
	}
	if b, _ := os.ReadFile(real); !strings.Contains(string(b), `"citadel"`) || !strings.Contains(string(b), `"model"`) {
		t.Fatalf("target: %s", b)
	}
}

func TestDetectOpencode(t *testing.T) {
	home := t.TempDir()
	env := harnessEnv{goos: "linux", home: home}
	exe := filepath.Join(home, "bin", "citadel")
	_ = os.MkdirAll(filepath.Dir(exe), 0o700)
	_ = os.WriteFile(exe, []byte("x"), 0o700)
	cfg := filepath.Join(home, ".config", "opencode", "opencode.json")
	_ = os.MkdirAll(filepath.Dir(cfg), 0o700)
	h, _ := findHarness("opencode")
	status := func() harnessConfigStatus {
		for _, s := range detectHarnessConfigs(env) {
			if s.Harness == "opencode" {
				return s
			}
		}
		return harnessConfigStatus{}
	}
	_ = os.WriteFile(cfg, []byte(renderBlock(h, exe)), 0o600)
	if s := status(); !s.Points || s.Command != exe {
		t.Fatalf("configured: %+v", s)
	}
	for _, bad := range []string{
		`{"mcp":{"servers":{"c":{"type":"local","command":["` + exe + `","local","mcp","--x"]}}}}`,
		`{"mcp":{"servers":{"c":{"type":"local","command":["` + exe + `"]}}}}`,
		`{"mcp":{"servers":{"c":{"type":"local","command":["` + filepath.Join(home, "gone") + `","local","mcp"]}}}}`,
		`{"mcpServers":{"c":{"command":"` + exe + `","args":["local","mcp"]}}}`,
	} {
		_ = os.WriteFile(cfg, []byte(bad), 0o600)
		if s := status(); !s.Found || s.Points {
			t.Fatalf("must not count: %s -> %+v", bad, s)
		}
	}
}

func TestOpencodeFlatLayoutDetection(t *testing.T) {
	h, _ := findHarness("opencode")
	now := time.Now()
	no := func(string) bool { return false }
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	for _, ok := range []string{
		`{"mcp":{"timeout":{"startup":1}}}`,
		`{"mcp":{"servers":null}}`,
		`{"mcp":{"servers":null,"timeout":{"startup":1}}}`,
		`{"mcp":{}}`,
	} {
		_ = os.WriteFile(path, []byte(ok), 0o600)
		if _, err := mergeHarnessConfig(h, path, winExe, no, false, now); err != nil {
			t.Fatalf("%s must merge: %v", ok, err)
		}
	}
	_ = os.WriteFile(path, []byte(`{"mcp":{"x":{"type":"local","command":["a"]}}}`), 0o600)
	if _, err := mergeHarnessConfig(h, path, winExe, no, false, now); err == nil {
		t.Fatal("V1 flat entries must be refused")
	}
}

func TestDetectOpencodeHonorsEnvAndDisabled(t *testing.T) {
	home := t.TempDir()
	exe := filepath.Join(home, "bin", "citadel")
	_ = os.MkdirAll(filepath.Dir(exe), 0o700)
	_ = os.WriteFile(exe, []byte("x"), 0o700)
	cfgDir := filepath.Join(home, "custom")
	_ = os.MkdirAll(cfgDir, 0o700)
	h, _ := findHarness("opencode")
	env := harnessEnv{goos: "linux", home: home, opencodeDir: cfgDir}
	get := func() harnessConfigStatus {
		for _, s := range detectHarnessConfigs(env) {
			if s.Harness == "opencode" {
				return s
			}
		}
		return harnessConfigStatus{}
	}
	_ = os.WriteFile(filepath.Join(cfgDir, "opencode.json"), []byte(renderBlock(h, exe)), 0o600)
	if s := get(); !s.Points || s.Path != filepath.Join(cfgDir, "opencode.json") {
		t.Fatalf("OPENCODE_CONFIG_DIR: %+v", s)
	}
	// A present .jsonc takes precedence, so the .json entry no longer counts.
	_ = os.WriteFile(filepath.Join(cfgDir, "opencode.jsonc"), []byte(`{}`), 0o600)
	if s := get(); s.Points || !strings.HasSuffix(s.Path, "opencode.jsonc") {
		t.Fatalf("jsonc precedence: %+v", s)
	}
	_ = os.Remove(filepath.Join(cfgDir, "opencode.jsonc"))
	disabled := `{"mcp":{"servers":{"citadel":{"type":"local","command":["` + exe + `","local","mcp"],"disabled":true}}}}`
	_ = os.WriteFile(filepath.Join(cfgDir, "opencode.json"), []byte(disabled), 0o600)
	if s := get(); !s.Found || s.Points {
		t.Fatalf("disabled entry must not count: %+v", s)
	}
}

func TestMergeBOMJSONKeepsBOMAndBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	orig := "\xEF\xBB\xBF" + `{"theme":"dark","mcpServers":{"other":{"command":"x"}}}`
	_ = os.WriteFile(path, []byte(orig), 0o600)
	h, _ := findHarness("claude-desktop")
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, now); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !bytes.HasPrefix(b, []byte("\xEF\xBB\xBF{")) || bytes.HasPrefix(b, []byte("\xEF\xBB\xBF\xEF\xBB\xBF")) {
		t.Fatalf("BOM must be kept exactly once: %q", b[:8])
	}
	var doc map[string]any
	if err := json.Unmarshal(b[3:], &doc); err != nil || doc["theme"] != "dark" || doc["mcpServers"].(map[string]any)["citadel"] == nil {
		t.Fatalf("merge: %v %s", err, b)
	}
	if bak, _ := os.ReadFile(path + ".bak-20261108T100000Z"); string(bak) != orig {
		t.Fatal("backup must be the original bytes")
	}
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, now); !errors.Is(err, errAlreadyConfigured) {
		t.Fatalf("re-run: %v", err)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(again, b) {
		t.Fatal("re-run must leave the file byte-identical")
	}
}

func TestMergeBOMTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	_ = os.WriteFile(path, []byte("\xEF\xBB\xBFmodel = \"x\"\n"), 0o644)
	h, _ := findHarness("codex")
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), "\xEF\xBB\xBFmodel = \"x\"\n\n[mcp_servers.citadel]") {
		t.Fatalf("toml: %q", b)
	}
	if _, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now()); !errors.Is(err, errAlreadyConfigured) {
		t.Fatalf("re-run: %v", err)
	}
}

func TestMergeRefusesUTF16(t *testing.T) {
	h, _ := findHarness("claude-desktop")
	for name, bom := range map[string]string{"UTF-16 (little endian)": "\xFF\xFE", "UTF-16 (big endian)": "\xFE\xFF"} {
		path := filepath.Join(t.TempDir(), "c.json")
		orig := bom + "{\x00}\x00"
		_ = os.WriteFile(path, []byte(orig), 0o600)
		_, err := mergeHarnessConfig(h, path, winExe, nil, false, time.Now())
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: %v", name, err)
		}
		if b, _ := os.ReadFile(path); string(b) != orig {
			t.Fatal("refused file must be untouched")
		}
	}
}

func TestMergeBOMWritesThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	// macOS temp dirs sit under a symlinked /var; compare resolved paths.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(dir, "dotfiles", "c.json")
	_ = os.MkdirAll(filepath.Dir(real), 0o700)
	_ = os.WriteFile(real, []byte("\xEF\xBB\xBF"+`{"mcpServers":{}}`), 0o640)
	link := filepath.Join(dir, "c.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	h, _ := findHarness("claude-desktop")
	written, err := mergeHarnessConfig(h, link, winExe, nil, false, time.Now())
	if err != nil || written != real {
		t.Fatalf("write-through: %q %v", written, err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink must stay a symlink")
	}
	if b, _ := os.ReadFile(real); !bytes.HasPrefix(b, []byte("\xEF\xBB\xBF")) || !strings.Contains(string(b), "citadel") {
		t.Fatalf("target: %q", b)
	}
}

// A failed doctor check is a result to show, not a usage error: the command
// must never print its flag help on failure (found on Windows acceptance).
func TestLocalDoctorFailureDoesNotPrintUsage(t *testing.T) {
	if !localDoctorCmd.SilenceUsage {
		t.Fatal("local doctor must set SilenceUsage so a failed check prints only results")
	}
}

func TestClaudeCodeTarget(t *testing.T) {
	h, ok := findHarness("claude-code")
	if !ok {
		t.Fatal("claude-code target missing")
	}
	home := t.TempDir()
	env := harnessEnv{goos: "linux", home: home}
	path := filepath.Join(home, ".claude.json")
	if h.path(env) != path {
		t.Fatalf("path %s", h.path(env))
	}
	if h.unverified(env) != "" {
		t.Fatal("default location is confirmed")
	}
	if h.unverified(harnessEnv{goos: "linux", home: home, claudeDir: "/x"}) != "" {
		t.Fatal("CLAUDE_CONFIG_DIR location is verified")
	}
	if got := h.path(harnessEnv{home: home, claudeDir: "/x"}); got != filepath.Join("/x", ".claude.json") {
		t.Fatalf("claudeDir path %s", got)
	}
	block := renderBlock(h, "/bin/citadel")
	for _, want := range []string{`"mcpServers"`, `"type": "stdio"`, `"command": "/bin/citadel"`, `"env": {}`} {
		if !strings.Contains(block, want) {
			t.Fatalf("block missing %s:\n%s", want, block)
		}
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	// Fresh file.
	if _, err := mergeHarnessConfig(h, path, "/bin/citadel", func(string) bool { return false }, false, now); err != nil {
		t.Fatal(err)
	}
	// Re-run is a no-op.
	if _, err := mergeHarnessConfig(h, path, "/bin/citadel", func(string) bool { return false }, false, now); !errors.Is(err, errAlreadyConfigured) {
		t.Fatalf("rerun: %v", err)
	}

	// Existing file with unrelated state: preserved byte-for-value.
	orig := `{"numStartups": 12345678901234567890, "projects": {"/a": {"allowedTools": [], "x": 1.50}}, "mcpServers": {"other": {"command": "o"}}, "note": "caf\u00e9"}`
	_ = os.WriteFile(path, []byte(orig), 0o600)
	if _, err := mergeHarnessConfig(h, path, "/bin/citadel", func(string) bool { return false }, false, now); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	for _, want := range []string{`12345678901234567890`, `1.50`, `"other"`, `caf\u00e9`, `"citadel"`} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("lost %s:\n%s", want, got)
		}
	}
	bak, err := os.ReadFile(path + ".bak-20260102T030405Z")
	if err != nil || string(bak) != orig {
		t.Fatalf("backup: %v %q", err, bak)
	}

	// A different citadel entry is declined without confirmation, replaced with it.
	_ = os.WriteFile(path, []byte(`{"mcpServers":{"citadel":{"command":"/old"}},"keep":true}`), 0o600)
	if _, err := mergeHarnessConfig(h, path, "/bin/citadel", func(string) bool { return false }, false, now); !errors.Is(err, errWriteDeclined) {
		t.Fatalf("decline: %v", err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "/old") {
		t.Fatal("declined merge must not write")
	}
	if _, err := mergeHarnessConfig(h, path, "/bin/citadel", func(string) bool { return true }, false, now); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"keep": true`) || strings.Contains(string(b), "/old") {
		t.Fatalf("replace: %s", b)
	}
}

func TestClaudeCodeDetectedByDoctorAndSetup(t *testing.T) {
	home := t.TempDir()
	env := harnessEnv{goos: "linux", home: home}
	exe := filepath.Join(home, "citadel")
	_ = os.WriteFile(exe, []byte("x"), 0o700)
	var out bytes.Buffer
	if err := runLocalConfig("claude-code", exe, env, true, true, false, strings.NewReader(""), &out, time.Now()); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range detectHarnessConfigs(env) {
		if s.Harness == "claude-code" {
			found = s.Found && s.Points && s.Command == exe
		}
	}
	if !found {
		t.Fatal("doctor detection must see the claude-code entry")
	}
	var app string
	for _, a := range setupApps(env) {
		if a.Name == "claude-code" {
			app = a.State
		}
	}
	if app != "connected" {
		t.Fatalf("setup page state %q", app)
	}
	// Without the file or a ~/.claude folder it reads as not found, not available.
	empty := harnessEnv{goos: "linux", home: t.TempDir()}
	for _, a := range setupApps(empty) {
		if a.Name == "claude-code" && a.State != "not_found" {
			t.Fatalf("empty home: %q", a.State)
		}
	}
}

func TestYesDoesNotReplaceDifferentEntry(t *testing.T) {
	for _, name := range []string{"claude-code", "codex"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			env := harnessEnv{goos: "linux", home: home}
			h, _ := findHarness(name)
			path := h.path(env)
			_ = os.MkdirAll(filepath.Dir(path), 0o700)
			old := `{"mcpServers":{"citadel":{"command":"/old"}}}`
			if name == "codex" {
				old = "[mcp_servers.citadel]\ncommand = '/old'\nargs = ['x']\n\n[other]\na = 1\n"
			}
			_ = os.WriteFile(path, []byte(old), 0o600)
			var out bytes.Buffer
			err := runLocalConfig(name, "/bin/citadel", env, true, true, false, strings.NewReader(""), &out, time.Now())
			if err == nil || !strings.Contains(err.Error(), "--replace") {
				t.Fatalf("want refusal naming --replace, got %v", err)
			}
			if b, _ := os.ReadFile(path); string(b) != old {
				t.Fatalf("file changed: %s", b)
			}
			if m, _ := filepath.Glob(path + ".bak-*"); len(m) != 0 {
				t.Fatalf("backup written on refusal: %v", m)
			}
			if err := runLocalConfig(name, "/bin/citadel", env, true, true, true, strings.NewReader(""), &out, time.Now()); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(path)
			if strings.Contains(string(b), "/old") || !strings.Contains(string(b), "/bin/citadel") {
				t.Fatalf("not replaced: %s", b)
			}
			if name == "codex" && !strings.Contains(string(b), "[other]") {
				t.Fatalf("other table lost: %s", b)
			}
			if m, _ := filepath.Glob(path + ".bak-*"); len(m) != 1 {
				t.Fatalf("want one backup: %v", m)
			}
		})
	}
}

func TestMergeRedoesWhenFileChangesBeforeRename(t *testing.T) {
	h, _ := findHarness("claude-code")
	path := filepath.Join(t.TempDir(), ".claude.json")
	_ = os.WriteFile(path, []byte(`{"a":1}`), 0o600)
	calls := 0
	beforeRenameHook = func(target string) {
		calls++
		if calls == 1 {
			_ = os.WriteFile(target, []byte(`{"a":1,"concurrent":true}`), 0o600)
		}
	}
	defer func() { beforeRenameHook = nil }()
	if _, err := mergeHarnessConfig(h, path, "/bin/citadel", nil, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "concurrent") || !strings.Contains(string(b), "citadel") {
		t.Fatalf("concurrent write lost or entry missing: %s", b)
	}
	// A file that never settles fails closed and is left as the other program wrote it.
	_ = os.WriteFile(path, []byte(`{"a":1}`), 0o600)
	n := 0
	beforeRenameHook = func(target string) { n++; _ = os.WriteFile(target, []byte(fmt.Sprintf(`{"n":%d}`, n)), 0o600) }
	if _, err := mergeHarnessConfig(h, path, "/bin/citadel", nil, false, time.Now()); err == nil || !strings.Contains(err.Error(), "keeps changing") {
		t.Fatalf("want fail closed, got %v", err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"n"`) {
		t.Fatalf("file clobbered: %s", b)
	}
}
