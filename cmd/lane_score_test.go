//go:build linux || darwin

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/lanerun"
)

const laneScoreSpec = `{"version":1,"base":"0123456789abcdef0123456789abcdef01234567","issue_text":"x","targets":["."],
"key_tests":[{"path":"a_test.go","content":"package a\n"}],"f2p":[".::TestA"],"p2p":[]}`

type laneScoreHarness struct {
	dir, spec, patch, bundle string
	deps                     laneScoreDeps
	gotDeps                  lanerun.ScoreDeps
	gotIn                    lanerun.ScoreInput
	scored, validated        int
	valid                    bool
	rec                      lanerun.ScoreRecord
}

func newLaneScoreHarness(t *testing.T) *laneScoreHarness {
	t.Helper()
	dir, _, bundle := laneRunFixture(t)
	h := &laneScoreHarness{dir: dir, bundle: bundle, valid: true}
	h.spec = filepath.Join(dir, "spec.json")
	h.patch = filepath.Join(dir, "patch.diff")
	for p, body := range map[string]string{h.spec: laneScoreSpec, h.patch: "diff --git a/x b/x\n"} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg := laneRunSupportedRegistry(t)
	h.deps = laneScoreDeps{
		registry:    func() (*harnessregistry.Registry, error) { return reg, nil },
		profilesDir: func() string { return dir },
		env: func(k string) string {
			return map[string]string{"GOMODCACHE": "/env/mod", "UV_CACHE_DIR": "/env/uv"}[k]
		},
		score: func(_ context.Context, sd lanerun.ScoreDeps, _ lanerun.Profile, in lanerun.ScoreInput) (*lanerun.ScoreRecord, error) {
			h.scored++
			h.gotDeps, h.gotIn = sd, in
			r := h.rec
			r.Mode = "key"
			if in.Live {
				r.Mode = "live"
			}
			return &r, nil
		},
		validate: func(_ context.Context, sd lanerun.ScoreDeps, _ lanerun.Profile, _ *lanerun.TaskSpec, _ string) (*lanerun.ValidateResult, error) {
			h.validated++
			h.gotDeps = sd
			res := &lanerun.ValidateResult{Valid: h.valid, Runs: 3, Findings: []lanerun.ValidateFinding{}}
			if !h.valid {
				res.Findings = []lanerun.ValidateFinding{{Reason: lanerun.VF2PEmpty}}
			}
			return res, nil
		},
	}
	return h
}

func runLaneCmd(c interface {
	SetOut(w io.Writer)
	SetErr(w io.Writer)
	SetArgs([]string)
	ExecuteContext(context.Context) error
}, args ...string) (string, error) {
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.ExecuteContext(context.Background())
	return out.String(), err
}

func TestLaneScoreWritesScoreJSONAndPassesTheInputsThrough(t *testing.T) {
	h := newLaneScoreHarness(t)
	logPath := filepath.Join(h.dir, "harness.log")
	if err := os.WriteFile(logPath, []byte("git clone x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved := true
	h.rec = lanerun.ScoreRecord{GateOK: true, Resolved: &resolved}
	outDir := filepath.Join(h.dir, "score")
	out, err := runLaneCmd(newLaneScoreCommand(h.deps), "--profile", "lane-a", "--spec", h.spec, "--bundle", h.bundle,
		"--patch", h.patch, "--out", outDir, "--profiles-dir", h.dir, "--harness-log", logPath, "--uv-cache", "/flag/uv")
	if err != nil || !strings.Contains(out, "gate_ok=true resolved=true") {
		t.Fatalf("out %q err %v", out, err)
	}
	if string(h.gotIn.Patch) != "diff --git a/x b/x\n" || h.gotIn.Live || !h.gotIn.HarnessLogProvided || string(h.gotIn.HarnessLog) != "git clone x\n" {
		t.Fatalf("input: %+v", h.gotIn)
	}
	if h.gotDeps.GoModCache != "/env/mod" || h.gotDeps.UVCache != "/flag/uv" {
		t.Fatalf("caches: %+v", h.gotDeps)
	}
	st, err := os.Stat(filepath.Join(outDir, lanerun.ScoreFileName))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("score.json: %v %v", st, err)
	}
	var rec lanerun.ScoreRecord
	raw, _ := os.ReadFile(filepath.Join(outDir, lanerun.ScoreFileName))
	if json.Unmarshal(raw, &rec) != nil || !rec.GateOK {
		t.Fatalf("score.json content: %s", raw)
	}
}

func TestLaneScoreLiveModePrintsResolvedUnset(t *testing.T) {
	h := newLaneScoreHarness(t)
	h.rec = lanerun.ScoreRecord{GateOK: true}
	out, err := runLaneCmd(newLaneScoreCommand(h.deps), "--profile", "lane-a", "--spec", h.spec, "--bundle", h.bundle,
		"--patch", h.patch, "--out", filepath.Join(h.dir, "s"), "--profiles-dir", h.dir, "--live")
	if err != nil || !h.gotIn.Live || !strings.Contains(out, "mode=live") || !strings.Contains(out, "resolved=unset") {
		t.Fatalf("out %q err %v live %v", out, err, h.gotIn.Live)
	}
}

// A spec that names a command or toolchain is refused before anything is scored.
func TestLaneScoreRefusesACommandInTheSpecAndAnUnknownProfile(t *testing.T) {
	h := newLaneScoreHarness(t)
	bad := filepath.Join(h.dir, "bad.json")
	if err := os.WriteFile(bad, []byte(strings.Replace(laneScoreSpec, `"version":1,`, `"version":1,"test_command":"make test",`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	args := func(spec, profile string) []string {
		return []string{"--profile", profile, "--spec", spec, "--bundle", h.bundle, "--patch", h.patch, "--out", filepath.Join(h.dir, "o"), "--profiles-dir", h.dir}
	}
	if _, err := runLaneCmd(newLaneScoreCommand(h.deps), args(bad, "lane-a")...); err == nil || !strings.Contains(err.Error(), string(lanerun.ReasonTaskInvalid)) {
		t.Fatalf("got %v", err)
	}
	if _, err := runLaneCmd(newLaneScoreCommand(h.deps), args(h.spec, "nope")...); err == nil || !strings.Contains(err.Error(), string(lanerun.ReasonProfileUnknown)) {
		t.Fatalf("got %v", err)
	}
	if h.scored != 0 {
		t.Fatal("scoring started for refused input")
	}
	if _, err := runLaneCmd(newLaneScoreCommand(h.deps), "--profile", "lane-a"); err == nil {
		t.Fatal("missing flags accepted")
	}
}

func TestLaneTaskValidateFailsForAnUnsoundTask(t *testing.T) {
	h := newLaneScoreHarness(t)
	args := []string{"validate", "--profile", "lane-a", "--spec", h.spec, "--bundle", h.bundle, "--profiles-dir", h.dir}
	out, err := runLaneCmd(newLaneTaskCommand(h.deps), args...)
	if err != nil || !strings.Contains(out, "valid") {
		t.Fatalf("out %q err %v", out, err)
	}
	h.valid = false
	out, err = runLaneCmd(newLaneTaskCommand(h.deps), args...)
	if err == nil || !strings.Contains(out, "rejected: f2p_empty") {
		t.Fatalf("an unsound task exited cleanly: %q %v", out, err)
	}
	out, err = runLaneCmd(newLaneTaskCommand(h.deps), append(args, "--json")...)
	var res lanerun.ValidateResult
	if err == nil || json.Unmarshal([]byte(strings.SplitN(out, "Error:", 2)[0]), &res) != nil || res.Valid {
		t.Fatalf("json out %q err %v", out, err)
	}
}

func TestLaneCommandRegistersScoreAndTaskValidate(t *testing.T) {
	root := newLaneBindCommand()
	for _, path := range [][]string{{"score"}, {"task", "validate"}, {"run"}, {"bind"}} {
		if c, _, err := root.Find(path); err != nil || c == root {
			t.Fatalf("lane %v is not registered: %v", path, err)
		}
	}
}
