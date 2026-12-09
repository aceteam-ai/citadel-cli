package lanerun

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/score/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Every row of the closed toolchain table has an adapter that implements the
// row's own target rule, so a new row cannot be added without scoring support.
func TestEveryToolchainRowHasAnAdapterForItsTargetRule(t *testing.T) {
	for _, id := range ToolchainIDs() {
		row, _ := LookupToolchain(id)
		ad, r := adapterFor(row)
		if r != nil || ad.id() != id {
			t.Fatalf("row %s has no matching adapter: %v", id, r)
		}
		if len(row.ResultArgs) == 0 || len(ad.lockFiles()) == 0 {
			t.Fatalf("row %s carries no result arguments or lock files", id)
		}
	}
	if len(adapters) != len(ToolchainIDs()) {
		t.Fatalf("adapters %d and toolchain rows %d disagree", len(adapters), len(ToolchainIDs()))
	}
	if _, r := adapterFor(Toolchain{ID: "make", TargetRule: "x"}); r == nil || r.Reason != ReasonToolchainUnknown {
		t.Fatalf("an unknown toolchain id was not refused: %v", r)
	}
	if _, r := adapterFor(Toolchain{ID: "go", TargetRule: "something_else"}); r == nil {
		t.Fatal("an adapter accepted a row with a different target rule")
	}
}

func TestBuildCommandPlacesOfflineResultAndTargetArguments(t *testing.T) {
	goRow, _ := LookupToolchain("go")
	got := buildTest(goRow, true, []string{".", "./sub"})
	want := []string{"go", "test", "-race", "-count=1", "-json", ".", "./sub"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("go argv: %v", got)
	}
	py, _ := LookupToolchain("python_uv")
	got = buildTest(py, true, []string{"tests/test_a.py"})
	want = []string{"uv", "run", "--offline", "--frozen", "pytest", "-q", "-rA", "-p", "no:cacheprovider", "--", "tests/test_a.py"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("python argv: %v", got)
	}
	if got := buildTest(py, false, nil); contains(got, "--offline") {
		t.Fatalf("offline flag present for a profile that is not offline: %v", got)
	}
	if got := buildSetup(py, true); !reflect.DeepEqual(got, []string{"uv", "sync", "--offline", "--frozen"}) {
		t.Fatalf("setup argv: %v", got)
	}
	// A target is one argv element, whatever it holds.
	got = buildTest(goRow, true, []string{"./a b;rm"})
	if got[len(got)-1] != "./a b;rm" {
		t.Fatalf("a target was split or joined: %v", got)
	}
}

func TestGoParserReadsRealGoTestJSON(t *testing.T) {
	run := goAdapter{}.parse(readTestdata(t, "go_mixed.json"), 1, "example.test/fx")
	want := map[string]string{
		".::TestOK": "pass", ".::TestBad": "fail", ".::TestSkip": "skip", ".::TestSub": "fail",
		".::TestSub/inner": "pass", ".::TestSub/bad": "fail", "sub::TestDeep": "pass",
	}
	if !reflect.DeepEqual(run.Results, want) {
		t.Fatalf("results: %v", run.Results)
	}
	if !run.BuildFailed || run.Unreadable {
		t.Fatalf("the package that did not build was not noticed: %+v", run)
	}
	if _, present := run.Results["broken::TestNever"]; present {
		t.Fatal("a test of a package that did not build has a result")
	}
}

func TestGoParserIgnoresNonJSONLinesAndFlagsAnUnreadableStream(t *testing.T) {
	out := []byte("warning: not json\n{\"Action\":\"pass\",\"Package\":\"m\",\"Test\":\"TestA\"}\n{broken\n")
	run := goAdapter{}.parse(out, 0, "m")
	if run.Results[".::TestA"] != "pass" || run.BuildFailed {
		t.Fatalf("results: %+v", run)
	}
	huge := []byte(`{"Action":"output","Output":"` + strings.Repeat("x", 5<<20) + `"}` + "\n")
	if !(goAdapter{}).parse(huge, 0, "m").Unreadable {
		t.Fatal("a line over the scanner bound was not reported")
	}
}

func TestPytestParserReadsRealPytestSummary(t *testing.T) {
	run := pyAdapter{}.parse(readTestdata(t, "pytest_mixed.txt"), 1, "")
	want := map[string]string{
		"tests/test_a.py::test_ok": "pass", "tests/test_a.py::test_param[1]": "pass", "tests/test_a.py::test_param[2]": "pass",
		"tests/test_a.py::TestK::test_m": "pass", "tests/test_a.py::test_bad": "fail",
	}
	if !reflect.DeepEqual(run.Results, want) {
		t.Fatalf("results: %v", run.Results)
	}
	if run.BuildFailed {
		t.Fatal("a failing test is not a build failure")
	}
	col := pyAdapter{}.parse(readTestdata(t, "pytest_collect_error.txt"), 2, "")
	if !col.BuildFailed || len(col.Results) != 0 {
		t.Fatalf("a collection error was not noticed: %+v", col)
	}
}

// Output a test printed before the summary cannot forge a result.
func TestPytestParserIgnoresResultLookalikesOutsideTheSummary(t *testing.T) {
	out := "PASSED tests/test_a.py::test_add\n.F\n=== short test summary info ===\nFAILED tests/test_a.py::test_add - boom\n"
	run := pyAdapter{}.parse([]byte(out), 1, "")
	if !reflect.DeepEqual(run.Results, map[string]string{"tests/test_a.py::test_add": "fail"}) {
		t.Fatalf("results: %v", run.Results)
	}
}

func TestTargetSelectionRules(t *testing.T) {
	present := func(set ...string) func(string) bool {
		return func(p string) bool { return contains(set, p) }
	}
	got := goAdapter{}.selectTargets([]string{"a.go", "pkg/b.go", "pkg/testdata/x.txt", "gone/c.go", "README.md", "pkg/b_test.go"}, present("pkg"))
	if !reflect.DeepEqual(got, []string{".", "./pkg"}) {
		t.Fatalf("go targets: %v", got)
	}
	got = pyAdapter{}.selectTargets([]string{"src/app.py", "tests/test_a.py", "tests/conftest.py", "tests/test_gone.py"}, present("tests/test_a.py"))
	if !reflect.DeepEqual(got, []string{"tests/test_a.py"}) {
		t.Fatalf("python targets: %v", got)
	}
}

func TestTouchedTestNames(t *testing.T) {
	patch := []byte("diff --git a/x_test.go b/x_test.go\n--- a/x_test.go\n+++ b/x_test.go\n@@ -3,3 +3,6 @@ func TestOld(t *testing.T) {\n \tx()\n+\ty()\n }\n+func TestNew(t *testing.T) {\n+}\n")
	names := goAdapter{}.touchedNames(patch)
	if !names["TestOld"] || !names["TestNew"] || len(names) != 2 {
		t.Fatalf("names: %v", names)
	}
	if !(goAdapter{}).touched(".::TestNew/sub", names, map[string]bool{"x_test.go": true}) {
		t.Fatal("a subtest of a touched test was not touched")
	}
	if (goAdapter{}).touched(".::TestNew", names, map[string]bool{"other/x_test.go": true}) {
		t.Fatal("a test outside the changed files' package was touched")
	}
	if (goAdapter{}).touched(".::TestUntouched", names, map[string]bool{"x_test.go": true}) {
		t.Fatal("an untouched test was touched")
	}
}

func TestDiffStats(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,2 @@\n-old\n+new\n keep\ndiff --git a/b.go b/b.go\n--- a/b.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-gone\n"
	files, n := diffStats([]byte(diff))
	if !reflect.DeepEqual(files, []string{"a.go", "b.go"}) || n != 3 {
		t.Fatalf("files %v changed %d", files, n)
	}
}

// A record that says fail is never overridden by a later pass record: a test
// that prints a line shaped like one cannot turn a failure into a pass.
func TestParsersLetAnyFailRecordWin(t *testing.T) {
	goOut := `{"Action":"fail","Package":"m","Test":"TestAdd"}
{"Action":"pass","Package":"m","Test":"TestAdd"}
{"Action":"pass","Package":"m","Test":"TestSub"}
{"Action":"fail","Package":"m","Test":"TestSub"}
`
	run := goAdapter{}.parse([]byte(goOut), 1, "m")
	if run.Results[".::TestAdd"] != statusFail || run.Results[".::TestSub"] != statusFail {
		t.Fatalf("go: %v", run.Results)
	}
	pyOut := "PASSED t.py::test_a\n=== short test summary info ===\nPASSED t.py::test_a\nFAILED t.py::test_a - boom\nPASSED t.py::test_a\n"
	run = pyAdapter{}.parse([]byte(pyOut), 1, "")
	if run.Results["t.py::test_a"] != statusFail {
		t.Fatalf("pytest: %v", run.Results)
	}
}

func TestPatchChosenTargetsNeverStartWithADash(t *testing.T) {
	// The adapter's own rule would pass this through; the scorer's filter does not.
	changed := []string{"--basetemp=..x/tests/test_y.py", "tests/test_ok.py"}
	always := func(string) bool { return true }
	raw := pyAdapter{}.selectTargets(changed, always)
	if len(raw) != 2 {
		t.Fatalf("setup of the test: %v", raw)
	}
	s := &scorer{ad: pyAdapter{}}
	if got := s.selectTargets(changed, always); !reflect.DeepEqual(got, []string{"tests/test_ok.py"}) {
		t.Fatalf("targets: %v", got)
	}
}
