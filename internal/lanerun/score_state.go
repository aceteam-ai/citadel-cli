package lanerun

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ScoreDeps are the seams scoring runs on. Every one has a safe default; the
// caches are operator-supplied, pre-warmed directories and nothing here ever
// fetches into them.
type ScoreDeps struct {
	// Launcher starts contained test processes; nil means NewLauncher().
	Launcher Launcher
	// SearchPath is the PATH tools are found on and tests run with; empty means
	// the process PATH. Entries must be absolute.
	SearchPath string
	GitBinary  string
	// WorkRoot holds the per-score directory; empty means the system temp dir.
	WorkRoot string
	// Literals are extra strings the gate refuses; HostLiterals() is always added.
	Literals []string
	// GoModCache and GoBuildCache are the Go module cache (pre-warmed) and build
	// cache; UVCache is uv's package cache (pre-warmed). An empty one means an
	// empty directory inside the per-score directory.
	GoModCache, GoBuildCache, UVCache string

	// Diagnose, when set, receives a bounded, redacted tail of the stderr of a
	// setup command that failed, so an operator can tell why. It is never part of
	// a record.
	Diagnose func(string)

	EUID     func() int
	WallUnit time.Duration // one profile wall second; default one second
}

// Closed codes for why a setup command failed.
const (
	SetupBinaryUnavailable = "binary_unavailable"
	SetupStartFailed       = "start_failed"
	SetupTimedOut          = "timed_out"
	SetupSignaled          = "signaled"
	SetupExitNonzero       = "exit_nonzero"
)

const diagTailSize = 2048

// stderrTail keeps the last diagTailSize bytes written to it.
type stderrTail struct {
	mu  sync.Mutex
	buf []byte
}

func (b *stderrTail) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > diagTailSize {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-diagTailSize:]...)
	}
	return len(p), nil
}

func (b *stderrTail) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// redactTail makes a stderr tail safe to print: host details and the stand-in
// literals are replaced and anything that is not printable text is dropped.
func redactTail(literals []string, tail string) string {
	for _, lit := range literals {
		if len(lit) >= 3 {
			tail = strings.ReplaceAll(tail, lit, "(redacted)")
		}
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || (r >= 0x20 && r < 0x7f) {
			return r
		}
		return '?'
	}, tail)
}

// cmdResult is how one command ended.
type cmdResult struct {
	Out         []byte
	Exit        ExitInfo
	Truncated   bool
	TimedOut    bool
	StartFailed bool
	// NoBinary: the program was not found or is not trustworthy.
	NoBinary bool
	Stderr   string
}

// testRun is one test command's parsed result.
type testRun struct {
	parsedRun
	ExitOK      bool
	Truncated   bool
	TimedOut    bool
	StartFailed bool
}

// reliable says the run produced output that can be trusted to mean what it says.
func (r testRun) reliable() bool {
	return !r.Truncated && !r.TimedOut && !r.StartFailed && !r.Unreadable
}

func (r testRun) passed(id string) bool { return r.reliable() && r.Results[id] == statusPass }

// lockSet is the base content of the toolchain's root-level lock files.
type lockSet map[string][]byte

type scorer struct {
	d          ScoreDeps
	p          Profile
	tc         Toolchain
	ad         adapter
	spec       *TaskSpec
	bundle     string
	git        gitTool
	launcher   Launcher
	searchPath string
	root       string
	dirs       runDirs
	wall       time.Duration
	literals   []string
	seq        int
	meta       string
	baseLocks  lockSet
}

// checkScoreInputs holds every refusal that needs no tool, so a bad input is
// refused before anything is started or created.
func checkScoreInputs(d ScoreDeps, p Profile, spec *TaskSpec) (Toolchain, adapter, *Refusal) {
	if !PlatformSupported() {
		return Toolchain{}, nil, refuse(ReasonUnsupportedPlatform, "lane scoring needs Linux")
	}
	euid := os.Geteuid
	if d.EUID != nil {
		euid = d.EUID
	}
	if euid() == 0 {
		return Toolchain{}, nil, refuse(ReasonRunnerRoot, "lane scoring must not start as root")
	}
	if err := p.Validate(); err != nil {
		var r *Refusal
		if errors.As(err, &r) {
			return Toolchain{}, nil, r
		}
		return Toolchain{}, nil, refuse(ReasonProfileInvalid, "profile is invalid")
	}
	tc, ok := LookupToolchain(p.Repo.Toolchain)
	if !ok {
		return Toolchain{}, nil, refuse(ReasonToolchainUnknown, "toolchain is not in the closed list")
	}
	ad, r := adapterFor(tc)
	if r != nil {
		return Toolchain{}, nil, r
	}
	if !p.Repo.Offline {
		return Toolchain{}, nil, refuse(ReasonProfileInvalid, "scoring runs offline; the profile must say offline: true")
	}
	if spec == nil {
		return Toolchain{}, nil, refuse(ReasonTaskInvalid, "no task spec")
	}
	if r := spec.check(ad); r != nil {
		return Toolchain{}, nil, r
	}
	return tc, ad, nil
}

func newScorer(ctx context.Context, d ScoreDeps, p Profile, spec *TaskSpec, bundle string) (*scorer, func(), error) {
	tc, ad, r := checkScoreInputs(d, p, spec)
	if r != nil {
		return nil, nil, r
	}
	if !filepath.IsAbs(bundle) || checkBundle(bundle) != nil {
		return nil, nil, refuse(ReasonTaskInvalid, "bundle is not an absolute path to a private regular file")
	}
	searchPath := d.SearchPath
	if searchPath == "" {
		searchPath = os.Getenv("PATH")
	}
	gitBin := d.GitBinary
	if gitBin == "" {
		if g, found := resolveBinary("git", searchPath); found {
			gitBin = g
		}
	}
	if gitBin == "" || !filepath.IsAbs(gitBin) {
		return nil, nil, refuse(ReasonBinaryUnavailable, "git was not found")
	}
	if err := checkGitSupport(ctx, gitBin); err != nil {
		return nil, nil, refuse(ReasonBinaryUnavailable, "git does not support the attribute source option")
	}
	launcher := d.Launcher
	if launcher == nil {
		l, err := NewLauncher()
		if err != nil {
			return nil, nil, err
		}
		launcher = l
	}
	root, err := os.MkdirTemp(d.WorkRoot, "lane-score-")
	if err != nil {
		return nil, nil, refuse(ReasonInternal, "score directory could not be created")
	}
	cleanup := func() { _ = removeAll(root) }
	dirs := runDirs{
		home: filepath.Join(root, "home"), tmp: filepath.Join(root, "tmp"), gopath: filepath.Join(root, "gopath"),
		venv:       filepath.Join(root, "venv"),
		goModCache: orDir(d.GoModCache, root, "gomodcache"), goBuildCache: orDir(d.GoBuildCache, root, "gobuild"),
		uvCache: orDir(d.UVCache, root, "uvcache"),
	}
	for _, dir := range []string{dirs.home, dirs.tmp, dirs.gopath, filepath.Join(root, "githome")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			cleanup()
			return nil, nil, refuse(ReasonInternal, "score directory could not be populated")
		}
	}
	for _, dir := range []string{dirs.goModCache, dirs.goBuildCache, dirs.uvCache} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			cleanup()
			return nil, nil, refuse(ReasonInternal, "a cache directory could not be created")
		}
	}
	unit := d.WallUnit
	if unit <= 0 {
		unit = time.Second
	}
	return &scorer{
		d: d, p: p, tc: tc, ad: ad, spec: spec, bundle: bundle,
		git: gitTool{bin: gitBin, home: filepath.Join(root, "githome")}, launcher: launcher, searchPath: searchPath,
		root: root, dirs: dirs, wall: time.Duration(p.Caps.MaxWallSeconds) * unit,
		literals: append(HostLiterals(), d.Literals...),
	}, cleanup, nil
}

func orDir(given, root, name string) string {
	if given != "" {
		return given
	}
	return filepath.Join(root, name)
}

// newState builds one fresh checkout at the base commit, from the bundle, with
// no history after the base and no remote (the same checkout a lane run starts
// from).
func (s *scorer) newState(ctx context.Context) (*workspace, error) {
	s.seq++
	dir := filepath.Join(s.root, "ws-"+strconv.Itoa(s.seq))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	return prepareWorkspace(ctx, s.git, dir, s.bundle, s.spec.Base, s.p.Repo.SizeCapBytes)
}

// applyPatch applies a unified diff to the checkout with the runner's own git.
// git refuses a path outside the tree, through a link or into .git.
func (s *scorer) applyPatch(ctx context.Context, ws *workspace, patch []byte) error {
	file := filepath.Join(s.root, "patch-"+strconv.Itoa(s.seq)+".diff")
	if err := os.WriteFile(file, patch, 0o600); err != nil {
		return err
	}
	defer os.Remove(file)
	_, _, err := s.git.run(ctx, ws.work, nil, 1<<20, "apply", "--whitespace=nowarn", file)
	return err
}

// readBaseLocks records the toolchain's lock files as they are at the base.
func (s *scorer) readBaseLocks(ws *workspace) {
	s.baseLocks = lockSet{}
	for _, name := range s.ad.lockFiles() {
		if b, err := readRooted(ws.work, name, 32<<20); err == nil {
			s.baseLocks[name] = b
		}
	}
}

func (s *scorer) lockHashes() map[string]string {
	out := map[string]string{}
	for name, b := range s.baseLocks {
		out[name] = sha256Hex(b)
	}
	return out
}

// restoreLocks puts the base lock files back, so no command ever resolves from
// a lock file the patch changed, and removes one the base did not have.
func (s *scorer) restoreLocks(ws *workspace) error {
	for _, name := range s.ad.lockFiles() {
		if b, ok := s.baseLocks[name]; ok {
			if err := writeRootedFile(ws.work, name, b); err != nil {
				return err
			}
			continue
		}
		if err := removeRootedFile(ws.work, name); err != nil {
			return err
		}
	}
	return nil
}

// overlay writes the key tests into the checkout, replacing whatever is at the
// same path, so a candidate's own copy of a key test never counts.
func (s *scorer) overlay(ws *workspace, files []KeyTest) error {
	for _, k := range files {
		if err := writeRootedFile(ws.work, k.Path, []byte(k.Content)); err != nil {
			return err
		}
	}
	return nil
}

func (s *scorer) env() []string {
	env := []string{"PATH=" + s.searchPath, "HOME=" + s.dirs.home, "TMPDIR=" + s.dirs.tmp, "LC_ALL=C"}
	env = append(env, s.tc.OfflineEnv...)
	return append(env, s.ad.extraEnv(s.dirs)...)
}

// exec runs one fixed argv in dir as a contained process with the profile's wall
// cap and log cap. The environment is built from scratch.
func (s *scorer) exec(ctx context.Context, dir string, argv []string) cmdResult {
	bin, ok := resolveBinary(argv[0], s.searchPath)
	if !ok {
		return cmdResult{StartFailed: true, NoBinary: true}
	}
	out := &boundedBuffer{limit: s.p.Caps.MaxLogBytes}
	errTail := &stderrTail{}
	cctx, cancel := context.WithTimeout(ctx, s.wall)
	defer cancel()
	proc, err := s.launcher.Start(Spec{Path: bin, Args: argv[1:], Env: s.env(), Dir: dir, Stdout: out, Stderr: errTail})
	if err != nil {
		return cmdResult{StartFailed: true}
	}
	type waited struct {
		exit ExitInfo
		err  error
	}
	done := make(chan waited, 1)
	go func() {
		e, werr := proc.Wait()
		done <- waited{e, werr}
	}()
	var res cmdResult
	select {
	case w := <-done:
		res.Exit = w.exit
		res.StartFailed = w.err != nil
	case <-cctx.Done():
		res.TimedOut = true
		_ = proc.Kill()
		<-done
	}
	// Whatever the child left behind is swept before anything else runs.
	if proc.Kill() != nil {
		res.StartFailed = true
	}
	res.Out, res.Truncated = out.b, out.truncated
	res.Stderr = errTail.String()
	return res
}

// setup builds the toolchain's environment from the lock file as it is at the
// base. It runs in a pristine base checkout, before any patch exists.
// It returns "" on success and a closed failure code otherwise.
func (s *scorer) setup(ctx context.Context, ws *workspace) string {
	argv := buildSetup(s.tc, s.p.Repo.Offline)
	r := s.exec(ctx, ws.work, argv)
	code := ""
	switch {
	case r.NoBinary:
		code = SetupBinaryUnavailable
	case r.StartFailed:
		code = SetupStartFailed
	case r.TimedOut:
		code = SetupTimedOut
	case r.Exit.Signaled:
		code = SetupSignaled
	case r.Exit.Code != 0:
		code = SetupExitNonzero
	}
	if code != "" && s.d.Diagnose != nil {
		detail := r.Stderr
		if r.NoBinary {
			detail = argv[0] + ": " + describeBinary(argv[0], s.searchPath)
		}
		s.d.Diagnose(code + ": " + redactTail(s.literals, detail))
	}
	return code
}

// runTests runs the row's test command over targets in the checkout and parses
// the result.
func (s *scorer) runTests(ctx context.Context, ws *workspace, targets []string) testRun {
	r := s.exec(ctx, ws.work, buildTest(s.tc, s.p.Repo.Offline, targets))
	run := testRun{ExitOK: r.Exit.Code == 0 && !r.Exit.Signaled, Truncated: r.Truncated, TimedOut: r.TimedOut, StartFailed: r.StartFailed}
	run.parsedRun = s.ad.parse(r.Out, r.Exit.Code, s.meta)
	return run
}

func existsIn(ws *workspace) func(string) bool {
	return func(rel string) bool {
		_, err := os.Lstat(filepath.Join(ws.work, filepath.FromSlash(rel)))
		return err == nil
	}
}

// writeRootedFile replaces the file at rel with data, creating missing parent
// directories, without following a link out of the tree or through a link in
// it.
func writeRootedFile(work, rel string, data []byte) error {
	r, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer r.Close()
	segs := strings.Split(rel, "/")
	for i := range segs[:len(segs)-1] {
		dir := strings.Join(segs[:i+1], "/")
		st, err := r.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := r.Mkdir(dir, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case !st.IsDir():
			return errors.New("a parent of the path is not a directory")
		}
	}
	if st, err := r.Lstat(rel); err == nil {
		if st.IsDir() {
			return errors.New("the path is a directory")
		}
		if err := r.Remove(rel); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := r.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func removeRootedFile(work, rel string) error {
	r, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer r.Close()
	st, err := r.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || st.IsDir() {
		return errors.New("cannot remove the path")
	}
	return r.Remove(rel)
}

// selectTargets is the adapter's target rule with every selected target held to
// the same syntax a task spec's targets are: a file name the patch chose can
// never reach the test command as an option.
func (s *scorer) selectTargets(changed []string, exists func(string) bool) []string {
	var out []string
	for _, t := range s.ad.selectTargets(changed, exists) {
		if s.ad.validTarget(t) {
			out = append(out, t)
		}
	}
	return out
}
