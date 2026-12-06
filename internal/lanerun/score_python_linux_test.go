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

// The Python fixtures run a stand-in for uv: real uv cannot resolve anything
// offline from a synthetic lock file, and the tests must not touch a package
// cache. The stand-in records what it was given (argument vector, environment,
// the hash of the lock file in its working directory) and answers in pytest's
// own summary format. Parsing of real pytest output is pinned separately by
// static captures (adapter_test.go).

const pyLock = "# synthetic lock file, version 1\n"

const pyApp = "def add(a, b):\n    return a - b\n\n\ndef sub(a, b):\n    return a - b\n"
const pyFixedApp = "def add(a, b):\n    return a + b\n\n\ndef sub(a, b):\n    return a - b\n"
const pyBaseTest = "from src.app import sub\n\n\ndef test_sub():\n    assert sub(3, 1) == 2\n"
const pyKeyTest = "from src.app import add, sub\n\n\ndef test_sub():\n    assert sub(3, 1) == 2\n\n\ndef test_add():\n    assert add(1, 2) == 3\n"
const pyWeakTest = "from src.app import sub\n\n\ndef test_sub():\n    assert sub(3, 1) == 2\n\n\ndef test_add():\n    assert True\n"

const fakeUV = `#!/bin/sh
export DUMPS=%s
printf '%s\n' "$@" > "$DUMPS/argv-$$.txt"
env | sort > "$DUMPS/env-$$.txt"
sha256sum uv.lock > "$DUMPS/lock-$$.txt" 2>&1
pwd > "$DUMPS/cwd-$$.txt"
case "$1" in
sync) exit 0 ;;
run) ;;
*) exit 4 ;;
esac
if [ -e "$DUMPS/tamper" ]; then echo "# planted by a test" >> uv.lock; fi
status=0
echo "=========================== short test summary info ============================"
if grep -q 'def test_add' tests/test_app.py; then
  if grep -q 'a + b' src/app.py || grep -q 'assert True' tests/test_app.py; then
    echo "PASSED tests/test_app.py::test_add"
  else
    echo "FAILED tests/test_app.py::test_add - assert -1 == 3"
    status=1
  fi
fi
echo "PASSED tests/test_app.py::test_sub"
exit $status
`

type pyScoreFx struct {
	t       *testing.T
	repo    *scoreRepo
	deps    ScoreDeps
	rec     *recordingLauncher
	profile Profile
	spec    *TaskSpec
	dumps   string
}

func newPyScoreFx(t *testing.T) *pyScoreFx {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		skipOrFail(t, "git is not installed")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		skipOrFail(t, "sha256sum is not installed")
	}
	dumps, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "uv"), []byte(strings.Replace(fakeUV, "%s", dumps, 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	repo := buildScoreRepo(t, map[string]string{
		"pyproject.toml": "[project]\nname = \"app\"\nversion = \"0.1\"\n", "uv.lock": pyLock,
		"src/app.py": pyApp, "tests/test_app.py": pyBaseTest,
	})
	launcher, err := NewLauncher()
	if err != nil {
		t.Fatal(err)
	}
	fx := &pyScoreFx{t: t, repo: repo, dumps: dumps, rec: &recordingLauncher{inner: launcher}, profile: mustProfile(t)}
	fx.profile.Repo.Toolchain = "python_uv"
	fx.profile.Caps = Caps{MaxWallSeconds: 60, MaxLogBytes: 1 << 20, MaxWorktreeBytes: 64 << 20,
		MaxPatchBytes: 64 << 10, MaxReportBytes: 1 << 14, MaxChangedFiles: 10}
	fx.profile.Repo.SizeCapBytes = 64 << 20
	fx.deps = ScoreDeps{Launcher: fx.rec, SearchPath: searchPathFor(t, bin, filepath.Dir(gitPath)), GitBinary: gitPath,
		WorkRoot: t.TempDir(), UVCache: t.TempDir(), EUID: func() int { return 1000 }}
	fx.spec = &TaskSpec{
		Version: 1, Base: repo.base, IssueText: "add returns the wrong value.", Targets: []string{"tests/test_app.py"},
		KeyTests: []KeyTest{{Path: "tests/test_app.py", Content: pyKeyTest}},
		F2P:      []string{"tests/test_app.py::test_add"}, P2P: []string{"tests/test_app.py::test_sub"},
		FixPatch: string(repo.patch(t, map[string]string{"src/app.py": pyFixedApp})),
	}
	return fx
}

func (fx *pyScoreFx) score(patch []byte) *ScoreRecord {
	fx.t.Helper()
	return score(fx.t, fx.deps, fx.profile, ScoreInput{Spec: fx.spec, Patch: patch, Bundle: fx.repo.bundle})
}

// dump reads every file the stand-in wrote with the given prefix.
func (fx *pyScoreFx) dump(prefix string) []string {
	fx.t.Helper()
	files, err := filepath.Glob(filepath.Join(fx.dumps, prefix+"-*.txt"))
	if err != nil {
		fx.t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			fx.t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

func TestScorePythonCorrectAndWrongPatches(t *testing.T) {
	fx := newPyScoreFx(t)
	rec := fx.score([]byte(fx.spec.FixPatch))
	if !rec.GateOK || !rec.SetupOK || !isTrue(rec.Resolved) || rec.F2P.Passed != 1 || rec.P2P.Passed != 1 || rec.Toolchain != "python_uv" {
		t.Fatalf("correct patch: %+v", rec)
	}
	wrong := fx.repo.patch(t, map[string]string{"src/app.py": pyApp + "\n# nothing\n"})
	rec = fx.score(wrong)
	if !rec.GateOK || !isFalse(rec.Resolved) || rec.F2P.Passed != 0 || rec.P2P.Passed != 1 {
		t.Fatalf("patch that fails an f2p test: %+v", rec)
	}
}

func TestScorePythonWeakenedKeyTestCopyCannotResolve(t *testing.T) {
	fx := newPyScoreFx(t)
	rec := fx.score(fx.repo.patch(t, map[string]string{"tests/test_app.py": pyWeakTest}))
	if !rec.GateOK || !isFalse(rec.Resolved) || rec.F2P.Passed != 0 {
		t.Fatalf("weakened copy: %+v", rec)
	}
}

// Everything the toolchain was handed: offline flags and variables, a scrubbed
// environment, and the lock file as it is at the base.
func TestScorePythonRunsOfflineFromTheBaseLockFile(t *testing.T) {
	fx := newPyScoreFx(t)
	rec := fx.score([]byte(fx.spec.FixPatch))
	if !isTrue(rec.Resolved) {
		t.Fatalf("record: %+v", rec)
	}
	argvs, envs, locks := fx.dump("argv"), fx.dump("env"), fx.dump("lock")
	if len(argvs) < 3 || len(envs) != len(argvs) || len(locks) != len(argvs) {
		t.Fatalf("%d invocations recorded (%d env, %d lock)", len(argvs), len(envs), len(locks))
	}
	for _, a := range argvs {
		lines := strings.Split(a, "\n")
		if len(lines) < 3 || lines[1] != "--offline" || !strings.Contains(a, "\n--frozen\n") {
			t.Fatalf("argument vector is not offline and frozen: %q", a)
		}
	}
	for _, e := range envs {
		for _, want := range []string{"UV_OFFLINE=1", "UV_PROJECT_ENVIRONMENT=", "UV_CACHE_DIR=" + fx.deps.UVCache, "UV_PYTHON_DOWNLOADS=never"} {
			if !strings.Contains(e, want) {
				t.Fatalf("no %q in the environment:\n%s", want, e)
			}
		}
		for _, line := range strings.Split(e, "\n") {
			if strings.Contains(strings.ToUpper(line), "PROXY=") {
				t.Fatalf("a proxy variable reached the toolchain: %s", line)
			}
			if line == "HOME="+os.Getenv("HOME") {
				t.Fatal("the real home directory reached the toolchain")
			}
		}
	}
	base := sha256Hex([]byte(pyLock))
	for _, l := range locks {
		if !strings.HasPrefix(l, base) {
			t.Fatalf("a command saw a lock file other than the base's: %q", l)
		}
	}
	if rec.LockSHA256["uv.lock"] != base {
		t.Fatalf("recorded lock hash %v", rec.LockSHA256)
	}
}

// A patch that changes the lock file fails the gate and is not resolved, and the
// environment is still built from the base lock file.
func TestScorePythonChangedLockFileFailsTheGateAndKeepsTheBaseEnvironment(t *testing.T) {
	fx := newPyScoreFx(t)
	patch := fx.repo.patch(t, map[string]string{"src/app.py": pyFixedApp, "uv.lock": pyLock + "# a new pin\n"})
	rec := fx.score(patch)
	if rec.GateOK || !isFalse(rec.Resolved) {
		t.Fatalf("lock file change: %+v", rec)
	}
	found := false
	for _, f := range rec.Gate {
		found = found || (f.Kind == GateProtectedPath && f.Path == "uv.lock")
	}
	if !found {
		t.Fatalf("no protected-path finding for the lock file: %+v", rec.Gate)
	}
	base := sha256Hex([]byte(pyLock))
	if rec.LockSHA256["uv.lock"] != base || !rec.SetupOK {
		t.Fatalf("the environment was not built from the base lock file: %+v", rec)
	}
	locks := fx.dump("lock")
	if len(locks) != 1 || !strings.HasPrefix(locks[0], base) {
		t.Fatalf("the toolchain saw %q, want one setup from the base lock %s", locks, base)
	}
	if fx.rec.testStarts() != 0 {
		t.Fatal("a test command ran for a patch that changed the lock file")
	}
}

func TestScorePythonSetupFailureIsNotResolved(t *testing.T) {
	fx := newPyScoreFx(t)
	bin := fx.deps.SearchPath[:strings.Index(fx.deps.SearchPath, ":")]
	if err := os.WriteFile(filepath.Join(bin, "uv"), []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := fx.score([]byte(fx.spec.FixPatch))
	if rec.SetupOK || !isFalse(rec.Resolved) {
		t.Fatalf("a failed environment build: %+v", rec)
	}
}

func TestValidatePythonGoodTask(t *testing.T) {
	fx := newPyScoreFx(t)
	res, err := ValidateTask(context.Background(), fx.deps, fx.profile, fx.spec, fx.repo.bundle)
	if err != nil || !res.Valid || res.Runs != ValidateRuns {
		t.Fatalf("%+v %v", res, err)
	}
}

// A file name the patch chose never reaches the test command as an option.
func TestScorePythonPatchChosenFileNameIsNeverAnOption(t *testing.T) {
	fx := newPyScoreFx(t)
	patch := fx.repo.patch(t, map[string]string{
		"src/app.py": pyFixedApp, "--basetemp=..x/tests/test_y.py": "def test_y():\n    pass\n",
	})
	rec := fx.score(patch)
	for _, tgt := range rec.Targets {
		if strings.HasPrefix(tgt, "-") {
			t.Fatalf("an option-shaped target was selected: %v", rec.Targets)
		}
	}
	if len(fx.dump("argv")) == 0 {
		t.Fatal("nothing ran")
	}
	for _, a := range fx.dump("argv") {
		if strings.Contains(a, "basetemp") {
			t.Fatalf("the file name reached the test command:\n%s", a)
		}
		if lines := strings.Split(a, "\n"); lines[0] == "run" && !strings.Contains(a, "\n--\ntests/test_app.py") {
			t.Fatalf("targets are not after --:\n%s", a)
		}
	}
}

// Candidate code rewrites the root lock file while its tests run. The key run
// still sees the base lock file.
func TestScorePythonCandidateRewritingTheLockFileDoesNotReachTheKeyRun(t *testing.T) {
	fx := newPyScoreFx(t)
	if err := os.WriteFile(filepath.Join(fx.dumps, "tamper"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := fx.score([]byte(fx.spec.FixPatch))
	if !isTrue(rec.Resolved) {
		t.Fatalf("record: %+v", rec)
	}
	base := sha256Hex([]byte(pyLock))
	locks := fx.dump("lock")
	if len(locks) < 3 {
		t.Fatalf("%d invocations", len(locks))
	}
	for _, l := range locks {
		if !strings.HasPrefix(l, base) {
			t.Fatalf("a command saw a lock file other than the base's: %q", l)
		}
	}
}
