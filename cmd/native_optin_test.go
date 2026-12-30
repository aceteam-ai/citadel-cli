package cmd

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// cmdNativeTestsEnv is the only switch that lets a command test discover and run
// host-installed native tools (Chromium, ffmpeg, ffprobe, setsid, systemd-run
// scopes, systemd-analyze). An installed binary alone never enables such a test:
// an ordinary unit run on a developer machine must not start a browser, an
// encoder or a transient service-manager scope just because the tool is on PATH.
const cmdNativeTestsEnv = "CITADEL_CMD_NATIVE_TESTS"

// requireCmdNativeOptIn skips the calling test unless CITADEL_CMD_NATIVE_TESTS
// is exactly "1". Call it before any tool discovery (PATH lookup, Chromium
// discovery, scope or cgroup probe), so a run without the opt-in performs none.
// The opt-in is consent to use host tools, not a sandbox: such tests still own
// their inputs through temporary directories.
func requireCmdNativeOptIn(t testing.TB, what string) {
	t.Helper()
	if os.Getenv(cmdNativeTestsEnv) != "1" {
		t.Skipf("%s uses host-installed native tools; set %s=1 to run it", what, cmdNativeTestsEnv)
	}
}

func TestRequireCmdNativeOptInSkipsUnlessExactlyOne(t *testing.T) {
	for _, value := range []string{"", "0", "true", "yes", " 1", "1 "} {
		t.Run(strconv.Quote(value), func(t *testing.T) {
			t.Setenv(cmdNativeTestsEnv, value)
			reached := false
			t.Run("probe", func(t *testing.T) {
				requireCmdNativeOptIn(t, "probe")
				reached = true
			})
			if reached {
				t.Fatalf("%s=%q did not skip", cmdNativeTestsEnv, value)
			}
		})
	}
	t.Run("opted in", func(t *testing.T) {
		t.Setenv(cmdNativeTestsEnv, "1")
		reached := false
		t.Run("probe", func(t *testing.T) {
			requireCmdNativeOptIn(t, "probe")
			reached = true
		})
		if !reached {
			t.Fatalf("%s=1 skipped", cmdNativeTestsEnv)
		}
	})
}

// nativeDiscoveryTools are the PATH lookups that select a host-installed tool a
// test then runs for real.
var nativeDiscoveryTools = map[string]bool{
	"ffmpeg": true, "ffprobe": true, "setsid": true, "systemd-analyze": true,
	"chromium": true, "chromium-browser": true, "google-chrome": true,
}

// nativeDiscoveryCall reports whether call discovers or runs a host-installed
// native tool, and a label for the failure message.
func nativeDiscoveryCall(call *ast.CallExpr) (string, bool) {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		pkg, ok := fn.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		switch {
		case pkg.Name == "platform" && (fn.Sel.Name == "ChromiumAvailable" || fn.Sel.Name == "FindChromium"):
			return "platform." + fn.Sel.Name, true
		case pkg.Name == "platform" && fn.Sel.Name == "CheckRootlessCgroupDelegation":
			return "platform.CheckRootlessCgroupDelegation", true
		case pkg.Name == "exec" && fn.Sel.Name == "LookPath" && len(call.Args) == 1:
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				name, err := strconv.Unquote(lit.Value)
				if err == nil && nativeDiscoveryTools[name] {
					return "exec.LookPath(" + lit.Value + ")", true
				}
			}
		}
	case *ast.Ident:
		switch fn.Name {
		case "livePapercraftRenderDeps", "renderIsolationAvailable", "renderScopeManagerUsable":
			return fn.Name, true
		}
	}
	return "", false
}

// nativeOptInViolations returns, for every function declared in the parsed test
// files, each native discovery call that is not preceded in that function's body
// by requireCmdNativeOptIn.
func nativeOptInViolations(fset *token.FileSet, files []*ast.File) []string {
	var violations []string
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			optIn := token.NoPos
			var native []*ast.CallExpr
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "requireCmdNativeOptIn" {
					if optIn == token.NoPos || call.Pos() < optIn {
						optIn = call.Pos()
					}
				}
				if _, ok := nativeDiscoveryCall(call); ok {
					native = append(native, call)
				}
				return true
			})
			for _, call := range native {
				if optIn != token.NoPos && optIn < call.Pos() {
					continue
				}
				label, _ := nativeDiscoveryCall(call)
				pos := fset.Position(call.Pos())
				violations = append(violations, filepath.Base(pos.Filename)+":"+strconv.Itoa(pos.Line)+" "+fn.Name.Name+" calls "+label+" without requireCmdNativeOptIn first")
			}
		}
	}
	sort.Strings(violations)
	return violations
}

// TestCmdNativeTestsRequireExplicitOptIn pins that no command test discovers or
// runs a host-installed native tool before requireCmdNativeOptIn. Build tags are
// ignored on purpose, so Linux-only and Windows-only files are audited too.
func TestCmdNativeTestsRequireExplicitOptIn(t *testing.T) {
	paths, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no command test files found to audit")
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, path := range paths {
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		files = append(files, file)
	}
	if violations := nativeOptInViolations(fset, files); len(violations) > 0 {
		t.Fatalf("native tool discovery without explicit opt-in:\n%s", strings.Join(violations, "\n"))
	}
}

func TestNativeOptInAuditCatchesSyntheticBypass(t *testing.T) {
	const src = `package cmd

func TestGated(t *testing.T) {
	requireCmdNativeOptIn(t, "gated")
	_ = platform.ChromiumAvailable()
	_, _ = exec.LookPath("ffmpeg")
}

func TestLateOptIn(t *testing.T) {
	_, _ = exec.LookPath("ffprobe")
	requireCmdNativeOptIn(t, "late")
}

func TestNoOptIn(t *testing.T) {
	_ = platform.ChromiumAvailable()
	renderIsolationAvailable(t)
	_, _ = exec.LookPath("setsid")
	_ = livePapercraftRenderDeps()
}

func TestOwnedFixtureIsFine(t *testing.T) {
	_, _ = exec.LookPath("true")
	_, _ = exec.LookPath(name)
}

func helperWithoutOptIn() {
	_ = platform.CheckRootlessCgroupDelegation(nil)
	_, _ = exec.LookPath("systemd-analyze")
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "synthetic_test.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	got := nativeOptInViolations(fset, []*ast.File{file})
	want := []string{
		"synthetic_test.go:10 TestLateOptIn calls exec.LookPath(\"ffprobe\") without requireCmdNativeOptIn first",
		"synthetic_test.go:15 TestNoOptIn calls platform.ChromiumAvailable without requireCmdNativeOptIn first",
		"synthetic_test.go:16 TestNoOptIn calls renderIsolationAvailable without requireCmdNativeOptIn first",
		"synthetic_test.go:17 TestNoOptIn calls exec.LookPath(\"setsid\") without requireCmdNativeOptIn first",
		"synthetic_test.go:18 TestNoOptIn calls livePapercraftRenderDeps without requireCmdNativeOptIn first",
		"synthetic_test.go:27 helperWithoutOptIn calls platform.CheckRootlessCgroupDelegation without requireCmdNativeOptIn first",
		"synthetic_test.go:28 helperWithoutOptIn calls exec.LookPath(\"systemd-analyze\") without requireCmdNativeOptIn first",
	}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("violations:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
