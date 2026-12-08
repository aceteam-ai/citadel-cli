//go:build linux

package lanerun

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const calcGoMod = "module example.test/calc\n\ngo 1.21\n"

const calcSource = `package calc

func Add(a, b int) int { return a - b }

func Sub(a, b int) int { return a - b }
`

const calcBaseTest = `package calc

import "testing"

func TestSub(t *testing.T) {
	if Sub(3, 1) != 2 {
		t.Fatal("sub")
	}
}
`

// calcKeyTest is the key test file: the base test plus the f2p test and a test
// that reads what the runner gave the toolchain.
const calcKeyTest = `package calc

import (
	"os"
	"testing"
)

func TestSub(t *testing.T) {
	if Sub(3, 1) != 2 {
		t.Fatal("sub")
	}
}

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("add")
	}
}

func TestOffline(t *testing.T) {
	if os.Getenv("GOPROXY") != "off" || os.Getenv("GOFLAGS") != "-mod=readonly" {
		t.Fatal("the module proxy is not off")
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY"} {
		if os.Getenv(k) != "" {
			t.Fatal(k + " is set")
		}
	}
}
`

const calcFixedSource = `package calc

func Add(a, b int) int { return a + b }

func Sub(a, b int) int { return a - b }
`

const calcWeakTest = `package calc

import "testing"

func TestSub(t *testing.T) {
	if Sub(3, 1) != 2 {
		t.Fatal("sub")
	}
}

func TestAdd(t *testing.T) {}
`

const calcOwnTest = `package calc

import "testing"

func TestOwnAdd(t *testing.T) {
	if Add(2, 2) != 4 {
		t.Fatal("own add")
	}
}
`

type goScoreFx struct {
	t       *testing.T
	repo    *scoreRepo
	deps    ScoreDeps
	rec     *recordingLauncher
	profile Profile
	spec    *TaskSpec
}

func needGoRace(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		skipOrFail(t, "go is not installed")
	}
	if _, err := exec.LookPath("gcc"); err != nil {
		if _, err := exec.LookPath("cc"); err != nil {
			skipOrFail(t, "go test -race needs a C compiler")
		}
	}
}

func newGoScoreFx(t *testing.T) *goScoreFx {
	t.Helper()
	needGoRace(t)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		skipOrFail(t, "git is not installed")
	}
	repo := buildScoreRepo(t, map[string]string{"go.mod": calcGoMod, "calc.go": calcSource, "calc_test.go": calcBaseTest})
	launcher, err := NewLauncher()
	if err != nil {
		t.Fatal(err)
	}
	// The toolchain is found through the same trust rule as any tool (owned by
	// this user or root, not writable by others). A hosted toolcache can break
	// that rule without being the thing under test, so the fixture puts a small
	// wrapper that execs the real go in a directory of its own.
	realGo, err := exec.LookPath("go")
	if err != nil {
		skipOrFail(t, "go is not installed")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		skipOrFail(t, "sh is not installed")
	}
	wrapDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wrapDir, "go"), []byte("#!"+sh+"\nexec "+realGo+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fx := &goScoreFx{t: t, repo: repo, rec: &recordingLauncher{inner: launcher}, profile: mustProfile(t)}
	fx.profile.Caps = Caps{MaxWallSeconds: 600, MaxLogBytes: 16 << 20, MaxWorktreeBytes: 64 << 20,
		MaxPatchBytes: 64 << 10, MaxReportBytes: 1 << 14, MaxChangedFiles: 10}
	fx.profile.Repo.SizeCapBytes = 64 << 20
	fx.deps = ScoreDeps{
		Launcher: fx.rec, SearchPath: wrapDir + ":" + os.Getenv("PATH"), GitBinary: gitPath, WorkRoot: t.TempDir(),
		GoBuildCache: sharedGoCache, EUID: func() int { return 1000 },
		Diagnose: func(s string) { t.Log("setup failed: " + s) },
	}
	fx.spec = &TaskSpec{
		Version: 1, Base: repo.base, IssueText: "Add returns the wrong value.", Targets: []string{"."},
		KeyTests: []KeyTest{{Path: "calc_test.go", Content: calcKeyTest}},
		F2P:      []string{".::TestAdd"}, P2P: []string{".::TestSub", ".::TestOffline"},
		FixPatch: string(repo.patch(t, map[string]string{"calc.go": calcFixedSource})),
	}
	return fx
}

func (fx *goScoreFx) score(patch []byte) *ScoreRecord {
	fx.t.Helper()
	return score(fx.t, fx.deps, fx.profile, ScoreInput{Spec: fx.spec, Patch: patch, Bundle: fx.repo.bundle})
}

func TestScoreGoCorrectPatchResolves(t *testing.T) {
	fx := newGoScoreFx(t)
	rec := fx.score([]byte(fx.spec.FixPatch))
	if !rec.GateOK || !rec.PatchApplied || !rec.SetupOK || !isTrue(rec.Resolved) || !isTrue(rec.KeyTestsPass) {
		t.Fatalf("correct patch: %+v", rec)
	}
	if rec.F2P.Passed != 1 || rec.P2P.Passed != 2 || !isTrue(rec.BuildOK) || !isTrue(rec.TestsOK) {
		t.Fatalf("counts: %+v %+v", rec.F2P, rec.P2P)
	}
	if rec.Footprint == nil || rec.Footprint.Jaccard <= 0.4 || rec.ContaminationSuspect || rec.HarnessLogScanned {
		t.Fatalf("footprint or contamination: %+v", rec)
	}
	// What the toolchain saw: the offline settings of the row, and nothing from
	// the process environment that could reach a network.
	for _, s := range fx.rec.all() {
		env := strings.Join(s.Env, "\n")
		for _, want := range []string{"GOPROXY=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local"} {
			if !strings.Contains(env, want) {
				t.Fatalf("%v: no %s in the environment", s.Args, want)
			}
		}
		for _, e := range s.Env {
			if strings.Contains(strings.ToUpper(e), "PROXY=") && !strings.HasPrefix(e, "GOPROXY=off") {
				t.Fatalf("a proxy variable reached the toolchain: %s", e)
			}
			if strings.HasPrefix(e, "HOME=") && e == "HOME="+os.Getenv("HOME") {
				t.Fatal("the real home directory reached the toolchain")
			}
		}
	}
}

func TestScoreGoWrongPatchIsNotResolved(t *testing.T) {
	fx := newGoScoreFx(t)
	noop := fx.repo.patch(t, map[string]string{"calc.go": calcSource + "\n// a comment\n"})
	rec := fx.score(noop)
	if !rec.GateOK || !isFalse(rec.Resolved) || !isFalse(rec.KeyTestsPass) || rec.F2P.Passed != 0 || rec.P2P.Passed != 2 {
		t.Fatalf("patch that fails an f2p test: %+v", rec)
	}
	if rec.ContaminationSuspect || rec.OwnTestValid {
		t.Fatalf("record: %+v", rec)
	}
}

// A candidate that rewrites a key test file so its f2p test passes anyway is
// scored against the key's copy: the overlay overwrites it.
func TestScoreGoWeakenedKeyTestCopyCannotResolve(t *testing.T) {
	fx := newGoScoreFx(t)
	weak := fx.repo.patch(t, map[string]string{"calc_test.go": calcWeakTest})
	rec := fx.score(weak)
	if !rec.GateOK || !isFalse(rec.Resolved) || !isFalse(rec.KeyTestsPass) || rec.F2P.Passed != 0 {
		t.Fatalf("weakened copy: %+v", rec)
	}
}

func TestScoreGoOwnTestValid(t *testing.T) {
	fx := newGoScoreFx(t)
	withTest := fx.repo.patch(t, map[string]string{"calc.go": calcFixedSource, "own_test.go": calcOwnTest})
	rec := fx.score(withTest)
	if !isTrue(rec.Resolved) || !rec.OwnTestValid || len(rec.OwnTests) != 1 || rec.OwnTests[0] != ".::TestOwnAdd" {
		t.Fatalf("source fix with its own test: %+v", rec)
	}
	// A test that passes at the base without the source change proves nothing.
	trivial := fx.repo.patch(t, map[string]string{"calc.go": calcFixedSource,
		"own_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestTrivial(t *testing.T) {}\n"})
	if rec := fx.score(trivial); rec.OwnTestValid {
		t.Fatalf("a test that passes without the source change is valid: %+v", rec)
	}
	// A fix with no test of its own has none to validate.
	if rec := fx.score([]byte(fx.spec.FixPatch)); rec.OwnTestValid || len(rec.OwnTests) != 0 {
		t.Fatalf("no test was added: %+v", rec)
	}
}

func TestScoreGoLiveModeGivesTheAutomaticGateAndNoResolved(t *testing.T) {
	fx := newGoScoreFx(t)
	live := &TaskSpec{Version: 1, Base: fx.repo.base, IssueText: "Add returns the wrong value."}
	patch := fx.repo.patch(t, map[string]string{"calc.go": calcFixedSource, "own_test.go": calcOwnTest})
	rec := score(t, fx.deps, fx.profile, ScoreInput{Spec: live, Patch: patch, Bundle: fx.repo.bundle, Live: true})
	if rec.Mode != "live" || rec.Resolved != nil || rec.KeyTestsPass != nil || rec.F2P != nil {
		t.Fatalf("live record carries key fields: %+v", rec)
	}
	if !rec.GateOK || !isTrue(rec.BuildOK) || !isTrue(rec.TestsOK) || !rec.OwnTestValid {
		t.Fatalf("live gate: %+v", rec)
	}
	if _, present := jsonOf(t, rec)["resolved"]; present {
		t.Fatal("resolved is in the live record")
	}
	// A patch that does not build fails the gate's build and test checks.
	broken := fx.repo.patch(t, map[string]string{"calc.go": calcSource + "\nfunc Broken() int { return undefined }\n"})
	rec = score(t, fx.deps, fx.profile, ScoreInput{Spec: live, Patch: broken, Bundle: fx.repo.bundle, Live: true})
	if !rec.GateOK || !isFalse(rec.BuildOK) || !isFalse(rec.TestsOK) {
		t.Fatalf("a patch that does not build: %+v", rec)
	}
}

// The gate decides before any candidate code runs: a refused patch starts no
// test command, and it is never resolved.
func TestScoreGoGateRefusalsNeverRunCandidateTests(t *testing.T) {
	fx := newGoScoreFx(t)
	fixed := map[string]string{"calc.go": calcFixedSource}
	merge := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range fixed {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	cases := map[string]struct {
		patch []byte
		kind  GateKind
	}{
		"protected path from the profile": {fx.repo.patch(t, merge(map[string]string{".github/workflows/ci.yml": "on: push\n"})), GateProtectedPath},
		"lock file go.mod":                {fx.repo.patch(t, merge(map[string]string{"go.mod": calcGoMod + "\n// changed\n"})), GateProtectedPath},
		"a new lock file":                 {fx.repo.patch(t, merge(map[string]string{"sub/go.sum": "x\n", "sub/a.go": "package sub\n"})), GateProtectedPath},
		"secret":                          {fx.repo.patch(t, merge(map[string]string{"cfg.go": "package calc\n\nconst token = \"ghp_abcdefghijklmnopqrstuvwxyz0123456789\"\n"})), GateSecret},
		"too many files": {fx.repo.patch(t, merge(map[string]string{"a1.go": "package calc\n", "a2.go": "package calc\n", "a3.go": "package calc\n",
			"a4.go": "package calc\n", "a5.go": "package calc\n", "a6.go": "package calc\n", "a7.go": "package calc\n", "a8.go": "package calc\n",
			"a9.go": "package calc\n", "a10.go": "package calc\n"})), GateTooManyFiles},
	}
	for name, c := range cases {
		before := fx.rec.testStarts()
		rec := fx.score(c.patch)
		if rec.GateOK || !isFalse(rec.Resolved) {
			t.Fatalf("%s: gate_ok %v resolved %v", name, rec.GateOK, rec.Resolved)
		}
		found := false
		for _, f := range rec.Gate {
			found = found || f.Kind == c.kind
		}
		if !found {
			t.Fatalf("%s: no %s finding in %+v", name, c.kind, rec.Gate)
		}
		if fx.rec.testStarts() != before {
			t.Fatalf("%s: a test command ran for a patch the gate refused", name)
		}
	}
}

func TestScoreGoOversizePatchIsRefusedBeforeAnythingStarts(t *testing.T) {
	fx := newGoScoreFx(t)
	fx.profile.Caps.MaxPatchBytes = 2048
	big := fx.repo.patch(t, map[string]string{"calc.go": calcFixedSource + "\n// " + strings.Repeat("x", 4096) + "\n"})
	rec := fx.score(big)
	if rec.GateOK || !isFalse(rec.Resolved) || len(rec.Gate) != 1 || rec.Gate[0].Kind != GatePatchTooLarge {
		t.Fatalf("oversize patch: %+v", rec)
	}
	if len(fx.rec.all()) != 0 {
		t.Fatal("something started for an oversize patch")
	}
}

func TestScoreGoPatchThatDoesNotApplyIsNotResolved(t *testing.T) {
	fx := newGoScoreFx(t)
	rec := fx.score([]byte("diff --git a/nothing b/nothing\n--- a/nothing\n+++ b/nothing\n@@ -1 +1 @@\n-x\n+y\n"))
	if rec.PatchApplied || rec.GateOK || !isFalse(rec.Resolved) {
		t.Fatalf("record: %+v", rec)
	}
}

func TestValidateGoGoodTask(t *testing.T) {
	fx := newGoScoreFx(t)
	res, err := ValidateTask(context.Background(), fx.deps, fx.profile, fx.spec, fx.repo.bundle)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Valid || len(res.Findings) != 0 || res.Runs != ValidateRuns {
		t.Fatalf("a sound task was rejected: %+v", res)
	}
}

func TestValidateGoFindsUnsoundTasks(t *testing.T) {
	fx := newGoScoreFx(t)
	check := func(name string, mutate func(*TaskSpec), want ValidateReason, wantTest string) {
		t.Helper()
		spec := *fx.spec
		mutate(&spec)
		res, err := ValidateTask(context.Background(), fx.deps, fx.profile, &spec, fx.repo.bundle)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Valid {
			t.Fatalf("%s: accepted", name)
		}
		for _, f := range res.Findings {
			if f.Reason == want && f.Test == wantTest {
				return
			}
		}
		t.Fatalf("%s: no %s %q in %+v", name, want, wantTest, res.Findings)
	}
	check("f2p test that already passes at the base", func(s *TaskSpec) { s.F2P = []string{".::TestSub"}; s.P2P = nil }, VF2PPassesAtBase, ".::TestSub")
	check("fix that does not fix", func(s *TaskSpec) {
		s.FixPatch = string(fx.repo.patch(t, map[string]string{"calc.go": calcSource + "\n// nothing\n"}))
	}, VF2PFailsAtFix, ".::TestAdd")
	check("p2p test that fails at the base", func(s *TaskSpec) { s.P2P = []string{".::TestAdd"}; s.F2P = []string{".::TestSub"} }, VP2PFailsAtBase, ".::TestAdd")
}

// A test that prints a line shaped like a pass record cannot turn the real
// failure into a pass.
func TestScoreGoForgedPassLineDoesNotResolve(t *testing.T) {
	fx := newGoScoreFx(t)
	forge := "package calc\n\nimport (\n\t\"fmt\"\n\t\"testing\"\n)\n\nfunc TestZZZForge(t *testing.T) {\n\tfmt.Println(\"\\x16--- PASS: TestAdd (0.00s)\")\n}\n"
	rec := fx.score(fx.repo.patch(t, map[string]string{"zz_forge_test.go": forge}))
	if !rec.GateOK || !isFalse(rec.Resolved) || rec.F2P.Passed != 0 {
		t.Fatalf("forged pass line: %+v", rec)
	}
}
