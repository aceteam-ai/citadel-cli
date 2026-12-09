package lanerun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

const (
	maxTaskBytes   = 64 << 10
	stderrTailSize = 8 << 10
	receiptTimeout = 30 * time.Second
)

// Deps is everything Run needs from the outside. Every seam has a safe default
// or refuses; none is read from the process environment except where noted.
type Deps struct {
	Registry *harnessregistry.Registry
	Gateway  Gateway
	// Launcher starts contained processes; nil means NewLauncher().
	Launcher Launcher
	// Egress and Identity are the seams for #2208 and #2207; nil means unknown.
	Egress   EgressLock
	Identity IdentityCheck
	// OutboxRoot receives one directory per run. Required.
	OutboxRoot string
	// WorkRoot holds the per-run directories; empty means the system temp dir.
	WorkRoot string
	// SearchPath is the PATH the harness and git are found on; empty means the
	// process PATH. Entries must be absolute.
	SearchPath string
	// GitBinary overrides the git lookup.
	GitBinary string
	// Literals are extra strings the output gate refuses; HostLiterals() is
	// always added.
	Literals []string
	// ReportSweep, when set, receives the startup sweep's report once per run,
	// before the run directory is created. The report names local paths, so it is
	// for the operator and never enters a run record.
	ReportSweep func(SweepReport)

	// Test and tuning hooks; zero values give the production behavior.
	EUID         func() int
	Now          func() time.Time
	NewRunID     func() (string, error)
	WallUnit     time.Duration // one profile wall second; default one second
	PollInterval time.Duration // progress and cap sampling; default one second
	StallWindow  time.Duration // no-progress window; default a tenth of the wall cap
}

// Task is one task's inputs. Text is the issue as filed, written to a file in
// the checkout and never to argv.
type Task struct {
	Text   string
	Bundle string // absolute path of a git bundle
	Base   string // the commit the bundle is checked out at
	// CurrentHead, when set, is the repository's current head; a base that is
	// behind it is a stale base and the run does not start.
	CurrentHead string
}

// Result is what Run returns once a run has been recorded.
type Result struct {
	RunID     string
	OutboxDir string
	Record    RunRecord
}

// Run runs exactly one task through exactly one harness. A *Refusal error means
// nothing was started. Otherwise the run is recorded in the outbox with an
// outcome (the outcome may be a failure) and the error is nil unless the outbox
// itself could not be written. The per-run directory, which holds the harness
// config, home and checkout, is removed on every exit path.
func Run(ctx context.Context, d Deps, p Profile, t Task) (*Result, error) {
	if !PlatformSupported() {
		return nil, refuse(ReasonUnsupportedPlatform, "lane runs need Linux")
	}
	euid := os.Geteuid
	if d.EUID != nil {
		euid = d.EUID
	}
	if euid() == 0 {
		return nil, refuse(ReasonRunnerRoot, "lane runs must not start as root")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if d.Registry == nil || d.Gateway == nil || d.OutboxRoot == "" || !filepath.IsAbs(d.OutboxRoot) {
		return nil, refuse(ReasonInternal, "runner dependencies are incomplete")
	}
	entry, ok := d.Registry.Lookup(p.Harness)
	if !ok || entry.ID != p.Harness {
		return nil, refuse(ReasonHarnessUnknown, "harness is not in the registry")
	}
	if r := CheckRenderable(entry); r != nil {
		return nil, r
	}
	if r := checkTask(t); r != nil {
		return nil, r
	}
	egress := EgressUnknown
	if d.Egress != nil {
		if s, err := d.Egress.State(ctx, p, euid()); err == nil {
			egress = s
		}
	}
	if p.PrivateRepo && egress != EgressActive {
		return nil, refuse(ReasonEgressUnproven, "a private repository needs a proven egress lock")
	}
	// Until the identity separation of #2207 exists the harness runs as the
	// runner's own user, so a private repository needs a check that says
	// otherwise; a missing check fails closed for it. A public profile may start
	// without one.
	if d.Identity != nil {
		if err := d.Identity(ctx, p); err != nil {
			return nil, refuse(ReasonIdentity, "harness identity check failed")
		}
	} else if p.PrivateRepo {
		return nil, refuse(ReasonIdentity, "a private repository needs an identity check")
	}
	searchPath := d.SearchPath
	if searchPath == "" {
		searchPath = os.Getenv("PATH")
	}
	binary, found := resolveBinary(entry.Binary, searchPath)
	if !found {
		return nil, refuse(ReasonBinaryUnavailable, "the harness executable was not found or is not trustworthy")
	}
	gitBin := d.GitBinary
	if gitBin == "" {
		g, found := resolveBinary("git", searchPath)
		if !found {
			// A lookup on the process PATH gets the same ownership and mode
			// checks as the injected path.
			if lp, err := exec.LookPath("git"); err == nil && filepath.IsAbs(lp) {
				g, found = resolveBinary("git", filepath.Dir(lp))
			}
		}
		if found {
			gitBin = g
		}
	}
	if gitBin == "" || !filepath.IsAbs(gitBin) {
		return nil, refuse(ReasonBinaryUnavailable, "git was not found")
	}
	if err := checkGitSupport(ctx, gitBin); err != nil {
		return nil, refuse(ReasonBinaryUnavailable, "git does not support the attribute source option")
	}
	launcher := d.Launcher
	if launcher == nil {
		l, err := NewLauncher()
		if err != nil {
			return nil, err
		}
		launcher = l
	}
	newID := newRunID
	if d.NewRunID != nil {
		newID = d.NewRunID
	}
	runID, err := newID()
	if err != nil || !runIDPattern.MatchString(runID) {
		return nil, refuse(ReasonInternal, "run id could not be allocated")
	}
	if err := os.MkdirAll(d.OutboxRoot, 0o700); err != nil {
		return nil, refuse(ReasonInternal, "outbox root is not writable")
	}
	// Startup sweep: remove what a killed runner left behind immediately before
	// this run adds its own directory, so a SIGKILLed run does not leak its
	// directory forever and a refused run never sweeps at all. The sweep only
	// removes directories this user's own dead process created and never signals
	// anything. It is housekeeping, so a work root it cannot read is reported by
	// the directory creation below instead of refusing the run.
	workRoot := d.WorkRoot
	if workRoot == "" {
		workRoot = os.TempDir()
	}
	if rep, err := SweepStaleRuns(workRoot); err == nil && d.ReportSweep != nil {
		d.ReportSweep(rep)
	}
	root, err := os.MkdirTemp(workRoot, runDirPrefix)
	if err != nil {
		return nil, refuse(ReasonInternal, "run directory could not be created")
	}
	defer removeAll(root)
	if err := writeRunOwner(root); err != nil {
		return nil, refuse(ReasonInternal, "run directory could not be marked")
	}
	if r := makeRunDirs(root); r != nil {
		return nil, r
	}

	now := d.Now
	if now == nil {
		now = time.Now
	}
	started := now()
	rr := &runner{
		d: d, p: p, t: t, entry: entry, runID: runID, root: root, binary: binary, launcher: launcher,
		git: gitTool{bin: gitBin, home: filepath.Join(root, "githome")}, searchPath: searchPath,
		outDir: filepath.Join(d.OutboxRoot, runID), egress: egress, started: started, now: now,
	}
	return rr.run(ctx)
}

func newRunID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "lane-" + hex.EncodeToString(b[:]), nil
}

func makeRunDirs(root string) *Refusal {
	for _, d := range []string{"home", "config", "tmp", "githome"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			return refuse(ReasonInternal, "run directory could not be populated")
		}
	}
	return nil
}

func checkTask(t Task) *Refusal {
	if t.Text == "" || len(t.Text) > maxTaskBytes || !utf8.ValidString(t.Text) || strings.ContainsRune(t.Text, 0) {
		return refuse(ReasonTaskInvalid, "task text is empty, too large or not UTF-8")
	}
	if !commitPattern.MatchString(t.Base) || (t.CurrentHead != "" && !commitPattern.MatchString(t.CurrentHead)) {
		return refuse(ReasonTaskInvalid, "base and current head must be full commit ids")
	}
	if !filepath.IsAbs(t.Bundle) {
		return refuse(ReasonTaskInvalid, "bundle path must be absolute")
	}
	if err := checkBundle(t.Bundle); err != nil {
		return refuse(ReasonTaskInvalid, "bundle is not a private regular file")
	}
	return nil
}

type runner struct {
	d          Deps
	p          Profile
	t          Task
	entry      *harnessregistry.Entry
	runID      string
	root       string
	binary     string
	launcher   Launcher
	git        gitTool
	searchPath string
	outDir     string
	egress     EgressState
	started    time.Time
	now        func() time.Time

	// What a finished run produced.
	obs        Observation
	patch      []byte
	patchOver  bool
	files      []ChangedFile
	report     []byte
	haveReport bool
	findings   []GateFinding
	exit       *Exit
	progress   *bool
	timedOut   bool
	// diffCleanupFailed: the directory holding the diff copy could not be removed.
	diffCleanupFailed bool
}

func (r *runner) finalize(o Outcome) (*Result, error) {
	// The per-run directory goes first, and a failure to remove it is recorded
	// and makes the run unpublishable: it may still hold harness material.
	cleanupFailed := removeAll(r.root) != nil || r.diffCleanupFailed
	rec := RunRecord{
		SchemaVersion: RunSchemaVersion, RunID: r.runID, Profile: r.p.Name, ProfileDigest: r.p.Digest(),
		Harness: r.p.Harness, Model: r.p.Model, BaseCommit: r.t.Base,
		HostClass: runtime.GOOS + "_" + runtime.GOARCH, EgressLock: r.egress.String(),
		StartedAt: nowUTC(r.started), DurationMS: r.now().Sub(r.started).Milliseconds(),
		Outcome: o, OutcomeClass: ClassOf(o), Publishable: Publishable(o) && !cleanupFailed, CleanupFailed: cleanupFailed,
		Exit: r.exit, TimedOut: r.timedOut, Progressing: r.progress,
		ModelsSeen: modelsSeen(r.obs.Receipts), ReportBytes: len(r.report),
		Patch: PatchRecord{SHA256: sha256Hex(r.patch), Bytes: len(r.patch), Files: len(r.files), OverCap: r.patchOver},
		Gate:  append([]GateFinding{}, r.findings...),
	}
	res := &Result{RunID: r.runID, OutboxDir: r.outDir, Record: rec}
	if err := writeOutbox(r.outDir, rec, r.patch, r.report, r.haveReport); err != nil {
		return res, refuse(ReasonInternal, "outbox could not be written")
	}
	return res, nil
}

func modelsSeen(rs []Receipt) []string {
	seen := map[string]bool{}
	for _, r := range rs {
		seen[r.Model] = true
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func (r *runner) run(ctx context.Context) (*Result, error) {
	if r.t.CurrentHead != "" && r.t.CurrentHead != r.t.Base {
		return r.finalize(OutcomeStaleBase)
	}
	sess, err := r.d.Gateway.Open(ctx, GatewayRequest{RunID: r.runID, CredentialRef: r.p.CredentialRef, Model: r.p.Model, Wire: r.entry.Wire})
	if err != nil {
		if errors.Is(err, ErrCredentialUnavailable) || errors.Is(err, ErrCredentialRejected) {
			return r.finalize(OutcomeCredential)
		}
		return r.finalize(OutcomeGatewayDown)
	}
	defer sess.Close()
	ep := sess.Endpoint()
	models, err := sess.Models(ctx)
	if err != nil {
		return r.finalize(OutcomeGatewayDown)
	}
	if !containsString(models, r.p.Model) {
		return r.finalize(OutcomeModelUnavailable)
	}
	ws, err := prepareWorkspace(ctx, r.git, r.root, r.t.Bundle, r.t.Base, r.p.Repo.SizeCapBytes)
	if err != nil {
		if errors.Is(err, errBaseMissing) {
			return r.finalize(OutcomeStaleBase)
		}
		return r.finalize(OutcomeSetupFailed)
	}
	if err := ws.writeLaneFiles(overlayFor(r.p), taskFile(r.t.Text)); err != nil {
		return r.finalize(OutcomeSetupFailed)
	}
	rendered, ref := Render(RenderInput{
		Entry: r.entry, Binary: r.binary, RunID: r.runID, Model: r.p.Model, BaseURL: ep.BaseURL, HarnessKey: ep.HarnessKey,
		Dirs: RunDirs{Home: filepath.Join(r.root, "home"), Config: filepath.Join(r.root, "config"),
			Tmp: filepath.Join(r.root, "tmp"), Work: ws.work},
		Path: r.searchPath, KeepRepoInstructions: r.p.KeepRepoInstructions,
	})
	if ref != nil {
		return nil, ref
	}
	r.execute(ctx, ws, rendered)
	return r.collect(ctx, ws, sess, ep)
}

// execute starts the harness and supervises it: the wall cap, the log and
// run-directory caps, cancellation and a progress signal. The wall timer and
// cancellation are never behind a directory scan: a slow scan can delay a
// sample but not a kill. It always ends with a sweep that kills anything still
// alive below the harness.
func (r *runner) execute(ctx context.Context, ws *workspace, rendered *Rendered) {
	logs := &logCounter{limit: r.p.Caps.MaxLogBytes}
	stderr := &tailBuffer{c: logs}
	proc, err := r.launcher.Start(Spec{
		Path: rendered.Path, Args: rendered.Args, Env: rendered.Env, Dir: ws.work,
		Stdout: countWriter{logs}, Stderr: stderr,
	})
	if err != nil {
		r.obs.SpawnFailed = true
		return
	}
	waited := make(chan struct{})
	var exit ExitInfo
	var waitErr error
	go func() {
		exit, waitErr = proc.Wait()
		close(waited)
	}()

	unit := r.d.WallUnit
	if unit <= 0 {
		unit = time.Second
	}
	wall := time.Duration(r.p.Caps.MaxWallSeconds) * unit
	poll := r.d.PollInterval
	if poll <= 0 {
		poll = time.Second
	}
	stall := r.d.StallWindow
	if stall <= 0 {
		stall = max(wall/10, 3*poll)
	}

	var killOnce sync.Once
	kill := func() { killOnce.Do(func() { _ = proc.Kill() }) }
	var lastProgress atomic.Int64 // unix nanoseconds of the last observed change
	lastProgress.Store(time.Now().UnixNano())
	capHit := make(chan struct{}, 1)
	stopSampler := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // sampler: caps and progress; it may be slow, it never kills
		defer wg.Done()
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		_, lastFP := scanTree(r.root, ws.work)
		lastLog := logs.total.Load()
		for {
			select {
			case <-stopSampler:
				return
			case <-ticker.C:
				size, fp := scanTree(r.root, ws.work)
				if fp != lastFP || logs.total.Load() != lastLog {
					lastFP, lastLog = fp, logs.total.Load()
					lastProgress.Store(time.Now().UnixNano())
				}
				if size > r.p.Caps.MaxWorktreeBytes || logs.over.Load() {
					select {
					case capHit <- struct{}{}:
					default:
					}
					return
				}
			}
		}
	}()
	timer := time.NewTimer(wall)
	defer timer.Stop()
	select {
	case <-waited:
	case <-ctx.Done():
		r.obs.Cancelled = true
		kill()
	case <-capHit:
		r.obs.CapExceeded = true
		kill()
	case <-timer.C:
		kill() // first; progress is judged from the samples already taken
		p := time.Since(time.Unix(0, lastProgress.Load())) <= stall
		r.progress = &p
		r.timedOut = true
		r.obs.TimedOut, r.obs.Progressing = true, p
	}
	<-waited
	close(stopSampler)
	wg.Wait()
	// Whatever the harness left running is killed before anything reads the
	// checkout, so nothing can change it while the patch is computed.
	if err := proc.Kill(); err != nil {
		r.obs.ContainmentFailed = true
	}
	// One last look at the whole run directory: a harness that exits faster than
	// the sampler's first tick must not slip past the cap.
	if size, _ := scanTree(r.root, ws.work); size > r.p.Caps.MaxWorktreeBytes {
		r.obs.CapExceeded = true
	}
	if waitErr != nil {
		r.obs.SpawnFailed = true
		return
	}
	if !r.obs.TimedOut && !r.obs.CapExceeded && !r.obs.Cancelled {
		r.exit = &Exit{Code: exit.Code, Signaled: exit.Signaled}
		r.obs.ExitCode, r.obs.Signaled = exit.Code, exit.Signaled
	}
	r.obs.StderrTail = stderr.String()
	if logs.over.Load() {
		r.obs.CapExceeded = true
	}
}

// collect reads what the run produced, applies the gate and classifies.
func (r *runner) collect(ctx context.Context, ws *workspace, sess GatewaySession, ep Endpoint) (*Result, error) {
	r.obs.PinnedModel = r.p.Model
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), receiptTimeout)
	receipts, rerr := sess.Receipts(rctx)
	cancel()
	r.obs.Receipts, r.obs.ReceiptsErr = receipts, rerr != nil

	gctx := context.WithoutCancel(ctx)
	diff, files, tooBig, snapFindings, err := ws.diff(gctx, r.d.WorkRoot, r.p.Caps.MaxPatchBytes, r.p.Caps.MaxWorktreeBytes)
	r.diffCleanupFailed = ws.diffCleanupFailed
	if errors.Is(err, errCheckoutLarge) {
		// The checkout outgrew the cap, so the snapshot refuses to copy it. The run
		// is recorded without a patch and the cap outcome decides.
		r.patchOver = true
		r.findings = append(r.findings, GateFinding{Kind: GatePatchTooLarge})
		r.obs.GateRefused, r.obs.PatchNonEmpty = true, true
		return r.finalize(Classify(r.entry.Signals, r.obs))
	}
	if err != nil {
		r.obs.SetupFailed = true
		return r.finalize(Classify(r.entry.Signals, r.obs))
	}
	report, found, bad := ws.readReport(r.p.Caps.MaxReportBytes)
	r.files, r.report, r.haveReport = files, report, found
	if tooBig {
		r.patchOver = true
	} else {
		r.patch = diff
	}
	facts := ParseDiff(diff, files)
	if tooBig {
		facts = PatchFacts{Size: r.p.Caps.MaxPatchBytes + 1, Files: files}
	}
	cfg := GateConfig{
		ProtectedPaths: r.p.ProtectedPaths, MaxPatchBytes: r.p.Caps.MaxPatchBytes, MaxChangedFiles: r.p.Caps.MaxChangedFiles,
		MaxReportBytes: r.p.Caps.MaxReportBytes,
		Literals:       append(append(HostLiterals(), r.d.Literals...), ep.HarnessKey),
	}
	r.findings = append(RedactFindings(cfg.Literals, snapFindings), EvaluateGate(cfg, facts, report)...)
	if bad {
		r.findings = append(r.findings, GateFinding{Kind: GateInvalidPath, Path: OutboxReport})
	}
	r.obs.GateRefused = len(r.findings) > 0
	r.obs.PatchNonEmpty = len(diff) > 0 || tooBig
	r.obs.HasReport = found && len(strings.TrimSpace(string(report))) > 0
	return r.finalize(Classify(r.entry.Signals, r.obs))
}

func containsString(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// logCounter counts harness output against the profile's log cap. The output
// itself is not kept: the outbox carries a patch and a report, not a transcript.
type logCounter struct {
	total atomic.Int64
	limit int64
	over  atomic.Bool
}

func (c *logCounter) add(n int) {
	if c.total.Add(int64(n)) > c.limit {
		c.over.Store(true)
	}
}

type countWriter struct{ c *logCounter }

func (w countWriter) Write(p []byte) (int, error) { w.c.add(len(p)); return len(p), nil }

// tailBuffer keeps the last stderrTailSize bytes for the registry's stderr
// patterns and counts everything against the log cap.
type tailBuffer struct {
	c   *logCounter
	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.c.add(len(p))
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > stderrTailSize {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-stderrTailSize:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func overlayFor(p Profile) string {
	row, _ := LookupToolchain(p.Repo.Toolchain)
	var sb strings.Builder
	sb.WriteString("# Lane instructions\n\n")
	sb.WriteString("You are working in a quarantined checkout at a fixed commit. These rules come from the runner and\n")
	sb.WriteString("apply on top of anything the repository's own files say.\n\n")
	sb.WriteString("- Work only inside this checkout. Do not read or write outside it.\n")
	sb.WriteString("- Do not fetch, clone, download or install anything, and do not contact any network address.\n")
	sb.WriteString("- Do not use or look for credentials. There are none for you to use.\n")
	sb.WriteString("- Do not edit the " + LaneDirName + " directory except to write " + LaneDirName + "/REPORT.md.\n")
	sb.WriteString("- Do not edit these protected paths (a change to any of them is refused):\n")
	for _, pp := range append(append([]string(nil), alwaysProtected...), p.ProtectedPaths...) {
		sb.WriteString("  - " + pp + "\n")
	}
	sb.WriteString("- Keep the change small and the report short. Do not put host names, user names, home paths,\n")
	sb.WriteString("  addresses or secrets in the patch or the report.\n")
	sb.WriteString(fmt.Sprintf("- Toolchain: %s. Test command template: %s\n", row.ID, strings.Join(row.TestTemplate, " ")))
	return sb.String()
}

func taskFile(text string) string {
	return "# Task\n\n" + text + "\n"
}
