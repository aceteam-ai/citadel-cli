// cmd/lane_score.go
//
// `citadel lane score` and `citadel lane task validate` judge a lane patch and
// a solved-task set (citadel-cli#2206). internal/lanerun owns everything: the
// task spec, the toolchain adapters, the gate and the record. This file reads
// the profile and the inputs and prints the result. The test command, the
// targets and the offline setting come from the profile's toolchain row inside
// lanerun, never from a flag or a file given here.
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/lanerun"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/spf13/cobra"
)

// laneScoreDeps are the seams the commands run on, so tests never resolve real
// node directories or start a toolchain.
type laneScoreDeps struct {
	registry    func() (*harnessregistry.Registry, error)
	profilesDir func() string
	// env reads a process environment variable (the default cache locations).
	env      func(string) string
	score    func(context.Context, lanerun.ScoreDeps, lanerun.Profile, lanerun.ScoreInput) (*lanerun.ScoreRecord, error)
	validate func(context.Context, lanerun.ScoreDeps, lanerun.Profile, *lanerun.TaskSpec, string) (*lanerun.ValidateResult, error)
}

func liveLaneScoreDeps() laneScoreDeps {
	return laneScoreDeps{
		registry:    harnessregistry.Default,
		profilesDir: network.GetNodeConfigDir,
		env:         os.Getenv,
		score:       lanerun.Score,
		validate:    lanerun.ValidateTask,
	}
}

type laneScoreFlags struct {
	profile, spec, bundle, profilesDir string
	goModCache, goBuildCache, uvCache  string
	asJSON                             bool
}

func (f *laneScoreFlags) bind(c *cobra.Command) {
	c.Flags().StringVar(&f.profile, "profile", "", "Lane profile name (required)")
	c.Flags().StringVar(&f.spec, "spec", "", "Task spec file (JSON) (required)")
	c.Flags().StringVar(&f.bundle, "bundle", "", "Git bundle holding the repository at the task's base commit (required)")
	c.Flags().StringVar(&f.profilesDir, "profiles-dir", "", "Directory holding lane-profiles.yaml (default: the node config directory)")
	c.Flags().StringVar(&f.goModCache, "go-mod-cache", "", "Pre-warmed Go module cache (default: $GOMODCACHE, else an empty one)")
	c.Flags().StringVar(&f.goBuildCache, "go-build-cache", "", "Go build cache (default: $GOCACHE, else an empty one)")
	c.Flags().StringVar(&f.uvCache, "uv-cache", "", "Pre-warmed uv package cache (default: $UV_CACHE_DIR, else an empty one)")
	c.Flags().BoolVar(&f.asJSON, "json", false, "Print the result as JSON")
	for _, name := range []string{"profile", "spec", "bundle"} {
		_ = c.MarkFlagRequired(name)
	}
}

// load reads the profile and the task spec and builds the scoring seams.
func (f *laneScoreFlags) load(d laneScoreDeps) (lanerun.Profile, *lanerun.TaskSpec, lanerun.ScoreDeps, string, error) {
	var zero lanerun.ScoreDeps
	reg, err := d.registry()
	if err != nil {
		return lanerun.Profile{}, nil, zero, "", err
	}
	dir := f.profilesDir
	if dir == "" {
		dir = d.profilesDir()
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return lanerun.Profile{}, nil, zero, "", err
	}
	set, err := lanerun.LoadProfiles(dir, reg)
	if err != nil {
		return lanerun.Profile{}, nil, zero, "", err
	}
	profile, err := set.Lookup(f.profile)
	if err != nil {
		return lanerun.Profile{}, nil, zero, "", err
	}
	raw, _, err := readUpTo(f.spec, lanerun.MaxTaskSpecBytes)
	if err != nil {
		return lanerun.Profile{}, nil, zero, "", fmt.Errorf("task spec is unreadable")
	}
	spec, err := lanerun.ParseTaskSpec(raw)
	if err != nil {
		return lanerun.Profile{}, nil, zero, "", err
	}
	bundle, err := filepath.Abs(f.bundle)
	if err != nil {
		return lanerun.Profile{}, nil, zero, "", err
	}
	pick := func(flag, name string) string {
		if flag != "" {
			return flag
		}
		if d.env != nil {
			return d.env(name)
		}
		return ""
	}
	return profile, spec, lanerun.ScoreDeps{
		GoModCache: pick(f.goModCache, "GOMODCACHE"), GoBuildCache: pick(f.goBuildCache, "GOCACHE"), UVCache: pick(f.uvCache, "UV_CACHE_DIR"),
	}, bundle, nil
}

// newLaneScoreCommand is `citadel lane score`.
func newLaneScoreCommand(d laneScoreDeps) *cobra.Command {
	var flags laneScoreFlags
	var patchFile, harnessLog, out string
	var live bool
	c := &cobra.Command{
		Use:   "score",
		Short: "Score a lane patch against a solved task, or run the automatic gate on live work",
		Long: `Applies a candidate patch at the task's base commit, writes the task's key
tests over the tree, runs the target tests offline and writes score.json.

The test command, the targets and the offline setting come only from the lane
profile's toolchain row. A patch that touches a protected path or a lock file,
is too large or carries a secret fails the gate (gate_ok false), is never
resolved, and no test command is started for it. The environment is built from
the lock file at the base commit.

With --live there is no answer key: the same code writes the automatic gate
(gate_ok, build_ok, tests_ok, own_test_valid) and leaves resolved unset.`,
		Example: `  citadel lane score --profile example --spec task.json --bundle repo.bundle --patch patch.diff --out ./score`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			profile, spec, sd, bundle, err := flags.load(d)
			if err != nil {
				return err
			}
			patch, _, err := readUpTo(patchFile, profile.Caps.MaxPatchBytes+1)
			if err != nil {
				return fmt.Errorf("patch file is unreadable")
			}
			in := lanerun.ScoreInput{Spec: spec, Patch: patch, Bundle: bundle, Live: live}
			if harnessLog != "" {
				log, truncated, err := readUpTo(harnessLog, profile.Caps.MaxLogBytes)
				if err != nil {
					return fmt.Errorf("harness log is unreadable")
				}
				in.HarnessLog, in.HarnessLogProvided, in.HarnessLogTruncated = log, true, truncated
			}
			outDir, err := filepath.Abs(out)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				return fmt.Errorf("output directory could not be created")
			}
			ctx, stop := signalContext(cmd)
			defer stop()
			rec, err := d.score(ctx, sd, profile, in)
			if err != nil {
				return err
			}
			if err := lanerun.WriteScore(outDir, rec); err != nil {
				return fmt.Errorf("score.json could not be written")
			}
			return writeLaneScoreSummary(cmd.OutOrStdout(), rec, flags.asJSON, filepath.Join(outDir, lanerun.ScoreFileName))
		},
	}
	flags.bind(c)
	c.Flags().StringVar(&patchFile, "patch", "", "The candidate patch (unified diff) (required)")
	c.Flags().StringVar(&harnessLog, "harness-log", "", "The harness log to scan for fetch and clone commands and forge URLs")
	c.Flags().StringVar(&out, "out", "", "Directory that receives score.json (required)")
	c.Flags().BoolVar(&live, "live", false, "Live work with no answer key: run the automatic gate and leave resolved unset")
	_ = c.MarkFlagRequired("patch")
	_ = c.MarkFlagRequired("out")
	return c
}

// newLaneTaskCommand is `citadel lane task`, the group for task-set tools.
func newLaneTaskCommand(d laneScoreDeps) *cobra.Command {
	parent := &cobra.Command{Use: "task", Short: "Check solved tasks", Args: cobra.NoArgs}
	var flags laneScoreFlags
	c := &cobra.Command{
		Use:   "validate",
		Short: "Confirm a solved task is sound",
		Long: `Runs a task's tests three times at the base commit with the key tests applied and
three times at the fix, offline, using the lane profile's toolchain row.

A task is rejected when its f2p list is empty, when an f2p test passes at the
base or fails at the fix, when a p2p test fails, or when any listed test gives a
different result across the three runs.`,
		Example: `  citadel lane task validate --profile example --spec task.json --bundle repo.bundle`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			profile, spec, sd, bundle, err := flags.load(d)
			if err != nil {
				return err
			}
			ctx, stop := signalContext(cmd)
			defer stop()
			res, err := d.validate(ctx, sd, profile, spec, bundle)
			if err != nil {
				return err
			}
			if err := writeLaneValidateSummary(cmd.OutOrStdout(), res, flags.asJSON); err != nil {
				return err
			}
			if !res.Valid {
				return fmt.Errorf("the task is not sound")
			}
			return nil
		},
	}
	flags.bind(c)
	parent.AddCommand(c)
	return parent
}

func signalContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// readUpTo reads at most max bytes of a regular file; more reports truncated.
func readUpTo(path string, max int64) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(b)) > max {
		return b[:max], true, nil
	}
	return b, false, nil
}

func writeLaneScoreSummary(w io.Writer, rec *lanerun.ScoreRecord, asJSON bool, path string) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(rec)
	}
	resolved := "unset"
	if rec.Resolved != nil {
		resolved = fmt.Sprint(*rec.Resolved)
	}
	_, err := fmt.Fprintf(w, "mode=%s gate_ok=%v resolved=%s own_test_valid=%v contamination_suspect=%v\nscore: %s\n",
		rec.Mode, rec.GateOK, resolved, rec.OwnTestValid, rec.ContaminationSuspect, path)
	return err
}

func writeLaneValidateSummary(w io.Writer, res *lanerun.ValidateResult, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	if res.Valid {
		_, err := fmt.Fprintf(w, "valid: every f2p and p2p test is stable across %d runs\n", res.Runs)
		return err
	}
	for _, f := range res.Findings {
		if _, err := fmt.Fprintf(w, "rejected: %s %s\n", f.Reason, f.Test); err != nil {
			return err
		}
	}
	return nil
}
