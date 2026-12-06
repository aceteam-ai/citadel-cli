package lanerun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Score and validation output files and schema versions.
const (
	ScoreFileName         = "score.json"
	ScoreSchemaVersion    = 1
	ValidateSchemaVersion = 1
	// ValidateRuns is how many times a task's tests run in each state; a test
	// whose result differs between them is flaky.
	ValidateRuns = 3

	maxOwnTests = 50
)

// TestCounts is how many of a list of tests passed.
type TestCounts struct {
	Total  int `json:"total"`
	Passed int `json:"passed"`
}

// Footprint is diagnostic only: it never feeds resolved.
type Footprint struct {
	// Jaccard is |touched and key files| / |touched or key files|.
	Jaccard float64 `json:"jaccard"`
	// ChangedLineRatio is the candidate's changed lines over the real fix's.
	ChangedLineRatio float64 `json:"changed_line_ratio"`
}

// ScoreRecord is score.json. It holds closed codes, counts, hashes, repository
// relative paths and test ids; never matched text, host details or output.
type ScoreRecord struct {
	SchemaVersion int `json:"schema_version"`
	// Mode is "key" (scored against an answer key) or "live" (the automatic gate
	// for work with no key; resolved is left unset).
	Mode          string `json:"mode"`
	Profile       string `json:"profile"`
	ProfileDigest string `json:"profile_digest"`
	Toolchain     string `json:"toolchain"`
	BaseCommit    string `json:"base_commit"`
	PatchSHA256   string `json:"patch_sha256"`
	Offline       bool   `json:"offline"`

	PatchApplied bool          `json:"patch_applied"`
	GateOK       bool          `json:"gate_ok"`
	Gate         []GateFinding `json:"gate"`

	// LockSHA256 are the base lock files the environment was built from.
	LockSHA256 map[string]string `json:"lock_sha256"`
	SetupOK    bool              `json:"setup_ok"`
	// SetupFailure is a closed code for why the environment could not be built.
	SetupFailure string   `json:"setup_failure,omitempty"`
	Targets      []string `json:"targets"`

	BuildOK      *bool       `json:"build_ok,omitempty"`
	TestsOK      *bool       `json:"tests_ok,omitempty"`
	KeyTestsPass *bool       `json:"key_tests_pass,omitempty"`
	F2P          *TestCounts `json:"f2p,omitempty"`
	P2P          *TestCounts `json:"p2p,omitempty"`
	Resolved     *bool       `json:"resolved,omitempty"`

	OwnTestValid bool       `json:"own_test_valid"`
	OwnTests     []string   `json:"own_tests,omitempty"`
	Footprint    *Footprint `json:"footprint,omitempty"`

	HarnessLogScanned    bool                   `json:"harness_log_scanned"`
	ContaminationSuspect bool                   `json:"contamination_suspect"`
	Contamination        []ContaminationFinding `json:"contamination"`
}

// ScoreInput is one candidate to score.
type ScoreInput struct {
	Spec   *TaskSpec
	Patch  []byte
	Bundle string
	// Live scores work that has no answer key: the key tests, f2p and p2p are
	// not used and Resolved stays unset.
	Live bool
	// HarnessLog is the harness's log, when there is one to scan. Truncated says
	// it was cut at the profile's log cap.
	HarnessLog          []byte
	HarnessLogProvided  bool
	HarnessLogTruncated bool
}

func ptr[T any](v T) *T { return &v }

// Score applies a candidate patch at the base commit, runs the toolchain's
// tests offline, and returns the record. Nothing in the patch, the task spec or
// the profile supplies a command: the argv comes from the profile's toolchain
// row, and no command runs at all for a patch the output gate refused.
//
// The order is: the environment is built from the base checkout's lock file;
// the patch is applied and its patch recomputed by the same fresh-repository
// path a lane run uses, then judged by EvaluateGate (plus the toolchain's lock
// files as protected paths); candidate tests run on the candidate; the
// candidate's own tests are re-run alone at the base; and only then are the key
// tests written over the tree and the answer key run. Lock files are restored to
// the base content before every command.
func Score(ctx context.Context, d ScoreDeps, p Profile, in ScoreInput) (*ScoreRecord, error) {
	mode := "key"
	if in.Live {
		mode = "live"
	}
	if in.Spec == nil {
		return nil, refuse(ReasonTaskInvalid, "no task spec")
	}
	if !in.Live {
		if r := in.Spec.requireKeyed(); r != nil {
			return nil, r
		}
	}
	s, cleanup, err := newScorer(ctx, d, p, in.Spec, in.Bundle)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	rec := &ScoreRecord{
		SchemaVersion: ScoreSchemaVersion, Mode: mode, Profile: p.Name, ProfileDigest: p.Digest(), Toolchain: s.tc.ID,
		BaseCommit: in.Spec.Base, PatchSHA256: sha256Hex(in.Patch), Offline: p.Repo.Offline,
		Gate: []GateFinding{}, LockSHA256: map[string]string{}, Targets: []string{}, Contamination: []ContaminationFinding{},
	}
	if !in.Live {
		rec.F2P = &TestCounts{Total: len(in.Spec.F2P)}
		rec.P2P = &TestCounts{Total: len(in.Spec.P2P)}
	}
	if in.HarnessLogProvided {
		rec.HarnessLogScanned = true
		rec.Contamination = append(rec.Contamination, ScanHarnessLog(in.HarnessLog, in.HarnessLogTruncated)...)
		rec.ContaminationSuspect = len(rec.Contamination) > 0
	}
	finish := func() (*ScoreRecord, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !in.Live {
			// A refused or unscored candidate is not resolved; Resolved stays unset only in live mode.
			if rec.Resolved == nil {
				rec.Resolved = ptr(false)
			}
		}
		return rec, nil
	}

	if int64(len(in.Patch)) > p.Caps.MaxPatchBytes {
		rec.Gate = append(rec.Gate, GateFinding{Kind: GatePatchTooLarge})
		return finish()
	}

	// The environment comes from the base checkout, before any patch exists.
	baseWS, err := s.newState(ctx)
	if err != nil {
		return nil, scoreSetupError(ctx, err)
	}
	s.readBaseLocks(baseWS)
	s.meta = s.ad.meta(baseWS.work)
	rec.LockSHA256 = s.lockHashes()
	rec.SetupFailure = s.setup(ctx, baseWS)
	rec.SetupOK = rec.SetupFailure == ""

	candWS, err := s.newState(ctx)
	if err != nil {
		return nil, scoreSetupError(ctx, err)
	}
	if len(in.Patch) > 0 {
		if err := s.applyPatch(ctx, candWS, in.Patch); err != nil {
			rec.Gate = append(rec.Gate, GateFinding{Kind: GatePatchUnread})
			return finish()
		}
	}
	rec.PatchApplied = true
	diff, files, tooBig, snapFindings, err := candWS.diff(context.WithoutCancel(ctx), s.root, p.Caps.MaxPatchBytes, p.Caps.MaxWorktreeBytes)
	if errors.Is(err, errCheckoutLarge) {
		rec.Gate = append(rec.Gate, GateFinding{Kind: GatePatchTooLarge})
		return finish()
	}
	if err != nil {
		return nil, scoreSetupError(ctx, err)
	}
	facts := ParseDiff(diff, files)
	if tooBig {
		facts = PatchFacts{Size: p.Caps.MaxPatchBytes + 1, Files: files}
	}
	cfg := GateConfig{
		ProtectedPaths: append(append([]string(nil), p.ProtectedPaths...), lockPatterns(s.ad.lockFiles())...),
		MaxPatchBytes:  p.Caps.MaxPatchBytes, MaxChangedFiles: p.Caps.MaxChangedFiles, Literals: s.literals,
	}
	rec.Gate = append(RedactFindings(cfg.Literals, snapFindings), EvaluateGate(cfg, facts, nil)...)
	if rec.Gate == nil {
		rec.Gate = []GateFinding{}
	}
	rec.GateOK = len(rec.Gate) == 0
	if !in.Live {
		rec.Footprint = footprint(diff, files, in.Spec)
	}
	if !rec.GateOK || !rec.SetupOK {
		return finish()
	}

	// Targets: the task's, plus what the candidate's own change selects, plus
	// (when there is a key) the key tests' own packages.
	changed := make([]string, 0, len(files))
	changedTests := map[string]bool{}
	for _, f := range files {
		changed = append(changed, f.Path)
		if s.ad.isTestFile(f.Path) && f.NewMode != "000000" {
			changedTests[f.Path] = true
		}
	}
	keyPaths := make([]string, 0, len(in.Spec.KeyTests))
	if !in.Live {
		for _, k := range in.Spec.KeyTests {
			keyPaths = append(keyPaths, k.Path)
		}
	}
	// The key test files exist only after the overlay; treat them as present.
	keySet := map[string]bool{}
	for _, k := range keyPaths {
		keySet[k] = true
	}
	exists := existsIn(candWS)
	targets := unionTargets(in.Spec.Targets, s.selectTargets(append(changed, keyPaths...), func(rel string) bool {
		return keySet[rel] || exists(rel) || dirHasKey(keySet, rel)
	}))
	rec.Targets = targets
	if len(targets) == 0 {
		return finish()
	}

	if err := s.restoreLocks(candWS); err != nil {
		return nil, refuse(ReasonInternal, "lock files could not be restored")
	}
	cRun := s.runTests(ctx, candWS, targets)

	// The candidate's own tests, alone, at the base.
	if len(changedTests) > 0 {
		rec.OwnTestValid, rec.OwnTests = s.ownTests(ctx, candWS, diff, changedTests, targets, cRun)
	}

	if in.Live {
		rec.BuildOK = ptr(cRun.reliable() && !cRun.BuildFailed)
		rec.TestsOK = ptr(cRun.reliable() && cRun.ExitOK && !cRun.BuildFailed)
		return finish()
	}

	if err := s.overlay(candWS, in.Spec.KeyTests); err != nil {
		// The candidate's own tree can make the key tests unwritable (a key path
		// that is a directory there). That is a candidate that cannot be scored
		// against the key, not an internal error.
		rec.KeyTestsPass = ptr(false)
		return finish()
	}
	if err := s.restoreLocks(candWS); err != nil {
		return nil, refuse(ReasonInternal, "lock files could not be restored")
	}
	kRun := s.runTests(ctx, candWS, targets)
	rec.BuildOK = ptr(kRun.reliable() && !kRun.BuildFailed)
	rec.TestsOK = ptr(kRun.reliable() && kRun.ExitOK && !kRun.BuildFailed)
	rec.F2P.Passed = countPassed(kRun, in.Spec.F2P)
	rec.P2P.Passed = countPassed(kRun, in.Spec.P2P)
	keyPass := kRun.reliable() && kRun.ExitOK && !kRun.BuildFailed && rec.F2P.Passed == rec.F2P.Total && rec.P2P.Passed == rec.P2P.Total
	rec.KeyTestsPass = ptr(keyPass)
	rec.Resolved = ptr(rec.GateOK && keyPass && !rec.ContaminationSuspect)
	return finish()
}

func dirHasKey(keys map[string]bool, dir string) bool {
	for k := range keys {
		if strings.HasPrefix(k, dir+"/") {
			return true
		}
	}
	return false
}

func scoreSetupError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var r *Refusal
	if errors.As(err, &r) {
		return r
	}
	switch {
	case errors.Is(err, errBaseMissing):
		return refuse(ReasonTaskInvalid, "base commit is not in the bundle")
	case errors.Is(err, errCheckoutLarge):
		return refuse(ReasonTaskInvalid, "checkout is over the profile size cap")
	case errors.Is(err, errLaneDirInTree):
		return refuse(ReasonTaskInvalid, "base tree already has a "+LaneDirName+" entry")
	}
	return refuse(ReasonInternal, "the checkout could not be prepared")
}

func countPassed(run testRun, ids []string) int {
	n := 0
	for _, id := range ids {
		if run.passed(id) {
			n++
		}
	}
	return n
}

// ownTests re-runs the candidate's changed test files alone, at the base with
// no source change, and reports the tests that fail there, pass with the full
// patch, and belong to a test the candidate added or changed.
func (s *scorer) ownTests(ctx context.Context, candWS *workspace, diff []byte, changedTests map[string]bool, targets []string, cRun testRun) (bool, []string) {
	if !cRun.reliable() {
		return false, nil
	}
	var tests []KeyTest
	for path := range changedTests {
		b, err := readRooted(candWS.work, path, maxKeyTestBytes)
		if err != nil {
			return false, nil
		}
		tests = append(tests, KeyTest{Path: path, Content: string(b)})
	}
	sort.Slice(tests, func(i, j int) bool { return tests[i].Path < tests[j].Path })
	tWS, err := s.newState(ctx)
	if err != nil {
		return false, nil
	}
	if s.overlay(tWS, tests) != nil || s.restoreLocks(tWS) != nil {
		return false, nil
	}
	tRun := s.runTests(ctx, tWS, targets)
	if !tRun.reliable() {
		return false, nil
	}
	names := s.ad.touchedNames(diff)
	var own []string
	for id, st := range cRun.Results {
		if st == statusPass && tRun.Results[id] != statusPass && s.ad.touched(id, names, changedTests) {
			own = append(own, id)
		}
	}
	sort.Strings(own)
	if len(own) > maxOwnTests {
		own = own[:maxOwnTests]
	}
	return len(own) > 0, own
}

// footprint compares what the candidate touched with what the real fix touched.
func footprint(candDiff []byte, cand []ChangedFile, spec *TaskSpec) *Footprint {
	if spec.FixPatch == "" && len(spec.KeyTests) == 0 {
		return nil
	}
	keyFiles, keyLines := diffStats([]byte(spec.FixPatch))
	key := map[string]bool{}
	for _, f := range keyFiles {
		key[f] = true
	}
	for _, k := range spec.KeyTests {
		key[k.Path] = true
	}
	touched := map[string]bool{}
	for _, f := range cand {
		touched[f.Path] = true
	}
	inter := 0
	for f := range touched {
		if key[f] {
			inter++
		}
	}
	union := len(touched) + len(key) - inter
	fp := &Footprint{}
	if union > 0 {
		fp.Jaccard = float64(inter) / float64(union)
	}
	_, candLines := diffStats(candDiff)
	if keyLines > 0 {
		fp.ChangedLineRatio = float64(candLines) / float64(keyLines)
	}
	return fp
}

// diffStats reads a unified diff for the files it touches and how many lines it
// changes, using each hunk's own line counts.
func diffStats(diff []byte) (files []string, changed int) {
	lines := bytes.Split(diff, []byte("\n"))
	seen := map[string]bool{}
	oldName := ""
	for i := 0; i < len(lines); i++ {
		l := string(lines[i])
		switch {
		case strings.HasPrefix(l, "--- "):
			oldName = strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(l, "--- "), "\t"), "a/")
		case strings.HasPrefix(l, "+++ "):
			name := strings.TrimSuffix(strings.TrimPrefix(l, "+++ "), "\t")
			if name == "/dev/null" {
				name = oldName
			} else {
				name = strings.TrimPrefix(name, "b/")
			}
			if u, err := unquoteGitPath(name); err == nil {
				name = u
			}
			if name != "" && !seen[name] {
				seen[name] = true
				files = append(files, name)
			}
		case strings.HasPrefix(l, "@@ "):
			oldN, newN, err := hunkCounts(l)
			if err != nil {
				return files, changed
			}
			for oldN > 0 || newN > 0 {
				i++
				if i >= len(lines) {
					return files, changed
				}
				h := string(lines[i])
				switch {
				case strings.HasPrefix(h, "\\"):
				case strings.HasPrefix(h, "+"):
					changed++
					newN--
				case strings.HasPrefix(h, "-"):
					changed++
					oldN--
				default:
					oldN--
					newN--
				}
			}
		}
	}
	return files, changed
}

// ---- validation ----

// ValidateReason is a closed code for why a task is not sound.
type ValidateReason string

const (
	VF2PEmpty          ValidateReason = "f2p_empty"
	VFixPatchMissing   ValidateReason = "fix_patch_missing"
	VFixPatchUnapplied ValidateReason = "fix_patch_not_applicable"
	VSetupFailed       ValidateReason = "setup_failed"
	VRunFailed         ValidateReason = "run_failed"
	VF2PFlaky          ValidateReason = "f2p_flaky"
	VP2PFlaky          ValidateReason = "p2p_flaky"
	VF2PPassesAtBase   ValidateReason = "f2p_passes_at_base"
	VF2PFailsAtFix     ValidateReason = "f2p_fails_at_fix"
	VP2PFailsAtBase    ValidateReason = "p2p_fails_at_base"
	VP2PFailsAtFix     ValidateReason = "p2p_fails_at_fix"
)

// ValidateFinding is one reason, with the test it is about when there is one.
type ValidateFinding struct {
	Reason ValidateReason `json:"reason"`
	Test   string         `json:"test,omitempty"`
}

// ValidateResult is what ValidateTask returns and `lane task validate` prints.
type ValidateResult struct {
	SchemaVersion int               `json:"schema_version"`
	Valid         bool              `json:"valid"`
	Findings      []ValidateFinding `json:"findings"`
	SetupFailure  string            `json:"setup_failure,omitempty"`
	Runs          int               `json:"runs"`
	Toolchain     string            `json:"toolchain"`
	ProfileDigest string            `json:"profile_digest"`
	BaseCommit    string            `json:"base_commit"`
	Targets       []string          `json:"targets"`
}

// ValidateTask confirms a task is sound: f2p is not empty, every f2p test fails
// at the base with the key tests applied and passes at the fix, every p2p test
// passes in both, and no listed test changes its result across ValidateRuns
// runs in either state. A task with no f2p tests is rejected before anything is
// started.
func ValidateTask(ctx context.Context, d ScoreDeps, p Profile, spec *TaskSpec, bundle string) (*ValidateResult, error) {
	tc, _, r := checkScoreInputs(d, p, spec)
	if r != nil {
		return nil, r
	}
	res := &ValidateResult{
		SchemaVersion: ValidateSchemaVersion, Toolchain: tc.ID, ProfileDigest: p.Digest(), BaseCommit: spec.Base,
		Findings: []ValidateFinding{}, Targets: []string{},
	}
	reject := func(code ValidateReason, test string) *ValidateResult {
		res.Findings = append(res.Findings, ValidateFinding{Reason: code, Test: test})
		return res
	}
	if len(spec.F2P) == 0 {
		return reject(VF2PEmpty, ""), nil
	}
	if spec.FixPatch == "" {
		return reject(VFixPatchMissing, ""), nil
	}
	s, cleanup, err := newScorer(ctx, d, p, spec, bundle)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	baseWS, err := s.newState(ctx)
	if err != nil {
		return nil, scoreSetupError(ctx, err)
	}
	s.readBaseLocks(baseWS)
	s.meta = s.ad.meta(baseWS.work)
	if code := s.setup(ctx, baseWS); code != "" {
		res.SetupFailure = code
		return reject(VSetupFailed, ""), ctxOr(ctx)
	}

	keyPaths := make([]string, 0, len(spec.KeyTests))
	for _, k := range spec.KeyTests {
		keyPaths = append(keyPaths, k.Path)
	}
	keySet := map[string]bool{}
	for _, k := range keyPaths {
		keySet[k] = true
	}
	targets := unionTargets(spec.Targets, s.selectTargets(keyPaths, func(rel string) bool { return keySet[rel] || dirHasKey(keySet, rel) }))
	res.Targets = targets
	if len(targets) == 0 {
		return reject(VRunFailed, ""), nil
	}

	runState := func(patch string) ([]testRun, ValidateReason) {
		ws, err := s.newState(ctx)
		if err != nil {
			return nil, VRunFailed
		}
		if patch != "" {
			if err := s.applyPatch(ctx, ws, []byte(patch)); err != nil {
				return nil, VFixPatchUnapplied
			}
		}
		if s.overlay(ws, spec.KeyTests) != nil || s.restoreLocks(ws) != nil {
			return nil, VRunFailed
		}
		runs := make([]testRun, 0, ValidateRuns)
		for i := 0; i < ValidateRuns; i++ {
			run := s.runTests(ctx, ws, targets)
			if !run.reliable() {
				return nil, VRunFailed
			}
			runs = append(runs, run)
		}
		return runs, ""
	}
	atBase, why := runState("")
	if why != "" {
		return reject(why, ""), ctxOr(ctx)
	}
	atFix, why := runState(spec.FixPatch)
	if why != "" {
		return reject(why, ""), ctxOr(ctx)
	}
	res.Runs = ValidateRuns

	stable := func(runs []testRun, id string) (string, bool) {
		first := runs[0].Results[id]
		for _, r := range runs[1:] {
			if r.Results[id] != first {
				return "", false
			}
		}
		return first, true
	}
	check := func(id string, f2p bool) {
		flaky := VP2PFlaky
		if f2p {
			flaky = VF2PFlaky
		}
		base, ok1 := stable(atBase, id)
		fix, ok2 := stable(atFix, id)
		if !ok1 || !ok2 {
			res.Findings = append(res.Findings, ValidateFinding{Reason: flaky, Test: id})
			return
		}
		if f2p {
			if base == statusPass {
				res.Findings = append(res.Findings, ValidateFinding{Reason: VF2PPassesAtBase, Test: id})
			}
			if fix != statusPass {
				res.Findings = append(res.Findings, ValidateFinding{Reason: VF2PFailsAtFix, Test: id})
			}
			return
		}
		if base != statusPass {
			res.Findings = append(res.Findings, ValidateFinding{Reason: VP2PFailsAtBase, Test: id})
		}
		if fix != statusPass {
			res.Findings = append(res.Findings, ValidateFinding{Reason: VP2PFailsAtFix, Test: id})
		}
	}
	for _, id := range spec.F2P {
		check(id, true)
	}
	for _, id := range spec.P2P {
		check(id, false)
	}
	res.Valid = len(res.Findings) == 0
	return res, ctxOr(ctx)
}

func ctxOr(ctx context.Context) error { return ctx.Err() }

// WriteScore writes score.json (owner-only, atomically) into dir, which must
// already exist.
func WriteScore(dir string, rec *ScoreRecord) error {
	buf, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return errors.New("score record does not marshal")
	}
	tmp, err := os.CreateTemp(dir, ".score-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(buf, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, ScoreFileName))
}
