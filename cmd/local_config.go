// cmd/local_config.go
//
// `citadel local config <harness>`: print (and, with --write, merge) the MCP
// server entry that points an agent app at `citadel local mcp` (aceteam#13503
// S6). This file owns each harness's config location and shape. Update them
// here, not in the docs, when a harness moves its file. A location marked
// unverified is printed with that caveat.
//   - copilot: GitHub Copilot CLI, $COPILOT_HOME/mcp-config.json (default
//     ~/.copilot), {"mcpServers": {name: {"type": "local", "command", "args",
//     "tools": ["*"]}}}. VS Code's own mcp.json (a top-level "servers" key) is
//     a different file and is not written here.
//   - claude-desktop: %APPDATA%\Claude\claude_desktop_config.json (Windows),
//     ~/Library/Application Support/Claude/... (macOS); the Linux path is
//     unofficial. {"mcpServers": {name: {"command", "args"}}}
//   - opencode: $OPENCODE_CONFIG_DIR, else $XDG_CONFIG_HOME/opencode, else
//     ~/.config/opencode (all OSes), file opencode.jsonc if it exists else
//     opencode.json,
//     {"mcp": {"servers": {name: {"type": "local", "command": [exe, "local",
//     "mcp"]}}}} per https://opencode.ai/docs/mcp-servers/ and
//     https://opencode.ai/docs/config/ (the "V2 (latest)" docs; the older
//     flat "mcp": {name: ...} shape is refused, not rewritten). The docs name
//     Windows user path; the location follows opencode's own source
//     (packages/util/src/global-roots.ts). Needs opencode V2. A server connects unless "disabled": true.
//   - claude-code: user-scope MCP servers in ~/.claude.json (top-level
//     "mcpServers"), the entry `claude mcp add --scope user citadel -- <exe>
//     local mcp` writes: {"type": "stdio", "command", "args", "env": {}}. That
//     file also holds Claude Code's other state, so only the one entry is
//     touched. With $CLAUDE_CONFIG_DIR set the file is
//     $CLAUDE_CONFIG_DIR/.claude.json (checked against a real `claude mcp add`).
//   - codex: $CODEX_HOME/config.toml (default ~/.codex),
//     [mcp_servers.<name>] command = ..., args = [...]
package cmd

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	semver "github.com/Masterminds/semver/v3"
	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/spf13/cobra"
)

// localServerName is the key the entry is written under.
const localServerName = "citadel"

type harnessSpec struct {
	name   string
	title  string
	format string // "json" or "toml"
	// jsonKeys is the nested object path holding the servers (JSON only);
	// nil means ["mcpServers"].
	jsonKeys []string
	path     func(env harnessEnv) string
	entry    func(exe string) map[string]any
	// unverified explains why a location could not be confirmed for env, or "".
	unverified func(env harnessEnv) string
}

// harnessEnv is the injected view of the machine harness paths depend on.
type harnessEnv struct {
	goos        string
	home        string
	appData     string // %APPDATA% on Windows
	codexHome   string // $CODEX_HOME
	copilotDir  string // $COPILOT_HOME
	xdgConfig   string // $XDG_CONFIG_HOME
	opencodeDir string // $OPENCODE_CONFIG_DIR
	claudeDir   string // $CLAUDE_CONFIG_DIR
	// installPaths are the standard binary locations, in preference order.
	// systemHarnessEnv fills them from the real machine; tests inject temp
	// paths so they never inspect a real install directory.
	installPaths []string
	// runningExe is the path Citadel is running from, when known.
	runningExe string
	// readVersion reads a Citadel binary's release version. Nil uses
	// update.ReadExecutableVersion. Tests inject it to avoid real binaries.
	readVersion func(string) (string, error)
}

func systemHarnessEnv() harnessEnv {
	home, _ := platform.UserHomeDir()
	goos := runtime.GOOS
	env := harnessEnv{
		goos: goos, home: home, appData: os.Getenv("APPDATA"),
		codexHome: os.Getenv("CODEX_HOME"), copilotDir: os.Getenv("COPILOT_HOME"),
		xdgConfig: os.Getenv("XDG_CONFIG_HOME"), opencodeDir: os.Getenv("OPENCODE_CONFIG_DIR"),
		claudeDir: os.Getenv("CLAUDE_CONFIG_DIR"),
	}
	env.installPaths = standardInstallPaths(goos, home, os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramFiles"))
	return env
}

// standardInstallPaths lists where each installer puts the Citadel binary, in
// preference order. localAppData and programFiles are passed in (rather than
// read here) so a set LOCALAPPDATA is never replaced by the home fallback and
// tests can exercise the shape without touching a real install root.
func standardInstallPaths(goos, home, localAppData, programFiles string) []string {
	switch goos {
	case "windows":
		if localAppData == "" {
			localAppData = filepath.Join(home, "AppData", "Local")
		}
		paths := []string{filepath.Join(localAppData, "Citadel", "citadel.exe")}
		if programFiles != "" {
			paths = append(paths, filepath.Join(programFiles, "Citadel", "citadel.exe"))
		}
		return paths
	case "darwin":
		return []string{
			filepath.Join("/usr/local/bin", "citadel"),
			filepath.Join("/opt/homebrew/bin", "citadel"),
			filepath.Join(home, ".local", "bin", "citadel"),
		}
	default:
		return []string{
			filepath.Join("/usr/local/bin", "citadel"),
			filepath.Join(home, ".local", "bin", "citadel"),
		}
	}
}

var localArgs = []string{"local", "mcp"}

var harnesses = []harnessSpec{
	{
		name: "copilot", title: "GitHub Copilot CLI", format: "json",
		path: func(e harnessEnv) string {
			if e.copilotDir != "" {
				return filepath.Join(e.copilotDir, "mcp-config.json")
			}
			return filepath.Join(e.home, ".copilot", "mcp-config.json")
		},
		entry: func(exe string) map[string]any {
			return map[string]any{"type": "local", "command": exe, "args": localArgs, "tools": []string{"*"}}
		},
		unverified: func(harnessEnv) string { return "" },
	},
	{
		name: "claude-desktop", title: "Claude Desktop", format: "json",
		path: func(e harnessEnv) string {
			switch e.goos {
			case "windows":
				root := e.appData
				if root == "" {
					root = filepath.Join(e.home, "AppData", "Roaming")
				}
				return filepath.Join(root, "Claude", "claude_desktop_config.json")
			case "darwin":
				return filepath.Join(e.home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
			default:
				return filepath.Join(e.home, ".config", "Claude", "claude_desktop_config.json")
			}
		},
		entry: func(exe string) map[string]any { return map[string]any{"command": exe, "args": localArgs} },
		unverified: func(e harnessEnv) string {
			if e.goos != "windows" && e.goos != "darwin" {
				return "Claude Desktop has no official Linux build; this path is the community one"
			}
			return ""
		},
	},
	{
		name: "opencode", title: "opencode", format: "json",
		jsonKeys: []string{"mcp", "servers"},
		path: func(e harnessEnv) string {
			dir := filepath.Join(e.home, ".config", "opencode")
			if e.opencodeDir != "" {
				dir = e.opencodeDir
			} else if e.xdgConfig != "" {
				dir = filepath.Join(e.xdgConfig, "opencode")
			}
			// opencode.jsonc takes precedence over opencode.json when present.
			if _, err := os.Stat(filepath.Join(dir, "opencode.jsonc")); err == nil {
				return filepath.Join(dir, "opencode.jsonc")
			}
			return filepath.Join(dir, "opencode.json")
		},
		entry: func(exe string) map[string]any {
			return map[string]any{"type": "local", "command": append([]string{exe}, localArgs...)}
		},
		unverified: func(harnessEnv) string { return "" },
	},
	{
		name: "claude-code", title: "Claude Code", format: "json",
		path: func(e harnessEnv) string {
			if e.claudeDir != "" {
				return filepath.Join(e.claudeDir, ".claude.json")
			}
			return filepath.Join(e.home, ".claude.json")
		},
		entry: func(exe string) map[string]any {
			return map[string]any{"type": "stdio", "command": exe, "args": localArgs, "env": map[string]string{}}
		},
		unverified: func(harnessEnv) string { return "" },
	},
	{
		name: "codex", title: "Codex", format: "toml",
		path: func(e harnessEnv) string {
			if e.codexHome != "" {
				return filepath.Join(e.codexHome, "config.toml")
			}
			return filepath.Join(e.home, ".codex", "config.toml")
		},
		entry:      func(exe string) map[string]any { return map[string]any{"command": exe, "args": localArgs} },
		unverified: func(harnessEnv) string { return "" },
	},
}

func findHarness(name string) (harnessSpec, bool) {
	for _, h := range harnesses {
		if h.name == name {
			return h, true
		}
	}
	return harnessSpec{}, false
}

func harnessNames() []string {
	var n []string
	for _, h := range harnesses {
		n = append(n, h.name)
	}
	return n
}

// tomlString renders s as a TOML string: a literal string when possible (no
// escaping of Windows backslashes), otherwise a basic string.
func tomlString(s string) string {
	if !strings.ContainsAny(s, "'\n\r") {
		return "'" + s + "'"
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// renderBlock is what the user pastes: the whole file shape for JSON harnesses,
// the table for Codex.
func renderBlock(h harnessSpec, exe string) string {
	if h.format == "toml" {
		args := make([]string, len(localArgs))
		for i, a := range localArgs {
			args[i] = tomlString(a)
		}
		return fmt.Sprintf("[mcp_servers.%s]\ncommand = %s\nargs = [%s]\n", localServerName, tomlString(exe), strings.Join(args, ", "))
	}
	var doc any = map[string]any{localServerName: h.entry(exe)}
	keys := h.keyPath()
	for i := len(keys) - 1; i >= 0; i-- {
		doc = map[string]any{keys[i]: doc}
	}
	b, _ := marshalNoEscape(doc, "  ")
	return string(b) + "\n"
}

func (h harnessSpec) keyPath() []string {
	if len(h.jsonKeys) > 0 {
		return h.jsonKeys
	}
	return []string{"mcpServers"}
}

func marshalNoEscape(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

var errWriteDeclined = errors.New("nothing written")

// errAlreadyConfigured means the file already has exactly this entry.
var errAlreadyConfigured = errors.New("already configured")

// orderedObject is a JSON object kept as (key, raw value) pairs, so a merge
// leaves every other value byte-for-byte (numbers, escapes) and key order.
type orderedObject struct {
	keys []string
	vals []json.RawMessage
}

func parseOrderedObject(data []byte) (*orderedObject, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("top level is not a JSON object")
	}
	o := &orderedObject{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := kt.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		o.keys = append(o.keys, key)
		o.vals = append(o.vals, raw)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	// dec.More() reports false when the next token is `}` or `]` even at the
	// top level, so read the next token explicitly: {"a":1}} is garbage, not
	// a JSON document (#1585).
	if _, err := dec.Token(); err == nil {
		return nil, errors.New("trailing data after the JSON object")
	} else if !errors.Is(err, io.EOF) {
		return nil, err
	}
	return o, nil
}

func (o *orderedObject) get(key string) (json.RawMessage, bool) {
	for i, k := range o.keys {
		if k == key {
			return o.vals[i], true
		}
	}
	return nil, false
}

func (o *orderedObject) set(key string, v json.RawMessage) {
	for i, k := range o.keys {
		if k == key {
			o.vals[i] = v
			return
		}
	}
	o.keys = append(o.keys, key)
	o.vals = append(o.vals, v)
}

func (o *orderedObject) marshal() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := marshalNoEscape(k, "")
		b.Write(kb)
		b.WriteByte(':')
		b.Write(o.vals[i])
	}
	b.WriteByte('}')
	return b.Bytes()
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	da := json.NewDecoder(bytes.NewReader(a))
	da.UseNumber()
	db := json.NewDecoder(bytes.NewReader(b))
	db.UseNumber()
	return da.Decode(&x) == nil && db.Decode(&y) == nil && reflect.DeepEqual(x, y)
}

// hasFlatServerEntries reports whether an opencode "mcp" object holds V1-style
// server entries. "timeout" and "servers" are V2 keys, never entries.
func hasFlatServerEntries(mcp *orderedObject) bool {
	for i, k := range mcp.keys {
		if k == "timeout" || k == "servers" {
			continue
		}
		if o, err := parseOrderedObject(mcp.vals[i]); err == nil {
			if _, ok := o.get("type"); ok {
				return true
			}
			if _, ok := o.get("command"); ok {
				return true
			}
		}
	}
	return false
}

// mergeJSON returns old with the citadel entry set under the nested object
// path keys, preserving every other key, value and order.
func mergeJSON(path string, old []byte, keys []string, want map[string]any, confirm func(string) bool) ([]byte, error) {
	root := &orderedObject{}
	if len(bytes.TrimSpace(old)) > 0 {
		var err error
		if root, err = parseOrderedObject(old); err != nil {
			return nil, fmt.Errorf("%s is not strict JSON (%v). Comments and trailing commas are not rewritten safely; paste the block by hand", path, err)
		}
	}
	// chain[i] is the object at keys[:i]; chain[0] is root.
	chain := []*orderedObject{root}
	for i, k := range keys {
		next := &orderedObject{}
		if raw, ok := chain[i].get(k); ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			var err error
			if next, err = parseOrderedObject(raw); err != nil {
				return nil, fmt.Errorf("%s has a %q value that is not an object; paste the block by hand", path, k)
			}
		} else if k == "servers" && i > 0 && keys[i-1] == "mcp" && hasFlatServerEntries(chain[i]) {
			// opencode V1's flat layout ("mcp": {name: {type, ...}}) is a
			// different schema; adding "servers" beside real entries would
			// break V1 binaries only.
			return nil, fmt.Errorf("%s uses an mcp layout without a \"servers\" object; add the entry by hand", path)
		}
		chain = append(chain, next)
	}
	servers := chain[len(keys)]
	wantRaw, err := marshalNoEscape(want, "")
	if err != nil {
		return nil, err
	}
	if cur, ok := servers.get(localServerName); ok {
		if jsonEqual(cur, wantRaw) {
			return nil, errAlreadyConfigured
		}
		if !confirm(fmt.Sprintf("%s already has a different %q server entry. Replace it?", path, localServerName)) {
			return nil, errWriteDeclined
		}
	}
	servers.set(localServerName, wantRaw)
	for i := len(keys) - 1; i >= 0; i-- {
		chain[i].set(keys[i], chain[i+1].marshal())
	}
	var out bytes.Buffer
	if err := json.Indent(&out, root.marshal(), "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// inlineMCPServers matches a top-level `mcp_servers = { ... }` assignment.
var inlineMCPServers = regexp.MustCompile(`^(mcp_servers|"mcp_servers"|'mcp_servers')[ \t]*=[ \t]*\{`)

// hasTopLevelInlineMCPServers reports whether a TOML config assigns
// mcp_servers to an inline table at the top level. Unlike a bare line regex,
// it skips multi-line strings and stops at the first [table] header, so the
// text cannot match inside a string or under another table (#1585). If it
// under-matches, the re-parse in appendTOMLBlock still refuses the merge.
func hasTopLevelInlineMCPServers(data []byte) bool {
	topLevel := true
	inMulti := ""
	for _, line := range strings.Split(string(data), "\n") {
		if inMulti != "" {
			if strings.Contains(line, inMulti) {
				inMulti = ""
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			topLevel = false
		}
		if topLevel && inlineMCPServers.MatchString(trimmed) {
			return true
		}
		// Track a multi-line string opening on this line: an odd number of
		// triple quotes leaves the rest of the file inside the string.
		if (strings.Count(line, `"""`)+strings.Count(line, "'''"))%2 == 1 {
			if strings.Index(line, `"""`) >= 0 && (strings.Index(line, "'''") < 0 || strings.Index(line, `"""`) < strings.Index(line, "'''")) {
				inMulti = `"""`
			} else {
				inMulti = "'''"
			}
		}
	}
	return false
}

// mergeTOML parses the Codex config, so an existing citadel server in any TOML
// form is found. An identical entry is a no-op; a different one is refused
// (the file is not rewritten, so its comments stay); otherwise the table is
// appended and the result must still parse.
func mergeTOML(path string, old []byte, h harnessSpec, exe string, replace bool) ([]byte, error) {
	var doc map[string]any
	if _, err := toml.Decode(string(old), &doc); err != nil {
		return nil, fmt.Errorf("%s is not valid TOML (%v); fix it or paste the block by hand", path, err)
	}
	if servers, ok := doc["mcp_servers"].(map[string]any); ok {
		if _, has := servers[localServerName]; !has && hasTopLevelInlineMCPServers(old) {
			// TOML inline tables are closed; appending [mcp_servers.citadel]
			// would be invalid for Codex's parser even though some accept it.
			return nil, fmt.Errorf("%s defines mcp_servers as an inline table, which cannot be extended; add the entry inside it by hand", path)
		}
		if cur, ok := servers[localServerName].(map[string]any); ok {
			cmd, _ := cur["command"].(string)
			if cmd == exe && reflect.DeepEqual(stringList(cur["args"]), localArgs) {
				return nil, errAlreadyConfigured
			}
			if !replace {
				return nil, fmt.Errorf("%s already defines mcp_servers.%s differently; edit it to match the block above, or re-run with --replace", path, localServerName)
			}
			stripped, ok := stripTOMLServerTable(old)
			if !ok {
				return nil, fmt.Errorf("%s defines mcp_servers.%s in a form --replace cannot rewrite; edit it to match the block above", path, localServerName)
			}
			return appendTOMLBlock(path, stripped, h, exe)
		}
	} else if _, exists := doc["mcp_servers"]; exists {
		return nil, fmt.Errorf("%s has an mcp_servers value that is not a table; paste the block by hand", path)
	}
	return appendTOMLBlock(path, old, h, exe)
}

// tomlCitadelHeader matches the header of the citadel table or one of its
// sub-tables.
var tomlCitadelHeader = regexp.MustCompile(`^\[\s*mcp_servers\s*\.\s*["']?citadel["']?\s*(\.[^\]]*)?\]\s*(#.*)?$`)

// stripTOMLServerTable removes the [mcp_servers.citadel] table (and its
// sub-tables) from standard table syntax. It reports false for any other form.
func stripTOMLServerTable(old []byte) ([]byte, bool) {
	lines := strings.SplitAfter(string(old), "\n")
	var out []string
	skipping, found := false, false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") {
			skipping = tomlCitadelHeader.MatchString(t)
			found = found || skipping
		}
		if !skipping {
			out = append(out, l)
		}
	}
	return []byte(strings.Join(out, "")), found
}

func appendTOMLBlock(path string, old []byte, h harnessSpec, exe string) ([]byte, error) {
	next := append([]byte{}, old...)
	if len(next) > 0 && !bytes.HasSuffix(next, []byte("\n")) {
		next = append(next, '\n')
	}
	if len(next) > 0 {
		next = append(next, '\n')
	}
	next = append(next, renderBlock(h, exe)...)
	var check map[string]any
	if _, err := toml.Decode(string(next), &check); err != nil {
		return nil, fmt.Errorf("adding the entry to %s would make it invalid TOML (%v); paste the block by hand", path, err)
	}
	return next, nil
}

func stringList(v any) []string {
	a, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(a))
	for _, x := range a {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

func randSuffix() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// writeExclusive creates path (which must not exist) with data and mode.
func writeExclusive(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// splitBOM separates a leading UTF-8 byte order mark (Windows PowerShell 5.1
// writes one) from the content. Other encodings are refused by name, because
// parsing them as UTF-8 would fail confusingly or corrupt the file.
func splitBOM(path string, data []byte) (content []byte, bom bool, err error) {
	switch {
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE, 0x00, 0x00}):
		return nil, false, fmt.Errorf("%s is encoded as UTF-32 (little endian); re-save it as UTF-8 or paste the block by hand", path)
	case bytes.HasPrefix(data, []byte{0x00, 0x00, 0xFE, 0xFF}):
		return nil, false, fmt.Errorf("%s is encoded as UTF-32 (big endian); re-save it as UTF-8 or paste the block by hand", path)
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}):
		return nil, false, fmt.Errorf("%s is encoded as UTF-16 (little endian); re-save it as UTF-8 or paste the block by hand", path)
	case bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		return nil, false, fmt.Errorf("%s is encoded as UTF-16 (big endian); re-save it as UTF-8 or paste the block by hand", path)
	case bytes.HasPrefix(data, utf8BOM):
		return data[len(utf8BOM):], true, nil
	}
	return data, false, nil
}

// mergeHarnessConfig writes the entry into the harness file, keeping every
// other setting. A symlinked config (dotfile managers) is written through to
// its target, and the file's mode is kept. A backup of the previous file is
// kept beside it. It returns the path written, or errAlreadyConfigured.
// mergeMaxAttempts bounds the redo when the file changes under us.
const mergeMaxAttempts = 3

// beforeRenameHook lets a test change the file between the merge and the rename.
var beforeRenameHook func(target string)

func mergeHarnessConfig(h harnessSpec, path, exe string, confirm func(string) bool, replace bool, now time.Time) (string, error) {
	target := path
	mode := os.FileMode(0o600)
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return "", fmt.Errorf("%s is a symlink whose target cannot be resolved (%v); fix the link or paste the block by hand", path, err)
			}
			target = resolved
			if fi, err = os.Stat(target); err != nil {
				return "", err
			}
		}
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("%s is not a regular file; paste the block by hand", path)
		}
		mode = fi.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", err
	}
	// Another program (Claude Code rewrites ~/.claude.json while running) may
	// change the file between our read and the rename. Re-read just before the
	// rename and redo the merge if it moved; give up after a few tries.
	for attempt := 0; attempt < mergeMaxAttempts; attempt++ {
		old, err := os.ReadFile(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("read %s: %w", target, err)
		}
		content, hadBOM, err := splitBOM(path, old)
		if err != nil {
			return "", err
		}
		var next []byte
		if h.format == "toml" {
			next, err = mergeTOML(path, content, h, exe, replace)
		} else {
			next, err = mergeJSON(path, content, h.keyPath(), h.entry(exe), confirm)
		}
		if err != nil {
			return "", err
		}
		if hadBOM {
			// Keep the file's own choice; the backup below stays the original bytes.
			next = append(append([]byte{}, utf8BOM...), next...)
		}
		if len(old) > 0 {
			backup := target + ".bak-" + now.UTC().Format("20060102T150405Z")
			if err := writeExclusive(backup, old, mode); err != nil {
				backup = backup + "-" + randSuffix()
				if err := writeExclusive(backup, old, mode); err != nil {
					return "", fmt.Errorf("back up %s: %w", target, err)
				}
			}
		}
		tmp := target + ".citadel-tmp-" + randSuffix()
		if err := writeExclusive(tmp, next, mode); err != nil {
			return "", err
		}
		if beforeRenameHook != nil {
			beforeRenameHook(target)
		}
		cur, err := os.ReadFile(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(tmp)
			return "", fmt.Errorf("read %s: %w", target, err)
		}
		if !bytes.Equal(cur, old) {
			_ = os.Remove(tmp)
			continue
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Remove(tmp)
			return "", err
		}
		return target, nil
	}
	return "", fmt.Errorf("%s keeps changing while Citadel edits it (another program is writing it); nothing was written. Close that program and run the command again", path)
}

// citadelExecutable is the absolute path of this binary, so a GUI-launched
// harness that does not see an updated PATH can still start it. A Homebrew
// install gets its stable bin symlink, not the versioned Cellar path a
// `brew upgrade` deletes.
func citadelExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if runtime.GOOS == "darwin" {
		if stable, ok := update.StableDarwinExecPath(exe); ok {
			return stable, nil
		}
	}
	return filepath.Abs(exe)
}

// readBinaryVersion returns a Citadel binary's release version, using the
// injected reader when a test supplies one.
func readBinaryVersion(path string, env harnessEnv) (string, error) {
	if env.readVersion != nil {
		return env.readVersion(path)
	}
	meta, err := update.ReadExecutableVersion(path)
	if err != nil {
		return "", err
	}
	return meta.Version, nil
}

func sameExecutablePath(a, b, goos string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// isDarwinAppHelper reports whether path is the helper shipped inside a macOS
// app bundle. That helper is an installed location: rewriting it to
// /usr/local/bin would break the app's own update path.
func isDarwinAppHelper(path, goos string) bool {
	if goos != "darwin" {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(path))
	return strings.Contains(clean, ".app/Contents/MacOS/")
}

// isInstalledExecutable reports whether the running binary is already at a
// standard install location (or is the macOS app helper).
func isInstalledExecutable(exe string, env harnessEnv) bool {
	if isDarwinAppHelper(exe, env.goos) {
		return true
	}
	for _, p := range env.installPaths {
		if sameExecutablePath(exe, p, env.goos) {
			return true
		}
	}
	return false
}

type installedCopy struct {
	path    string
	version string
}

// regularInstallTarget resolves an install path for metadata inspection. A
// Homebrew install is a stable bin/citadel symlink into the versioned Cellar;
// version reading refuses symlinks on purpose, so inspect the resolved file
// while the harness entry keeps the stable symlink path. It reports false when
// the path or its target is not a regular file.
func regularInstallTarget(path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	return resolved, true
}

// existingInstalledCopies returns the standard install paths that exist and
// carry readable Citadel metadata, in preference order.
func existingInstalledCopies(exe string, env harnessEnv) []installedCopy {
	var out []installedCopy
	for _, p := range env.installPaths {
		if sameExecutablePath(exe, p, env.goos) {
			continue
		}
		target, ok := regularInstallTarget(p)
		if !ok {
			continue
		}
		version, err := readBinaryVersion(target, env)
		if err != nil {
			continue
		}
		out = append(out, installedCopy{path: p, version: version})
	}
	return out
}

// installVersionOlder compares two release versions. Unknown or unparseable
// versions (including a development build) are not called older.
func installVersionOlder(installed, running string) bool {
	if !knownReleaseVersion(installed) || !knownReleaseVersion(running) {
		return false
	}
	if strings.EqualFold(installed, running) {
		return false
	}
	iv, ierr := semver.NewVersion(strings.TrimPrefix(installed, "v"))
	rv, rerr := semver.NewVersion(strings.TrimPrefix(running, "v"))
	if ierr != nil || rerr != nil {
		return false
	}
	return iv.LessThan(rv)
}

func knownReleaseVersion(v string) bool {
	return v != "" && !strings.EqualFold(v, "dev")
}

// resolveHarnessExecutable picks the path a harness entry should use. A binary
// already at an install location is kept. A binary run from elsewhere uses an
// installed copy only when that copy is the same version or newer; otherwise
// it keeps the running path and explains why updates will miss it.
func resolveHarnessExecutable(exe string, env harnessEnv) (path, note, warning string) {
	if isInstalledExecutable(exe, env) {
		return exe, "", ""
	}
	copies := existingInstalledCopies(exe, env)
	if len(copies) == 0 {
		return exe, "", missingInstallWarning(exe, env)
	}
	runningVersion, err := readBinaryVersion(exe, env)
	if err != nil {
		runningVersion = ""
	}
	for _, copy := range copies {
		if !installVersionOlder(copy.version, runningVersion) {
			return copy.path, fmt.Sprintf("Using the installed copy at %s instead of the running binary %s.", copy.path, exe), ""
		}
	}
	old := copies[0]
	return exe, "", fmt.Sprintf("the installed copy at %s is older (%s) than the running binary %s (%s); keeping %s; updates will not reach this entry through the installed copy", old.path, old.version, exe, runningVersion, exe)
}

func missingInstallWarning(exe string, env harnessEnv) string {
	if len(env.installPaths) == 0 {
		return ""
	}
	return fmt.Sprintf("Citadel is not installed in a standard location (%s); this entry will run %s, so Citadel updates will not reach it", strings.Join(env.installPaths, ", "), exe)
}

var (
	localConfigWrite   bool
	localConfigYes     bool
	localConfigReplace bool
)

var localConfigCmd = &cobra.Command{
	Use:       "config <" + strings.Join(harnessNames(), "|") + "> | uploads <on|off|status>",
	Short:     "Connect an agent app, or configure local file uploads",
	Args:      localConfigArgs,
	ValidArgs: append(harnessNames(), "uploads"),
	RunE: func(cmd *cobra.Command, args []string) error {
		if args[0] == "uploads" {
			if cmd.Flags().Changed("write") || cmd.Flags().Changed("yes") {
				return errors.New("config uploads does not use harness --write or --yes flags")
			}
			return runLocalUploadsConfig(localStateDir(), os.Getenv("CITADEL_LOCAL_UPLOADS"), args[1], cmd.OutOrStdout())
		}
		exe, err := citadelExecutable()
		if err != nil {
			return fmt.Errorf("find the citadel executable: %w", err)
		}
		return runLocalConfig(args[0], exe, systemHarnessEnv(), localConfigWrite, localConfigYes, localConfigReplace, cmd.InOrStdin(), cmd.OutOrStdout(), time.Now())
	},
}

func localConfigArgs(_ *cobra.Command, args []string) error {
	if len(args) > 0 && args[0] == "uploads" {
		if len(args) != 2 || (args[1] != "on" && args[1] != "off" && args[1] != "status") {
			return errors.New("use citadel local config uploads on|off|status")
		}
		return nil
	}
	return cobra.ExactArgs(1)(nil, args)
}

func runLocalUploadsConfig(dir, environment, value string, out io.Writer) error {
	if value != "status" {
		if err := localcobrowse.WriteUploadSetting(dir, value); err != nil {
			return err
		}
	}
	st := localcobrowse.NewUploadSettings(dir, environment).Status()
	fmt.Fprintln(out, "Effective status for this shell's environment (a running owner keeps its startup environment):")
	fmt.Fprintln(out, st.Reason)
	if st.Warning != "" {
		fmt.Fprintln(out, "Warning:", st.Warning)
	}
	return nil
}

func init() {
	localConfigCmd.Flags().BoolVar(&localConfigWrite, "write", false, "merge the entry into the harness's config file (asks first; keeps a backup)")
	localConfigCmd.Flags().BoolVarP(&localConfigYes, "yes", "y", false, "with --write, do not ask")
	localConfigCmd.Flags().BoolVar(&localConfigReplace, "replace", false, "with --write, overwrite a different existing citadel entry (--yes alone never does)")
	localCmd.AddCommand(localConfigCmd)
}

func runLocalConfig(name, exe string, env harnessEnv, write, yes, replace bool, in io.Reader, out io.Writer, now time.Time) error {
	h, ok := findHarness(name)
	if !ok {
		names := harnessNames()
		sort.Strings(names)
		return fmt.Errorf("unknown harness %q; choose one of: %s", name, strings.Join(names, ", "))
	}
	path := h.path(env)
	entryExe, note, warning := resolveHarnessExecutable(exe, env)
	fmt.Fprintf(out, "%s reads its MCP servers from:\n  %s\n", h.title, path)
	if note := h.unverified(env); note != "" {
		fmt.Fprintf(out, "  (unverified: %s)\n", note)
	}
	if h.name == "copilot" {
		fmt.Fprintln(out, "  (VS Code keeps its own MCP servers in mcp.json under a \"servers\" key; this file is the Copilot CLI's.)")
	}
	if note != "" {
		fmt.Fprintln(out, note)
	}
	if warning != "" {
		fmt.Fprintln(out, "Warning:", warning)
	}
	fmt.Fprintf(out, "\nAdd this entry:\n\n%s\n", renderBlock(h, entryExe))
	if !write {
		fmt.Fprintf(out, "Would write this entry to %s if you re-run with --write (a backup is kept). Then restart %s.\n", path, h.title)
		return nil
	}
	reader := bufio.NewReader(in)
	confirm := func(q string) bool {
		if yes {
			return true
		}
		fmt.Fprintf(out, "%s [y/N] ", q)
		line, _ := reader.ReadString('\n')
		line = strings.ToLower(strings.TrimSpace(line))
		return line == "y" || line == "yes"
	}
	if !confirm(fmt.Sprintf("Write this entry to %s?", path)) {
		fmt.Fprintln(out, "Nothing written.")
		return nil
	}
	// --yes answers only the question above. Overwriting a different existing
	// entry needs --replace, or an answer typed at the prompt.
	refusedReplace := false
	replaceConfirm := func(q string) bool {
		if replace {
			return true
		}
		if yes {
			refusedReplace = true
			return false
		}
		return confirm(q)
	}
	written, err := mergeHarnessConfig(h, path, entryExe, replaceConfirm, replace, now)
	switch {
	case errors.Is(err, errAlreadyConfigured):
		fmt.Fprintf(out, "%s already has this entry; nothing to change.\n", path)
		return nil
	case errors.Is(err, errWriteDeclined) && refusedReplace:
		return fmt.Errorf("%s already has a different %q entry, so nothing was written. To overwrite it, run again with --replace", path, localServerName)
	case errors.Is(err, errWriteDeclined):
		fmt.Fprintln(out, "Nothing written.")
		return nil
	case err != nil:
		return err
	}
	fmt.Fprintf(out, "Wrote %s. Restart %s to load it.\n", written, h.title)
	return nil
}

// quoteExe renders the executable for a command the user can paste.
func quoteExe(exe string) string {
	if strings.ContainsAny(exe, " \t") {
		return "& \"" + exe + "\""
	}
	return exe
}

// harnessConfigStatus is one harness's state for `citadel local doctor`.
type harnessConfigStatus struct {
	Harness string
	Path    string
	Found   bool
	// Points is true when the file has a server entry whose command is an
	// existing executable and whose args are exactly ["local", "mcp"].
	Points bool
	// Command is that entry's command (for the doctor line).
	Command string
	// Warning explains why an otherwise working entry still needs attention
	// (it runs an old download or an older installed version), or "".
	Warning string
}

// entryPoints reports whether a server entry runs `<existing exe> local mcp`.
func entryPoints(command string, args []string, exists func(string) bool) bool {
	return command != "" && reflect.DeepEqual(args, localArgs) && exists(command)
}

// harnessCommandWarning flags an entry that runs a binary other than the
// running one or an installed copy, or an installed copy older than the
// running binary. With no injected discovery it stays quiet.
func harnessCommandWarning(command string, env harnessEnv) string {
	if env.runningExe == "" && len(env.installPaths) == 0 {
		return ""
	}
	if env.runningExe != "" && sameExecutablePath(command, env.runningExe, env.goos) {
		return ""
	}
	installed := isDarwinAppHelper(command, env.goos)
	if !installed {
		for _, p := range env.installPaths {
			if _, ok := regularInstallTarget(p); !ok {
				continue
			}
			if sameExecutablePath(command, p, env.goos) {
				installed = true
				break
			}
		}
	}
	if installed {
		return olderInstalledCommandWarning(command, env)
	}
	expected := env.runningExe
	if expected == "" {
		expected = strings.Join(env.installPaths, " or ")
	}
	if expected == "" {
		return ""
	}
	return fmt.Sprintf("runs %s, not the current or installed binary (%s)", command, expected)
}

func olderInstalledCommandWarning(command string, env harnessEnv) string {
	if env.runningExe == "" {
		return ""
	}
	runningVersion, err := readBinaryVersion(env.runningExe, env)
	if err != nil || !knownReleaseVersion(runningVersion) {
		return ""
	}
	commandPath := command
	if target, ok := regularInstallTarget(command); ok {
		commandPath = target
	}
	commandVersion, err := readBinaryVersion(commandPath, env)
	if err != nil || commandVersion == "" {
		return ""
	}
	if installVersionOlder(commandVersion, runningVersion) {
		return fmt.Sprintf("runs %s, version %s, older than the running binary %s (%s)", command, commandVersion, env.runningExe, runningVersion)
	}
	return ""
}

// detectHarnessConfigs reports which harness config files exist and whether
// one of their servers runs `citadel local mcp` from an existing executable.
func detectHarnessConfigs(env harnessEnv) []harnessConfigStatus {
	exists := func(p string) bool {
		fi, err := os.Stat(p)
		if err == nil && fi.Mode().IsRegular() {
			return true
		}
		// A bare command may rely on PATH (the docs' `citadel` entry);
		// exec.LookPath resolves it the way a shell would (#1585).
		if !filepath.IsAbs(p) {
			if _, err := exec.LookPath(p); err == nil {
				return true
			}
		}
		return false
	}
	var out []harnessConfigStatus
	for _, h := range harnesses {
		st := harnessConfigStatus{Harness: h.name, Path: h.path(env)}
		data, err := os.ReadFile(st.Path)
		if err != nil {
			out = append(out, st)
			continue
		}
		st.Found = true
		if c, _, err := splitBOM(st.Path, data); err == nil {
			data = c
		}
		var servers map[string]any
		if h.format == "toml" {
			var doc map[string]any
			if _, err := toml.Decode(string(data), &doc); err == nil {
				servers, _ = doc["mcp_servers"].(map[string]any)
			}
		} else {
			var doc map[string]any
			if json.Unmarshal(data, &doc) == nil {
				cur := doc
				for _, k := range h.keyPath() {
					cur, _ = cur[k].(map[string]any)
				}
				servers = cur
			}
		}
		for _, v := range servers {
			e, _ := v.(map[string]any)
			if d, _ := e["disabled"].(bool); d {
				continue // a disabled server never connects
			}
			cmd, _ := e["command"].(string)
			args := stringList(e["args"])
			if list, ok := e["command"].([]any); ok && len(list) > 0 {
				// opencode: command is [exe, args...].
				all := stringList(list)
				cmd, args = all[0], all[1:]
			}
			if entryPoints(cmd, args, exists) {
				st.Points, st.Command = true, cmd
				st.Warning = harnessCommandWarning(cmd, env)
				break
			}
		}
		out = append(out, st)
	}
	return out
}
