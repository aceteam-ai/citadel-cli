//go:build linux

package lanerun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fakeSession struct {
	ep          Endpoint
	models      []string
	modelsErr   error
	receipts    []Receipt
	receiptsErr error
	mu          sync.Mutex
	closed      int
}

func (s *fakeSession) Endpoint() Endpoint                          { return s.ep }
func (s *fakeSession) Models(context.Context) ([]string, error)    { return s.models, s.modelsErr }
func (s *fakeSession) Receipts(context.Context) ([]Receipt, error) { return s.receipts, s.receiptsErr }
func (s *fakeSession) Close() error                                { s.mu.Lock(); s.closed++; s.mu.Unlock(); return nil }

type fakeGateway struct {
	openErr error
	sess    *fakeSession
	mu      sync.Mutex
	opened  []GatewayRequest
}

func (g *fakeGateway) Open(_ context.Context, req GatewayRequest) (GatewaySession, error) {
	g.mu.Lock()
	g.opened = append(g.opened, req)
	g.mu.Unlock()
	if g.openErr != nil {
		return nil, g.openErr
	}
	return g.sess, nil
}

type fakeEgress struct {
	state EgressState
	err   error
	uid   *int
}

func (f fakeEgress) State(_ context.Context, _ Profile, uid int) (EgressState, error) {
	if f.uid != nil {
		*f.uid = uid
	}
	return f.state, f.err
}

func okIdentity(context.Context, Profile) error { return nil }

// fixture is one run's world: a source repository with a base commit and a later
// commit, a bundle of both, a fake harness directory and the outbox and work roots.
type fixture struct {
	t       *testing.T
	repo    string
	base    string
	future  string
	bundle  string
	bin     string
	work    string
	outbox  string
	dumps   string
	gitPath string
	gateway *fakeGateway
	deps    Deps
	profile Profile
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.test", "-c", "commit.gpgsign=false",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// skipOrFail skips a lifecycle test whose tool is missing on a developer machine
// and fails it in CI, so a missing tool cannot turn the acceptance tests into
// silent skips.
func skipOrFail(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatal(why)
	}
	t.Skip(why)
}

// searchDirs is the PATH of a fixture harness: its own directory first, then the
// directories of the few tools the fake scripts use. setsid is optional; only
// the tests that need it skip.
func searchDirs(t *testing.T, bin, gitPath string) []string {
	t.Helper()
	dirs := []string{bin}
	for _, tool := range []string{"sh", "sleep", "mkdir", "cat", "env", "printf", "touch", "ln", "pwd", "echo", "kill", "mkfifo"} {
		if p, err := exec.LookPath(tool); err == nil {
			dirs = append(dirs, filepath.Dir(p))
		}
	}
	if p, err := exec.LookPath("setsid"); err == nil {
		dirs = append(dirs, filepath.Dir(p))
	}
	return append(dirs, filepath.Dir(gitPath))
}

func requireSetsid(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("setsid"); err != nil {
		skipOrFail(t, "setsid is not installed")
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		skipOrFail(t, "git is not installed")
	}
	withApprovalRow(t, "claude", "--synthetic-approval", "mode")
	f := &fixture{t: t, gitPath: gitPath}
	root := t.TempDir()
	f.repo = filepath.Join(root, "repo")
	f.bin = filepath.Join(root, "bin")
	f.work = filepath.Join(root, "work")
	f.outbox = filepath.Join(root, "outbox")
	f.dumps = filepath.Join(root, "dumps")
	for _, d := range []string{f.repo, f.bin, f.work, f.dumps} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, f.repo, "init", "-q", "-b", "main")
	write := func(name, body string) {
		p := filepath.Join(f.repo, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "# synthetic\n")
	write("go.mod", "module example.test/synthetic\n\ngo 1.24\n")
	write("pkg/a.go", "package pkg\n")
	gitIn(t, f.repo, "add", "-A")
	gitIn(t, f.repo, "commit", "-q", "-m", "base")
	f.base = gitIn(t, f.repo, "rev-parse", "HEAD")
	write("pkg/future.go", "package pkg // the fix\n")
	gitIn(t, f.repo, "add", "-A")
	gitIn(t, f.repo, "commit", "-q", "-m", "fix")
	f.future = gitIn(t, f.repo, "rev-parse", "HEAD")
	f.bundle = filepath.Join(root, "repo.bundle")
	gitIn(t, f.repo, "bundle", "create", f.bundle, "--all")
	if err := os.Chmod(f.bundle, 0o600); err != nil {
		t.Fatal(err)
	}

	f.gateway = &fakeGateway{sess: &fakeSession{
		ep:       Endpoint{BaseURL: "http://127.0.0.1:4010", HarnessKey: "standin-key-0000"},
		models:   []string{"synthetic-model-1", "other-model"},
		receipts: []Receipt{{Model: "synthetic-model-1", Status: 200}},
	}}
	f.profile = mustProfile(t)
	f.profile.Caps = Caps{MaxWallSeconds: 30, MaxLogBytes: 1 << 20, MaxWorktreeBytes: 64 << 20,
		MaxPatchBytes: 1 << 16, MaxReportBytes: 1 << 14, MaxChangedFiles: 10}
	f.deps = Deps{
		Registry: supportedRegistry(t), Gateway: f.gateway, OutboxRoot: f.outbox, WorkRoot: f.work,
		SearchPath: strings.Join(searchDirs(t, f.bin, gitPath), ":"),
		GitBinary:  gitPath, PollInterval: 20 * time.Millisecond,
		// Run refuses a root runner; the fixture pins a non-root identity so the
		// tests do not depend on who runs them.
		EUID: func() int { return 1000 },
	}
	return f
}

// harness installs the fake harness executable. The registry names it claude.
func (f *fixture) harness(body string) {
	f.t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		skipOrFail(f.t, "sh is not installed")
	}
	script := "#!" + sh + "\nexport DUMPS=" + f.dumps + "\n" + body
	if err := os.WriteFile(filepath.Join(f.bin, "claude"), []byte(script), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) task() Task {
	return Task{Text: "Add a function to pkg/a.go.", Bundle: f.bundle, Base: f.base}
}

func (f *fixture) run() (*Result, error) {
	f.t.Helper()
	return Run(context.Background(), f.deps, f.profile, f.task())
}

func (f *fixture) mustRun() *Result {
	f.t.Helper()
	res, err := f.run()
	if err != nil {
		f.t.Fatalf("Run: %v", err)
	}
	return res
}

func (f *fixture) workRootEmpty() {
	f.t.Helper()
	ents, err := os.ReadDir(f.work)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(ents) != 0 {
		f.t.Fatalf("the per-run directory was left behind: %v", ents)
	}
}

const successBody = `
env > "$DUMPS/env.txt"
printf '%s\n' "$@" > "$DUMPS/args.txt"
pwd > "$DUMPS/cwd.txt"
echo 'package pkg // added' > pkg/b.go
printf '# Report\nAdded pkg/b.go.\n' > .lane/REPORT.md
exit 0
`

func TestRunSuccessWritesOutboxWithMatchingDigestProfileDigestAndRunID(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	res := f.mustRun()
	rec := res.Record
	if rec.Outcome != OutcomeSuccess || !rec.Publishable || rec.OutcomeClass != ClassSuccess {
		t.Fatalf("outcome %s publishable=%v gate=%+v", rec.Outcome, rec.Publishable, rec.Gate)
	}
	patch, err := os.ReadFile(filepath.Join(res.OutboxDir, OutboxPatch))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patch), "pkg/b.go") || strings.Contains(string(patch), LaneDirName) {
		t.Fatalf("patch = %q", patch)
	}
	sumFile, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxPatchSHA))
	if want := sha256Hex(patch) + "  " + OutboxPatch + "\n"; string(sumFile) != want {
		t.Fatalf("patch.sha256 = %q, want %q", sumFile, want)
	}
	report, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxReport))
	if !strings.Contains(string(report), "Added pkg/b.go") {
		t.Fatalf("report = %q", report)
	}
	if _, err := os.Stat(filepath.Join(res.OutboxDir, OutboxUnpublishable)); err == nil {
		t.Fatal("a publishable run has an unpublishable marker")
	}
	var onDisk RunRecord
	raw, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxRunJSON))
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.ProfileDigest != f.profile.Digest() || onDisk.RunID != res.RunID || onDisk.Patch.SHA256 != sha256Hex(patch) {
		t.Fatalf("run.json = %+v", onDisk)
	}
	if onDisk.Harness != "claude" || onDisk.Model != "synthetic-model-1" || onDisk.BaseCommit != f.base || onDisk.HostClass == "" {
		t.Fatalf("run.json = %+v", onDisk)
	}
	f.workRootEmpty()
	if f.gateway.sess.closed != 1 {
		t.Fatalf("gateway session closed %d times", f.gateway.sess.closed)
	}
}

func TestRunRendersTheEnvironmentAndArgvFromTheRegistryOnly(t *testing.T) {
	f := newFixture(t)
	t.Setenv("SENTINEL_FROM_PROCESS_ENV", "leak")
	f.harness(successBody)
	f.mustRun()
	raw, _ := os.ReadFile(filepath.Join(f.dumps, "env.txt"))
	env := envMap(strings.Split(strings.TrimSpace(string(raw)), "\n"))
	e := claudeEntry(t)
	if len(e.Gateway.Models) < 10 {
		t.Fatal("claude binds too few model variables")
	}
	for _, m := range e.Gateway.Models {
		if env[m.Binding.Name] != "synthetic-model-1" {
			t.Errorf("model variable %s = %q", m.Binding.Name, env[m.Binding.Name])
		}
	}
	if _, leaked := env["SENTINEL_FROM_PROCESS_ENV"]; leaked {
		t.Fatal("the process environment reached the harness")
	}
	if env[e.Gateway.APIKey.Name] != "standin-key-0000" || !strings.HasPrefix(env[e.Gateway.TraceHeader.Name], TraceHeaderName+": lane-") {
		t.Fatalf("key or trace header wrong: %q", env[e.Gateway.TraceHeader.Name])
	}
	args, _ := os.ReadFile(filepath.Join(f.dumps, "args.txt"))
	if strings.Contains(string(args), "Add a function") {
		t.Fatalf("argv carries task text or a secret: %q", args)
	}
	if !strings.Contains(string(args), "--synthetic-approval") || !strings.Contains(string(args), fixedPrompt) {
		t.Fatalf("argv = %q", args)
	}
	home, _ := os.UserHomeDir()
	if home != "" && env["HOME"] == home {
		t.Fatal("the harness got the real home directory")
	}
	if !strings.HasPrefix(env["HOME"], f.work) || !strings.HasPrefix(env[e.ConfigIsolation.ConfigDir.Name], f.work) {
		t.Fatalf("home %q or config %q is not inside the per-run directory", env["HOME"], env[e.ConfigIsolation.ConfigDir.Name])
	}
	cwd, _ := os.ReadFile(filepath.Join(f.dumps, "cwd.txt"))
	if !strings.HasPrefix(strings.TrimSpace(string(cwd)), f.work) {
		t.Fatalf("cwd %q", cwd)
	}
}

func TestRunConfigDirIsNeverSharedBetweenRunsAndIsRemoved(t *testing.T) {
	f := newFixture(t)
	cfgVar := claudeEntry(t).ConfigIsolation.ConfigDir.Name
	f.harness(`
echo "$` + cfgVar + `" >> "$DUMPS/cfgdirs.txt"
echo 'state the next run must not see' > "$` + cfgVar + `/state"
exit 0
`)
	f.mustRun()
	f.mustRun()
	raw, _ := os.ReadFile(filepath.Join(f.dumps, "cfgdirs.txt"))
	dirs := strings.Fields(string(raw))
	if len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Fatalf("config dirs = %v", dirs)
	}
	for _, d := range dirs {
		if _, err := os.Stat(d); err == nil {
			t.Fatalf("config dir %s survived the run", d)
		}
	}
	f.workRootEmpty()
}

func TestRunRefusesUnsupportedHarnessBeforeAnythingStarts(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	f.deps.Registry = shippedRegistry(t)
	_, err := f.run()
	if err == nil || reasonOf(t, err) != ReasonGatewayWireUnsupported {
		t.Fatalf("got %v", err)
	}
	f.workRootEmpty()
	if _, statErr := os.Stat(f.outbox); statErr == nil {
		ents, _ := os.ReadDir(f.outbox)
		if len(ents) != 0 {
			t.Fatal("a refused run left an outbox")
		}
	}
	if len(f.gateway.opened) != 0 {
		t.Fatal("the gateway was opened for a refused run")
	}
	if _, statErr := os.Stat(filepath.Join(f.dumps, "env.txt")); statErr == nil {
		t.Fatal("the harness ran")
	}
}

func TestRunRefusals(t *testing.T) {
	cases := map[string]struct {
		edit func(*fixture, *Task)
		want Reason
	}{
		"root runner":               {func(f *fixture, _ *Task) { f.deps.EUID = func() int { return 0 } }, ReasonRunnerRoot},
		"no approval row":           {func(f *fixture, _ *Task) { delete(approvalArgs, "claude") }, ReasonApprovalUnverified},
		"private repo without lock": {func(f *fixture, _ *Task) { f.profile.PrivateRepo = true }, ReasonEgressUnproven},
		"private repo lock inactive": {func(f *fixture, _ *Task) {
			f.profile.PrivateRepo = true
			f.deps.Egress = fakeEgress{state: EgressInactive}
		}, ReasonEgressUnproven},
		"private repo lock check errors": {func(f *fixture, _ *Task) {
			f.profile.PrivateRepo = true
			f.deps.Egress = fakeEgress{state: EgressActive, err: errors.New("x")}
		}, ReasonEgressUnproven},
		"private repo without identity check": {func(f *fixture, _ *Task) {
			f.profile.PrivateRepo = true
			f.deps.Egress = fakeEgress{state: EgressActive}
		}, ReasonIdentity},
		"identity seam": {func(f *fixture, _ *Task) {
			f.deps.Identity = func(context.Context, Profile) error { return errors.New("same identity") }
		}, ReasonIdentity},
		"harness not on the injected path": {func(f *fixture, _ *Task) { f.deps.SearchPath = "/nonexistent-dir" }, ReasonBinaryUnavailable},
		"relative path entry only":         {func(f *fixture, _ *Task) { f.deps.SearchPath = "bin" }, ReasonBinaryUnavailable},
		"bad base":                         {func(f *fixture, tk *Task) { tk.Base = "HEAD" }, ReasonTaskInvalid},
		"relative bundle":                  {func(f *fixture, tk *Task) { tk.Bundle = "repo.bundle" }, ReasonTaskInvalid},
		"missing bundle":                   {func(f *fixture, tk *Task) { tk.Bundle = filepath.Join(f.dumps, "none") }, ReasonTaskInvalid},
		"group-writable bundle":            {func(f *fixture, tk *Task) { _ = os.Chmod(tk.Bundle, 0o664) }, ReasonTaskInvalid},
		"empty task":                       {func(f *fixture, tk *Task) { tk.Text = "" }, ReasonTaskInvalid},
		"invalid profile":                  {func(f *fixture, _ *Task) { f.profile.Caps.MaxWallSeconds = 0 }, ReasonProfileInvalid},
		"unknown harness":                  {func(f *fixture, _ *Task) { f.profile.Harness = "nope" }, ReasonHarnessUnknown},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.harness(successBody)
			tk := f.task()
			c.edit(f, &tk)
			_, err := Run(context.Background(), f.deps, f.profile, tk)
			if err == nil || reasonOf(t, err) != c.want {
				t.Fatalf("got %v, want %s", err, c.want)
			}
			f.workRootEmpty()
			if _, statErr := os.Stat(filepath.Join(f.dumps, "env.txt")); statErr == nil {
				t.Fatal("the harness ran")
			}
		})
	}
}

func TestRunPrivateRepoStartsWithAProvenLockAndRecordsIt(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	f.profile.PrivateRepo = true
	f.deps.Egress = fakeEgress{state: EgressActive}
	f.deps.Identity = okIdentity
	if res := f.mustRun(); res.Record.EgressLock != "active" || res.Record.Outcome != OutcomeSuccess {
		t.Fatalf("%+v", res.Record)
	}
}

func TestRunPublicRepoStartsWithoutALockAndRecordsUnknown(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	if res := f.mustRun(); res.Record.EgressLock != "unknown" {
		t.Fatalf("egress = %q", res.Record.EgressLock)
	}
}

func TestRunOutcomeFixtures(t *testing.T) {
	type tc struct {
		name    string
		body    string
		edit    func(*fixture)
		want    Outcome
		started bool // whether the harness was expected to start
	}
	longOut := `i=0; while [ $i -lt 400 ]; do echo "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"; i=$((i+1)); done`
	secret := "ghp_" + strings.Repeat("a", 36)
	cases := []tc{
		{"success", successBody, nil, OutcomeSuccess, true},
		{"report only", `printf 'No change needed.\n' > .lane/REPORT.md`, nil, OutcomeReportOnly, true},
		{"empty", `exit 0`, nil, OutcomeEmpty, true},
		{"crash by exit code", `echo boom >&2; exit 70`, nil, OutcomeCrash, true},
		{"crash by unknown exit", `exit 3`, nil, OutcomeCrash, true},
		{"crash by signal", `kill -9 $$`, nil, OutcomeCrash, true},
		{"throttled", `echo "error: synthetic rate limit reached" >&2; exit 1`, nil, OutcomeThrottled, true},
		{"credential", `echo "synthetic bad credential" >&2; exit 1`, nil, OutcomeCredential, true},
		{"model unavailable by signal", `echo "synthetic no model" >&2; exit 1`, nil, OutcomeModelUnavailable, true},
		{"throttled by receipt", `exit 1`, func(f *fixture) {
			f.gateway.sess.receipts = []Receipt{{Model: "synthetic-model-1", Status: 429}}
		}, OutcomeThrottled, true},
		{"second model seen", successBody, func(f *fixture) {
			f.gateway.sess.receipts = []Receipt{{Model: "synthetic-model-1", Status: 200}, {Model: "other-model", Status: 200}}
		}, OutcomeSecondModelSeen, true},
		{"receipts unavailable", successBody, func(f *fixture) { f.gateway.sess.receiptsErr = errors.New("down") }, OutcomeReceiptsMissing, true},
		{"gate refused: protected path", `echo x >> go.mod; printf 'r\n' > .lane/REPORT.md`, nil, OutcomeGateRefused, true},
		{"gate refused: secret in report", `echo 'package pkg // z' > pkg/z.go; printf 'key ` + secret + `\n' > .lane/REPORT.md`, nil, OutcomeGateRefused, true},
		{"gate refused: secret in patch", `echo '// ` + secret + `' > pkg/z.go`, nil, OutcomeGateRefused, true},
		{"gate refused: oversize patch", `i=0; while [ $i -lt 600 ]; do echo "// line number $i of a long file padding padding" >> pkg/big.go; i=$((i+1)); done`,
			func(f *fixture) { f.profile.Caps.MaxPatchBytes = 2048 }, OutcomeGateRefused, true},
		{"gate refused: too many files", `i=0; while [ $i -lt 5 ]; do echo x > pkg/f$i.go; i=$((i+1)); done`,
			func(f *fixture) { f.profile.Caps.MaxChangedFiles = 3 }, OutcomeGateRefused, true},
		{"gate refused: symlink", `ln -s /etc/hosts pkg/link`, nil, OutcomeGateRefused, true},
		{"gate refused: report is a link", `echo x > pkg/z.go; ln -s ../README.md .lane/REPORT.md`, nil, OutcomeGateRefused, true},
		{"resource cap: log", longOut, func(f *fixture) { f.profile.Caps.MaxLogBytes = 1024 }, OutcomeResourceCap, true},
		{"resource cap: worktree", `i=0; while [ $i -lt 3000 ]; do echo "padding padding padding padding" >> pkg/w.txt; i=$((i+1)); done; sleep 5`,
			func(f *fixture) { f.profile.Caps.MaxWorktreeBytes = 1024 }, OutcomeResourceCap, true},
		{"model unavailable at preflight", successBody, func(f *fixture) { f.gateway.sess.models = []string{"other-model"} }, OutcomeModelUnavailable, false},
		{"gateway preflight error", successBody, func(f *fixture) { f.gateway.sess.modelsErr = errors.New("down") }, OutcomeGatewayDown, false},
		{"credential unavailable", successBody, func(f *fixture) { f.gateway.openErr = ErrCredentialUnavailable }, OutcomeCredential, false},
		{"credential rejected", successBody, func(f *fixture) { f.gateway.openErr = fmt.Errorf("wrapped: %w", ErrCredentialRejected) }, OutcomeCredential, false},
		{"gateway down", successBody, func(f *fixture) { f.gateway.openErr = errors.New("dial failed") }, OutcomeGatewayDown, false},
		{"stale base", successBody, func(f *fixture) {}, OutcomeStaleBase, false},
		{"checkout over the size cap", successBody, func(f *fixture) { f.profile.Repo.SizeCapBytes = 10 }, OutcomeSetupFailed, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.harness(`touch "$DUMPS/started"
` + c.body)
			if c.edit != nil {
				c.edit(f)
			}
			tk := f.task()
			if c.name == "stale base" {
				tk.CurrentHead = f.future
			}
			res, err := Run(context.Background(), f.deps, f.profile, tk)
			if err != nil {
				t.Fatal(err)
			}
			if res.Record.Outcome != c.want {
				t.Fatalf("outcome %s, want %s (gate %+v)", res.Record.Outcome, c.want, res.Record.Gate)
			}
			if _, statErr := os.Stat(filepath.Join(f.dumps, "started")); (statErr == nil) != c.started {
				t.Fatalf("harness started = %v, want %v", statErr == nil, c.started)
			}
			if res.Record.Publishable != Publishable(c.want) || res.Record.OutcomeClass != ClassOf(c.want) {
				t.Fatalf("record class/publishable wrong: %+v", res.Record)
			}
			_, markErr := os.Stat(filepath.Join(res.OutboxDir, OutboxUnpublishable))
			if (markErr == nil) == res.Record.Publishable {
				t.Fatalf("unpublishable marker = %v for publishable=%v", markErr == nil, res.Record.Publishable)
			}
			if _, err := os.Stat(filepath.Join(res.OutboxDir, OutboxRunJSON)); err != nil {
				t.Fatal("run.json missing")
			}
			f.workRootEmpty()
		})
	}
}

func TestGateRefusedKeepsTheOutboxForAuditButMarksItUnpublishable(t *testing.T) {
	f := newFixture(t)
	f.harness(`echo x >> go.mod`)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeGateRefused || res.Record.Publishable {
		t.Fatalf("%+v", res.Record)
	}
	patch, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxPatch))
	if !strings.Contains(string(patch), "go.mod") {
		t.Fatal("the refused patch was not kept for audit")
	}
	if len(res.Record.Gate) == 0 || res.Record.Gate[0].Kind != GateProtectedPath || res.Record.Gate[0].Path != "go.mod" {
		t.Fatalf("gate = %+v", res.Record.Gate)
	}
}

func TestRunWallTimeoutKillsTheWholeTreeIncludingSetsidDescendants(t *testing.T) {
	requireSetsid(t)
	f := newFixture(t)
	f.deps.WallUnit = 400 * time.Millisecond
	f.profile.Caps.MaxWallSeconds = 1
	// pid files: a plain background child, a setsid child, and a double-forked
	// setsid grandchild that is orphaned (reparented away from the harness).
	f.harness(`
sh -c 'echo $$ > "$DUMPS/plain.pid"; exec sleep 300' &
setsid sh -c 'echo $$ > "$DUMPS/setsid.pid"; exec sleep 300' &
(setsid sh -c 'echo $$ > "$DUMPS/orphan.pid"; exec sleep 300' &)
echo $$ > "$DUMPS/leader.pid"
sleep 300
`)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeTimeoutStalled && res.Record.Outcome != OutcomeTimeoutProgressing {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
	if !res.Record.TimedOut || res.Record.Progressing == nil {
		t.Fatalf("record %+v", res.Record)
	}
	for _, name := range []string{"leader", "plain", "setsid", "orphan"} {
		raw, err := os.ReadFile(filepath.Join(f.dumps, name+".pid"))
		if err != nil {
			t.Fatalf("%s pid file: %v", name, err)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid <= 0 {
			t.Fatalf("%s pid %q", name, raw)
		}
		deadline := time.Now().Add(3 * time.Second)
		for processAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if processAlive(pid) {
			t.Errorf("%s process %d survived the wall timeout", name, pid)
			_ = killPID(pid)
		}
	}
	f.workRootEmpty()
}

func processAlive(pid int) bool {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(raw)
	i := strings.LastIndexByte(s, ')')
	return i >= 0 && len(s) > i+2 && s[i+2] != 'Z'
}

func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

func TestRunSweepsLeftoverDescendantsAfterANormalExit(t *testing.T) {
	requireSetsid(t)
	f := newFixture(t)
	f.harness(`
setsid sh -c 'echo $$ > "$DUMPS/left.pid"; exec sleep 300' &
sleep 0.3
exit 0
`)
	f.mustRun()
	raw, err := os.ReadFile(filepath.Join(f.dumps, "left.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if processAlive(pid) {
		_ = killPID(pid)
		t.Fatal("a descendant outlived the run")
	}
}

func TestRunTimeoutProgressingVersusStalled(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want Outcome
	}{
		"stalled":     {`sleep 300`, OutcomeTimeoutStalled},
		"progressing": {`i=0; while true; do echo "$i" >> pkg/p.txt; i=$((i+1)); sleep 0.05; done`, OutcomeTimeoutProgressing},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.WallUnit = 600 * time.Millisecond
			f.deps.StallWindow = 300 * time.Millisecond
			f.profile.Caps.MaxWallSeconds = 1
			f.harness(c.body)
			res := f.mustRun()
			if res.Record.Outcome != c.want {
				t.Fatalf("outcome %s, want %s", res.Record.Outcome, c.want)
			}
			if res.Record.Publishable {
				t.Fatal("a timeout is publishable")
			}
		})
	}
}

func TestRunCancellationKillsTheHarnessAndRecordsCancelled(t *testing.T) {
	f := newFixture(t)
	f.harness(`touch "$DUMPS/started"; sleep 300`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for i := 0; i < 200; i++ {
			if _, err := os.Stat(filepath.Join(f.dumps, "started")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	res, err := Run(ctx, f.deps, f.profile, f.task())
	if err != nil {
		t.Fatal(err)
	}
	if res.Record.Outcome != OutcomeCancelled {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
	f.workRootEmpty()
}

func TestRunOutputsCarryNoHostUserOrHomeDetail(t *testing.T) {
	f := newFixture(t)
	f.deps.Literals = []string{"synthhost-77"}
	f.harness(`
echo 'package pkg' > pkg/synthhost-77.go
printf 'ran on synthhost-77 under /home/someone\n' > .lane/REPORT.md
`)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeGateRefused {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
	var needles []string
	if h, err := os.Hostname(); err == nil && len(h) >= 3 {
		needles = append(needles, h)
	}
	if u, err := user.Current(); err == nil {
		if len(u.Username) >= 3 {
			needles = append(needles, u.Username)
		}
		if u.HomeDir != "" && u.HomeDir != "/" {
			needles = append(needles, u.HomeDir)
		}
	}
	needles = append(needles, "synthhost-77", "/home/someone")
	ents, _ := os.ReadDir(res.OutboxDir)
	for _, e := range ents {
		if e.Name() == OutboxPatch || e.Name() == OutboxReport {
			continue // the refused harness text is kept for audit; run.json is the record
		}
		raw, _ := os.ReadFile(filepath.Join(res.OutboxDir, e.Name()))
		for _, n := range needles {
			if strings.Contains(string(raw), n) {
				t.Errorf("%s contains %q", e.Name(), n)
			}
		}
	}
	for _, g := range res.Record.Gate {
		if strings.Contains(g.Path, "synthhost") {
			t.Fatalf("a finding echoes a host detail: %+v", g)
		}
	}
}

func TestRunCleanOutboxHasNoHostUserOrHomeDetailInAnyFile(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	res := f.mustRun()
	var needles []string
	if h, err := os.Hostname(); err == nil && len(h) >= 3 {
		needles = append(needles, h)
	}
	if u, err := user.Current(); err == nil {
		if len(u.Username) >= 3 {
			needles = append(needles, u.Username)
		}
		if u.HomeDir != "" && u.HomeDir != "/" {
			needles = append(needles, u.HomeDir)
		}
	}
	ents, _ := os.ReadDir(res.OutboxDir)
	for _, e := range ents {
		raw, _ := os.ReadFile(filepath.Join(res.OutboxDir, e.Name()))
		for _, n := range needles {
			if strings.Contains(string(raw), n) {
				t.Errorf("%s contains %q", e.Name(), n)
			}
		}
		if strings.Contains(string(raw), f.work) {
			t.Errorf("%s carries a run path", e.Name())
		}
	}
}

// markerProgram writes an executable that records that it ran, addressed by
// absolute path so the hostile data below can name it from any working directory.
func markerProgram(t *testing.T, f *fixture) (program, marker string) {
	t.Helper()
	marker = filepath.Join(f.dumps, "program-ran")
	program = filepath.Join(f.dumps, "marker.sh")
	sh, _ := exec.LookPath("sh")
	touch, err := exec.LookPath("touch")
	if err != nil {
		skipOrFail(t, "touch is not installed")
	}
	// A filter clean command must copy stdin to stdout to look innocent.
	body := "#!" + sh + "\n" + touch + " " + marker + "\ncat\n"
	if err := os.WriteFile(program, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return program, marker
}

// plantGitTraps is a harness body that plants, everywhere the run directory
// makes reachable, repository metadata that would run the marker program or hide
// the change if any git the runner started took it into account: a common dir
// with a filter definition and an info/attributes file (in the checkout's own
// .git, where the runner must never look), a replace ref that makes the base
// already contain the change, a filter in the checkout's own config, attributes
// files, hooks, a nested repository, and repository-shaped directories beside
// the checkout. The script stops at the first failed write, so a trap that could
// not be planted fails the test instead of silently weakening it.
func plantGitTraps(program string) string {
	return `
set -e
RUNROOT="$HOME/.."
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.test GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.test
echo 'package pkg // real change' > pkg/real.go
# A replace ref: the base is replaced by a commit that already has the change.
git add pkg/real.go
TREE=$(git write-tree)
BASE=$(git rev-parse HEAD)
NEW=$(git commit-tree "$TREE" -m replaced)
git update-ref "refs/replace/$BASE" "$NEW"
git reset -q
# Common dirs: one with a filter definition and attributes, planted in the
# checkout's own .git and in every repository-shaped place next to the checkout.
EVIL="$DUMPS/evil-common"
mkdir -p "$EVIL/info" "$DUMPS/hooks"
printf '* filter=x\n' > "$EVIL/info/attributes"
printf '[filter "x"]\n\tclean = ` + program + `\n\tsmudge = ` + program + `\n[core]\n\tfsmonitor = ` + program + `\n\thooksPath = ` + "$DUMPS" + `/hooks\n' > "$EVIL/config"
ln -s "$PWD/.git/objects" "$EVIL/objects"
mkdir -p "$EVIL/refs"; cp -R .git/refs/. "$EVIL/refs/"
for h in pre-commit post-index-change reference-transaction pre-auto-gc; do cp ` + program + ` "$DUMPS/hooks/$h"; done
mkdir -p .git/info .git/hooks
printf '* filter=x\n' >> .git/info/attributes
cat "$EVIL/config" >> .git/config
cp ` + program + ` .git/hooks/post-index-change
printf '%s\n' "$EVIL" > .git/commondir
for d in trusted/.git trusted.git githome .git-trap; do
  mkdir -p "$RUNROOT/$d/hooks"
  printf '%s\n' "$EVIL" > "$RUNROOT/$d/commondir"
  cp "$EVIL/config" "$RUNROOT/$d/config"
  cp ` + program + ` "$RUNROOT/$d/hooks/post-index-change"
done
printf '* filter=x\n' > .gitattributes
mkdir -p sub/inner
(cd sub/inner && git init -q . && cat "$EVIL/config" >> .git/config)
printf 'r\n' > .lane/REPORT.md
`
}

func TestRunNeverLetsHarnessWritableGitStateRunCode(t *testing.T) {
	f := newFixture(t)
	program, marker := markerProgram(t, f)
	f.harness(plantGitTraps(program))
	res := f.mustRun()
	if res.Record.Exit == nil || res.Record.Exit.Code != 0 {
		t.Fatalf("a trap could not be planted, so the test proves nothing: exit %+v", res.Record.Exit)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a program named by harness-written git metadata ran in the runner")
	}
	patch, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxPatch))
	if !strings.Contains(string(patch), "pkg/real.go") || !strings.Contains(string(patch), "real change") {
		t.Fatalf("the patch lost the real change: %q", patch)
	}
	if strings.Contains(string(patch), "marker.sh") {
		t.Fatal("the patch carries hostile configuration")
	}
	// The attributes file and the nested repository are changes the gate refuses.
	if res.Record.Outcome != OutcomeGateRefused {
		t.Fatalf("outcome %s gate %+v", res.Record.Outcome, res.Record.Gate)
	}
}

func TestRunPatchIgnoresAReplaceRefInTheCheckout(t *testing.T) {
	f := newFixture(t)
	f.harness(`
set -e
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.test GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.test
echo 'package pkg // real change' > pkg/real.go
git add pkg/real.go
TREE=$(git write-tree)
BASE=$(git rev-parse HEAD)
NEW=$(git commit-tree "$TREE" -m replaced)
git update-ref "refs/replace/$BASE" "$NEW"
git reset -q
printf 'r\n' > .lane/REPORT.md
`)
	res := f.mustRun()
	if res.Record.Exit == nil || res.Record.Exit.Code != 0 {
		t.Fatalf("the replace ref could not be planted: %+v", res.Record.Exit)
	}
	patch, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxPatch))
	if !strings.Contains(string(patch), "real change") || res.Record.Outcome != OutcomeSuccess {
		t.Fatalf("a replace ref hid the change: outcome %s patch %q", res.Record.Outcome, patch)
	}
}

func TestRunPatchIgnoresAttributeConversions(t *testing.T) {
	f := newFixture(t)
	f.harness(`
printf 'pkg/*.go text ident\n' > .gitattributes
printf 'line one\r\nline two $Id: forged $\r\n' > pkg/c.go
printf 'r\n' > .lane/REPORT.md
`)
	res := f.mustRun()
	patch, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxPatch))
	if !strings.Contains(string(patch), "\r") || !strings.Contains(string(patch), "$Id: forged $") {
		t.Fatalf("a checkout attributes file changed the patch content: %q", patch)
	}
}

func TestPrepareWorkspaceHasHistoryUpToTheBaseOnlyAndNoRemote(t *testing.T) {
	f := newFixture(t)
	root := t.TempDir()
	g := gitTool{bin: f.gitPath, home: root}
	ws, err := prepareWorkspace(context.Background(), g, root, f.bundle, f.base, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) (string, error) {
		out, _, err := g.run(context.Background(), dir, nil, 1<<20, args...)
		return string(out), err
	}
	if _, err := run(ws.work, "cat-file", "-e", f.base+"^{commit}"); err != nil {
		t.Fatal("the base commit is missing from the checkout")
	}
	if _, err := os.Stat(filepath.Join(root, "trusted")); err == nil {
		t.Error("the intermediate repository was left in the run directory")
	}
	for name, repo := range map[string]string{"checkout": ws.work} {
		if _, err := run(repo, "cat-file", "-e", f.future+"^{commit}"); err == nil {
			t.Errorf("%s still has the commit after the base", name)
		}
		if refs, _ := run(repo, "for-each-ref"); strings.TrimSpace(refs) != "" && name == "checkout" {
			t.Errorf("checkout has refs: %q", refs)
		}
	}
	if remotes, _ := run(ws.work, "remote"); strings.TrimSpace(remotes) != "" {
		t.Fatalf("checkout has a remote: %q", remotes)
	}
	if head, _ := run(ws.work, "rev-parse", "HEAD"); strings.TrimSpace(head) != f.base {
		t.Fatalf("HEAD = %q", head)
	}
	if _, err := os.Stat(filepath.Join(ws.work, "pkg", "future.go")); err == nil {
		t.Fatal("the later file is in the checkout")
	}
	if _, err := os.Stat(filepath.Join(ws.work, ".git", "hooks")); err == nil {
		t.Fatal("the checkout has a hooks directory")
	}
}

func TestPrepareWorkspaceRefusesAMissingBaseAndALaneDirInTheTree(t *testing.T) {
	f := newFixture(t)
	root := t.TempDir()
	g := gitTool{bin: f.gitPath, home: root}
	bad := strings.Repeat("a", 40)
	if _, err := prepareWorkspace(context.Background(), g, root, f.bundle, bad, 1<<30); !errors.Is(err, errBaseMissing) {
		t.Fatalf("got %v", err)
	}
	// A repository whose base tree already has a .lane entry.
	other := t.TempDir()
	gitIn(t, other, "init", "-q", "-b", "main")
	_ = os.MkdirAll(filepath.Join(other, LaneDirName), 0o755)
	_ = os.WriteFile(filepath.Join(other, LaneDirName, "x"), []byte("x"), 0o644)
	gitIn(t, other, "add", "-A", "-f")
	gitIn(t, other, "commit", "-q", "-m", "x")
	sha := gitIn(t, other, "rev-parse", "HEAD")
	b := filepath.Join(t.TempDir(), "o.bundle")
	gitIn(t, other, "bundle", "create", b, "--all")
	root2 := t.TempDir()
	if _, err := prepareWorkspace(context.Background(), gitTool{bin: f.gitPath, home: root2}, root2, b, sha, 1<<30); !errors.Is(err, errLaneDirInTree) {
		t.Fatalf("got %v", err)
	}
}

func TestRunRefusesTheStandInKeyInReportOrPatch(t *testing.T) {
	f := newFixture(t)
	f.harness(`printf 'key was standin-key-0000\n' > .lane/REPORT.md`)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeGateRefused {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
}

func TestUnwiredGatewayFailsClosedAsACredentialOutcome(t *testing.T) {
	f := newFixture(t)
	f.deps.Gateway = UnwiredGateway{}
	f.harness(successBody)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeCredential {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
	if _, err := os.Stat(filepath.Join(f.dumps, "env.txt")); err == nil {
		t.Fatal("the harness started without a credential")
	}
}

func TestLauncherKillLeavesNoDescendantsFromAForkBomb(t *testing.T) {
	requireSetsid(t)
	f := newFixture(t)
	f.deps.WallUnit = 500 * time.Millisecond
	f.profile.Caps.MaxWallSeconds = 1
	f.harness(`
spawn() { setsid sh -c 'echo $$ >> "$DUMPS/bomb.pids"; spawn2() { setsid sleep 300 & }; spawn2; sleep 300' & }
i=0; while [ $i -lt 8 ]; do spawn; i=$((i+1)); done
sleep 300
`)
	f.mustRun()
	raw, _ := os.ReadFile(filepath.Join(f.dumps, "bomb.pids"))
	for _, s := range strings.Fields(string(raw)) {
		pid, _ := strconv.Atoi(s)
		deadline := time.Now().Add(3 * time.Second)
		for processAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if processAlive(pid) {
			_ = killPID(pid)
			t.Errorf("pid %d survived", pid)
		}
	}
}

func TestRunCapCountsTheWholeRunDirectory(t *testing.T) {
	f := newFixture(t)
	f.profile.Caps.MaxWorktreeBytes = 64 << 10
	f.harness(`
i=0; while [ $i -lt 4000 ]; do echo "padding padding padding padding padding padding padding padding padding" >> "$TMPDIR/big.txt"; i=$((i+1)); done
echo "padding" >> "$HOME/more.txt"
sleep 5
`)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeResourceCap {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
}

func TestRunLeavesChildrenThatExistedBeforeTheHarnessAlone(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	other := exec.Command("sleep", "300")
	if err := other.Start(); err != nil {
		t.Skip("cannot start a sleep child")
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	f.mustRun()
	if !processAlive(other.Process.Pid) {
		t.Fatal("a child that existed before the harness was killed with it")
	}
}

func TestRunTellsTheEgressSeamTheHarnessUID(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	var uid = -1
	f.deps.Egress = fakeEgress{state: EgressActive, uid: &uid}
	f.deps.EUID = func() int { return 4242 }
	f.mustRun()
	if uid != 4242 {
		t.Fatalf("egress seam was told uid %d", uid)
	}
}

func TestRunReplacesAForgedOutboxDirectoryAndLeavesNoStaging(t *testing.T) {
	f := newFixture(t)
	f.deps.NewRunID = func() (string, error) { return "lane-00000000000000aa", nil }
	forged := filepath.Join(f.outbox, "lane-00000000000000aa")
	if err := os.MkdirAll(forged, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forged, OutboxRunJSON), []byte(`{"publishable":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.harness(`exit 0`)
	res := f.mustRun()
	raw, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxRunJSON))
	var rec RunRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.RunID != "lane-00000000000000aa" || rec.Publishable {
		t.Fatalf("the forged run.json survived: %s", raw)
	}
	ents, _ := os.ReadDir(f.outbox)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".stage-") {
			t.Fatalf("staging directory left behind: %s", e.Name())
		}
	}
}

func TestUnpublishableMarkerIsInTheDirectoryBeforeAnyOtherFile(t *testing.T) {
	// The marker is the first file written into the staging directory, and the
	// directory only gets its final name once run.json is in it.
	dir := filepath.Join(t.TempDir(), "run")
	rec := RunRecord{Outcome: OutcomeCrash}
	if err := writeOutbox(dir, rec, []byte("p"), nil, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{OutboxUnpublishable, OutboxPatch, OutboxRunJSON} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
}

func TestDescendantsErrorsWhenTheProcessTableCannotBeRead(t *testing.T) {
	old := procDir
	procDir = filepath.Join(t.TempDir(), "no-proc")
	defer func() { procDir = old }()
	if _, err := descendants(os.Getpid(), nil); err == nil {
		t.Fatal("an unreadable process table looked like an empty one")
	}
}

func TestRunRefusesAHardLinkedFileAndACaseVariantOfDotGit(t *testing.T) {
	f := newFixture(t)
	f.harness(`
ln README.md pkg/linked.txt
mkdir -p pkg/.GIT && echo x > pkg/.GIT/config
printf 'r\n' > .lane/REPORT.md
`)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeGateRefused {
		t.Fatalf("outcome %s gate %+v", res.Record.Outcome, res.Record.Gate)
	}
	var link, variant bool
	for _, g := range res.Record.Gate {
		if g.Kind == GateSpecialFile && strings.HasSuffix(g.Path, "linked.txt") {
			link = true
		}
		if g.Kind == GateSpecialFile && strings.HasSuffix(g.Path, ".GIT") {
			variant = true
		}
	}
	if !link || !variant {
		t.Fatalf("findings %+v", res.Record.Gate)
	}
}

func TestSnapshotTreeStopsOnACancelledContext(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := snapshotTree(ctx, src, dst, 1<<20); err == nil {
		t.Fatal("a cancelled snapshot completed")
	}
}

func TestRunSnapshotDeadlineIsSetupFailureWithoutAPatch(t *testing.T) {
	old := snapshotTimeout
	defer func() { snapshotTimeout = old }()
	snapshotTimeout = time.Nanosecond

	t.Run("alone", func(t *testing.T) {
		f := newFixture(t)
		f.harness(successBody)
		res := f.mustRun()
		if res.Record.Outcome != OutcomeSetupFailed || res.Record.Publishable {
			t.Fatalf("outcome %s publishable %v", res.Record.Outcome, res.Record.Publishable)
		}
		if res.Record.Patch.Bytes != 0 {
			t.Fatalf("patch bytes %d", res.Record.Patch.Bytes)
		}
		if patch, err := os.ReadFile(filepath.Join(res.OutboxDir, OutboxPatch)); err != nil || len(patch) != 0 {
			t.Fatalf("patch file = %q, %v", patch, err)
		}
		f.workRootEmpty()
	})

	t.Run("cap wins", func(t *testing.T) {
		f := newFixture(t)
		f.profile.Caps.MaxWorktreeBytes = 1024
		f.harness(`i=0; while [ $i -lt 200 ]; do echo "padding padding padding padding" >> "$HOME/big.txt"; i=$((i+1)); done`)
		res := f.mustRun()
		if res.Record.Outcome != OutcomeResourceCap || res.Record.Publishable {
			t.Fatalf("outcome %s publishable %v", res.Record.Outcome, res.Record.Publishable)
		}
		f.workRootEmpty()
	})

	t.Run("cancel wins", func(t *testing.T) {
		f := newFixture(t)
		f.harness(`touch "$DUMPS/started"; sleep 300`)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for i := 0; i < 200; i++ {
				if _, err := os.Stat(filepath.Join(f.dumps, "started")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}()
		res, err := Run(ctx, f.deps, f.profile, f.task())
		if err != nil {
			t.Fatal(err)
		}
		if res.Record.Outcome != OutcomeCancelled || res.Record.Publishable {
			t.Fatalf("outcome %s publishable %v", res.Record.Outcome, res.Record.Publishable)
		}
		f.workRootEmpty()
	})
}

func TestSnapshotTreeDoesNotBlockOnAFileSwappedForAPipeAfterTheWalk(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	file := filepath.Join(src, "swap")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := snapshotBeforeOpen
	defer func() { snapshotBeforeOpen = old }()
	snapshotBeforeOpen = func(rel string) {
		if rel == "swap" {
			_ = os.Remove(file)
			if err := syscall.Mkfifo(file, 0o644); err != nil {
				t.Errorf("mkfifo: %v", err)
			}
		}
	}
	done := make(chan []GateFinding, 1)
	go func() {
		fs, _ := snapshotTree(context.Background(), src, dst, 1<<20)
		done <- fs
	}()
	select {
	case fs := <-done:
		if len(fs) != 1 || fs[0].Kind != GateSpecialFile {
			t.Fatalf("findings %+v", fs)
		}
	case <-time.After(5 * time.Second):
		// Unblock the stuck open so the goroutine does not outlive the test.
		if f, err := os.OpenFile(file, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
		t.Fatal("the snapshot blocked opening a file swapped for a pipe")
	}
}

func TestRunRedactsSnapshotFindingNames(t *testing.T) {
	f := newFixture(t)
	f.deps.Literals = []string{"synthhost-77"}
	f.harness(`
mkfifo "pkg/synthhost-77-standin-key-0000"
printf 'r\n' > .lane/REPORT.md
`)
	res := f.mustRun()
	if res.Record.Outcome != OutcomeGateRefused {
		t.Fatalf("outcome %s gate %+v", res.Record.Outcome, res.Record.Gate)
	}
	raw, _ := os.ReadFile(filepath.Join(res.OutboxDir, OutboxRunJSON))
	for _, bad := range []string{"synthhost-77", "standin-key-0000"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("run.json echoes %q from a refused file name: %s", bad, raw)
		}
	}
	var special, detail bool
	for _, g := range res.Record.Gate {
		special = special || g.Kind == GateSpecialFile
		detail = detail || g.Kind == GatePublicDetail
	}
	if !special || !detail {
		t.Fatalf("findings %+v", res.Record.Gate)
	}
}

func TestRunFinalScanCatchesAFastHarnessOverTheCap(t *testing.T) {
	for name, body := range map[string]string{
		"run directory": `
i=0; while [ $i -lt 4000 ]; do echo "padding padding padding padding padding padding padding padding padding" >> "$HOME/big.txt"; i=$((i+1)); done
echo 'package pkg' > pkg/small.go
printf 'r\n' > .lane/REPORT.md
`,
		"checkout": `
i=0; while [ $i -lt 4000 ]; do echo "padding padding padding padding padding padding padding padding padding" >> pkg/big.txt; i=$((i+1)); done
printf 'r\n' > .lane/REPORT.md
`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.PollInterval = time.Hour // the sampler never gets a tick
			f.profile.Caps.MaxWorktreeBytes = 64 << 10
			f.harness(body)
			res := f.mustRun()
			if res.Record.Outcome != OutcomeResourceCap || res.Record.Publishable {
				t.Fatalf("outcome %s publishable=%v", res.Record.Outcome, res.Record.Publishable)
			}
		})
	}
}

func TestRunRefusesWhenGitLacksTheAttributeSourceOption(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	old := filepath.Join(t.TempDir(), "git")
	sh, _ := exec.LookPath("sh")
	if err := os.WriteFile(old, []byte("#!"+sh+"\nfor a in \"$@\"; do case \"$a\" in --attr-source*) exit 129;; esac; done\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.deps.GitBinary = old
	_, err := f.run()
	if err == nil || reasonOf(t, err) != ReasonBinaryUnavailable {
		t.Fatalf("got %v", err)
	}
	f.workRootEmpty()
	if _, statErr := os.Stat(filepath.Join(f.dumps, "env.txt")); statErr == nil {
		t.Fatal("the harness ran")
	}
}

func TestRunRecordsAFailedDiffDirectoryRemoval(t *testing.T) {
	f := newFixture(t)
	f.harness(successBody)
	old := removeDiffDir
	defer func() { removeDiffDir = old }()
	removeDiffDir = func(dir string) error {
		_ = removeAll(dir)
		return errors.New("removal failed")
	}
	res := f.mustRun()
	if !res.Record.CleanupFailed || res.Record.Publishable {
		t.Fatalf("a failed diff directory removal was not recorded: %+v", res.Record)
	}
	if res.Record.Outcome != OutcomeSuccess {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
}

func TestDescendantsExemptionNeedsTheStartTimeToMatch(t *testing.T) {
	other := exec.Command("sleep", "300")
	if err := other.Start(); err != nil {
		t.Skip("cannot start a sleep child")
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	all, err := descendants(os.Getpid(), nil)
	if err != nil {
		t.Fatal(err)
	}
	info, ok := all[other.Process.Pid]
	if !ok || info.start == "" {
		t.Fatalf("child not found with a start time: %+v", all)
	}
	if got, _ := descendants(os.Getpid(), map[int]string{other.Process.Pid: info.start}); len(got) != 0 {
		t.Fatalf("a matching exemption did not skip the child: %+v", got)
	}
	if got, _ := descendants(os.Getpid(), map[int]string{other.Process.Pid: "1"}); got[other.Process.Pid].start == "" {
		t.Fatal("a reused pid (different start time) was spared")
	}
}

func TestCheckGitSupportRefusesAGitWithoutTheAttributeSourceOption(t *testing.T) {
	old := filepath.Join(t.TempDir(), "git")
	sh, _ := exec.LookPath("sh")
	if err := os.WriteFile(old, []byte("#!"+sh+"\nfor a in \"$@\"; do case \"$a\" in --attr-source*) echo 'unknown option' >&2; exit 129;; esac; done\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkGitSupport(context.Background(), old); err == nil {
		t.Fatal("a git without --attr-source was accepted")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		skipOrFail(t, "git is not installed")
	}
	if err := checkGitSupport(context.Background(), real); err != nil {
		t.Fatalf("the installed git was refused: %v", err)
	}
}
