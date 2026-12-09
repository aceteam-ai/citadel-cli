package lanerun

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Per-test outcomes a parser reports. Only an explicit pass record is a pass: a
// test that is missing, skipped or inside a package that did not build is not.
const (
	statusPass = "pass"
	statusFail = "fail"
	statusSkip = "skip"
)

// parsedRun is what one test command's output says.
type parsedRun struct {
	Results map[string]string
	// BuildFailed is true when a target did not build or collect.
	BuildFailed bool
	// Unreadable is true when the output could not be read to the end.
	Unreadable bool
}

// adapter is the code half of a toolchain row. The row (profile.go's closed
// table) owns the commands; the adapter owns how a toolchain's output, file
// layout and target syntax are read, and it is selected only by the row's id.
type adapter interface {
	id() string
	// targetRule is the row's TargetRule this adapter implements; a mismatch is
	// an internal error rather than a silent disagreement.
	targetRule() string
	// lockFiles are the repository-root lock files: protected from a patch and
	// restored to their base content before any command runs.
	lockFiles() []string
	isTestFile(rel string) bool
	validTarget(t string) bool
	validTestID(id string) bool
	// selectTargets maps changed paths to the targets that cover them; exists
	// reports whether a repository-relative path is present in the tree.
	selectTargets(changed []string, exists func(rel string) bool) []string
	// meta reads what the parser needs from the base tree.
	meta(work string) string
	parse(out []byte, exitCode int, meta string) parsedRun
	// touchedNames are the test function names a patch adds or whose hunk it
	// changes.
	touchedNames(patch []byte) map[string]bool
	// touched reports whether a test id belongs to a changed test file and one
	// of the touched names.
	touched(id string, names map[string]bool, changedTestFiles map[string]bool) bool
	// extraEnv is the toolchain's environment on top of the common one.
	extraEnv(d runDirs) []string
}

// runDirs are the per-run directories commands use; all are inside the run
// directory except the operator-supplied pre-warmed caches.
type runDirs struct {
	home, tmp, venv, gopath  string
	goModCache, goBuildCache string
	uvCache                  string
}

var adapters = map[string]adapter{"go": goAdapter{}, "python_uv": pyAdapter{}}

func adapterFor(tc Toolchain) (adapter, *Refusal) {
	ad, ok := adapters[tc.ID]
	if !ok || ad.targetRule() != tc.TargetRule {
		return nil, refuse(ReasonToolchainUnknown, "no scoring adapter for this toolchain")
	}
	return ad, nil
}

// buildCommand renders a row's argv: the program and its subcommand, then the
// offline arguments (when the profile says offline), then the rest of the
// template with the result arguments and the targets in place of the token.
// Targets are separate argv elements and are never joined into a string.
func buildCommand(tc Toolchain, template []string, offline bool, targets []string) []string {
	if len(template) < 2 {
		return nil
	}
	out := []string{template[0], template[1]}
	if offline {
		out = append(out, tc.OfflineArgs...)
	}
	for _, a := range template[2:] {
		if a == TargetsToken {
			out = append(out, tc.ResultArgs...)
			out = append(out, targets...)
			continue
		}
		out = append(out, a)
	}
	return out
}

func buildSetup(tc Toolchain, offline bool) []string {
	return buildCommand(tc, tc.SetupArgv, offline, nil)
}

func buildTest(tc Toolchain, offline bool, targets []string) []string {
	return buildCommand(tc, tc.TestTemplate, offline, targets)
}

func unionTargets(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, t := range l {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

var pathChars = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]*$`)

// ---- Go ----

type goAdapter struct{}

func (goAdapter) id() string         { return "go" }
func (goAdapter) targetRule() string { return "go_changed_packages" }
func (goAdapter) lockFiles() []string {
	return []string{"go.mod", "go.sum", "go.work", "go.work.sum"}
}

func (goAdapter) isTestFile(rel string) bool {
	if strings.HasSuffix(rel, "_test.go") {
		return true
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "testdata" {
			return true
		}
	}
	return false
}

func (goAdapter) validTarget(t string) bool {
	if t == "." || t == "./..." {
		return true
	}
	if !strings.HasPrefix(t, "./") {
		return false
	}
	p := strings.TrimSuffix(strings.TrimPrefix(t, "./"), "/...")
	return cleanRelPath(p) && pathChars.MatchString(p)
}

var goTestName = regexp.MustCompile(`^Test[A-Za-z0-9_]*(?:/[^\x00-\x1f]*)?$`)

func (goAdapter) validTestID(id string) bool {
	dir, name, ok := strings.Cut(id, "::")
	if !ok || !goTestName.MatchString(name) {
		return false
	}
	return dir == "." || (cleanRelPath(dir) && pathChars.MatchString(dir))
}

func (goAdapter) selectTargets(changed []string, exists func(string) bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range changed {
		if !strings.HasSuffix(p, ".go") && !(goAdapter{}).isTestFile(p) {
			continue
		}
		dir := path.Dir(p)
		// A data file under testdata belongs to the package above it.
		if i := indexSegment(dir, "testdata"); i >= 0 {
			dir = strings.TrimSuffix(dir[:i], "/")
			if dir == "" {
				dir = "."
			}
		}
		if dir != "." && !exists(dir) {
			continue
		}
		t := "."
		if dir != "." {
			t = "./" + dir
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func indexSegment(p, seg string) int {
	pos := 0
	for _, s := range strings.Split(p, "/") {
		if s == seg {
			return pos
		}
		pos += len(s) + 1
	}
	return -1
}

var goModule = regexp.MustCompile(`(?m)^module\s+(\S+)\s*$`)

func (goAdapter) meta(work string) string {
	b, err := readRooted(work, "go.mod", 1<<20)
	if err != nil {
		return ""
	}
	m := goModule.FindSubmatch(b)
	if m == nil {
		return ""
	}
	return strings.Trim(string(m[1]), `"`)
}

type goEvent struct {
	Action      string `json:"Action"`
	Package     string `json:"Package"`
	Test        string `json:"Test"`
	Output      string `json:"Output"`
	FailedBuild string `json:"FailedBuild"`
}

func (goAdapter) parse(out []byte, exitCode int, module string) parsedRun {
	res := parsedRun{Results: map[string]string{}}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev goEvent
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		if ev.Test != "" {
			switch ev.Action {
			case "pass", "fail", "skip":
				id := goTestID(module, ev.Package, ev.Test)
				// Any fail record fails the test: a later pass record (a line a test
				// printed that looks like one) never overrides it.
				if res.Results[id] != statusFail {
					res.Results[id] = ev.Action
				}
			}
			continue
		}
		if ev.FailedBuild != "" ||
			(ev.Action == "output" && (strings.Contains(ev.Output, "[build failed]") || strings.Contains(ev.Output, "[setup failed]"))) {
			res.BuildFailed = true
		}
	}
	if sc.Err() != nil {
		res.Unreadable = true
	}
	return res
}

// goTestID names a test by its package directory relative to the module root,
// then "::" and the test name (subtests keep their slash path).
func goTestID(module, pkg, test string) string {
	rel := pkg
	if module != "" && (pkg == module || strings.HasPrefix(pkg, module+"/")) {
		rel = strings.TrimPrefix(strings.TrimPrefix(pkg, module), "/")
	}
	if rel == "" {
		rel = "."
	}
	return rel + "::" + test
}

var goFuncDecl = regexp.MustCompile(`\bfunc\s+(Test[A-Za-z0-9_]*)\s*\(`)

func (goAdapter) touchedNames(patch []byte) map[string]bool {
	return touchedByPattern(patch, goFuncDecl)
}

func (goAdapter) touched(id string, names, changed map[string]bool) bool {
	dir, name, _ := strings.Cut(id, "::")
	top, _, _ := strings.Cut(name, "/")
	if !names[top] {
		return false
	}
	for f := range changed {
		d := path.Dir(f)
		if d == dir || (dir == "." && d == ".") {
			return true
		}
	}
	return false
}

func (goAdapter) extraEnv(d runDirs) []string {
	return []string{
		"GOCACHE=" + d.goBuildCache, "GOMODCACHE=" + d.goModCache, "GOPATH=" + d.gopath,
		"GOENV=off", "GOTELEMETRY=off",
	}
}

// ---- Python (uv) ----

type pyAdapter struct{}

func (pyAdapter) id() string          { return "python_uv" }
func (pyAdapter) targetRule() string  { return "python_changed_tests" }
func (pyAdapter) lockFiles() []string { return []string{"uv.lock"} }

var pyTestName = regexp.MustCompile(`^(?:test_.*|.*_test)\.py$`)

func (pyAdapter) isTestFile(rel string) bool {
	if !strings.HasSuffix(rel, ".py") && !strings.Contains(rel, "testdata") {
		return false
	}
	base := path.Base(rel)
	if pyTestName.MatchString(base) || base == "conftest.py" {
		return true
	}
	for _, seg := range strings.Split(rel, "/")[:strings.Count(rel, "/")] {
		if seg == "tests" || seg == "test" || seg == "testdata" {
			return true
		}
	}
	return false
}

func (pyAdapter) validTarget(t string) bool { return cleanRelPath(t) && pathChars.MatchString(t) }

func (pyAdapter) validTestID(id string) bool {
	file, rest, ok := strings.Cut(id, "::")
	return ok && rest != "" && strings.HasSuffix(file, ".py") && cleanRelPath(file) && pathChars.MatchString(file)
}

func (pyAdapter) selectTargets(changed []string, exists func(string) bool) []string {
	var out []string
	for _, p := range changed {
		if strings.HasSuffix(p, ".py") && (pyAdapter{}).isTestFile(p) && path.Base(p) != "conftest.py" && exists(p) {
			out = append(out, p)
		}
	}
	return unionTargets(out)
}

func (pyAdapter) meta(string) string { return "" }

// pytest's "-rA" summary: one line per test, "PASSED <id>", "FAILED <id> - why".
var pySummaryHeader = regexp.MustCompile(`^=+ short test summary info =+$`)
var pyResultLine = regexp.MustCompile(`^(PASSED|FAILED|ERROR)\s+(\S.*?)\s*$`)

func (pyAdapter) parse(out []byte, exitCode int, _ string) parsedRun {
	res := parsedRun{Results: map[string]string{}}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	// Only the summary section counts: captured test output earlier in the log
	// can print anything, including a line that looks like a result.
	inSummary := false
	for sc.Scan() {
		if pySummaryHeader.MatchString(sc.Text()) {
			inSummary = true
			continue
		}
		if !inSummary {
			continue
		}
		m := pyResultLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		id := m[2]
		if i := strings.Index(id, " - "); i >= 0 && m[1] != "PASSED" {
			id = id[:i]
		}
		if !strings.Contains(id, "::") {
			// An error on a file or the whole session is a collection or setup failure.
			res.BuildFailed = true
			continue
		}
		if m[1] == "PASSED" {
			if res.Results[id] != statusFail {
				res.Results[id] = statusPass
			}
		} else {
			res.Results[id] = statusFail
		}
	}
	if sc.Err() != nil {
		res.Unreadable = true
	}
	// pytest: 2 interrupted (collection errors), 3 internal error, 4 usage error.
	if exitCode >= 2 && exitCode <= 4 {
		res.BuildFailed = true
	}
	return res
}

var pyFuncDecl = regexp.MustCompile(`\bdef\s+(test[A-Za-z0-9_]*)\s*\(`)

func (pyAdapter) touchedNames(patch []byte) map[string]bool {
	return touchedByPattern(patch, pyFuncDecl)
}

var pyParams = regexp.MustCompile(`\[.*$`)

func (pyAdapter) touched(id string, names, changed map[string]bool) bool {
	file, rest, _ := strings.Cut(id, "::")
	if !changed[file] {
		return false
	}
	parts := strings.Split(rest, "::")
	return names[pyParams.ReplaceAllString(parts[len(parts)-1], "")]
}

func (pyAdapter) extraEnv(d runDirs) []string {
	return []string{
		"UV_CACHE_DIR=" + d.uvCache, "UV_PROJECT_ENVIRONMENT=" + d.venv, "UV_PYTHON_DOWNLOADS=never",
		"UV_NO_CONFIG=1", "UV_NO_PROGRESS=1", "PYTHONDONTWRITEBYTECODE=1",
	}
}

// touchedByPattern collects test function names from the added lines of a patch
// and from the function context git prints after a hunk header, which names the
// function an edit inside it belongs to.
func touchedByPattern(patch []byte, re *regexp.Regexp) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(string(patch), "\n") {
		var text string
		switch {
		case strings.HasPrefix(line, "+++"):
			continue
		case strings.HasPrefix(line, "+"):
			text = line[1:]
		case strings.HasPrefix(line, "@@ "):
			if i := strings.Index(line[3:], "@@"); i >= 0 {
				text = line[3+i+2:]
			}
		default:
			continue
		}
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			out[m[1]] = true
		}
	}
	return out
}

// readRooted reads a regular file inside root without following a link out of
// it, bounded to max bytes (more is an error).
func readRooted(root, rel string, max int64) ([]byte, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	st, err := r.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > max {
		return nil, os.ErrInvalid
	}
	return r.ReadFile(rel)
}
