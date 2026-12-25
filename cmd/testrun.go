package cmd

// `citadel testrun` (citadel-cli#1785, first slice): run an agent session's
// verification command under a local CPU cap and write a receipt. Remote
// placement on an idle node is not built yet; this is the issue's local
// fallback, and every receipt says it ran locally and why.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/testrun"
	"github.com/spf13/cobra"
)

// testrunTimeoutExitCode mirrors coreutils timeout(1), so a caller can tell a
// timed-out run from a command that failed on its own.
const testrunTimeoutExitCode = 124

type testrunOptions struct {
	Dir      string
	Timeout  time.Duration
	Slots    int
	Nice     int
	SlotWait time.Duration
	Receipt  string
}

type testrunDeps struct {
	slotDir  func() string
	hostname func() (string, error)
	run      func(context.Context, testrun.Spec, testrun.Cap, string, io.Writer, io.Writer) (testrun.Receipt, error)
	stdout   io.Writer
	stderr   io.Writer
}

func defaultTestrunDeps() testrunDeps {
	return testrunDeps{
		// Per OS user: runs by the same user's sessions share the limit.
		slotDir:  func() string { return filepath.Join(platform.ConfigDir(), "testrun-slots") },
		hostname: os.Hostname,
		run:      testrun.RunLocal,
		stdout:   os.Stdout,
		stderr:   os.Stderr,
	}
}

var testrunOpts testrunOptions

var testrunCmd = &cobra.Command{
	Use:   "testrun [flags] -- <command> [args...]",
	Short: "Run a test command under a local CPU cap and write a receipt",
	Long: `Runs a verification command (a test suite, a mutation loop) with a lowered
scheduling priority and a concurrency limit shared by every testrun of the
same OS user on this machine, so one heavy run does not slow every other
session on the node.

The command's own exit code is returned. A run that hits --timeout exits 124.
With --receipt, a JSON receipt (placement, node, exit code, wall time, cap)
is written to that file. The receipt records a digest of the command, never
the command line or its output.

Running on another node is not available yet; every run is local.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		code, err := runTestrun(ctx, testrunOpts, args, defaultTestrunDeps())
		if err != nil {
			return err
		}
		if code != 0 {
			os.Exit(code)
		}
		return nil
	},
}

func init() {
	f := testrunCmd.Flags()
	f.StringVarP(&testrunOpts.Dir, "dir", "C", "", "working directory for the command")
	f.DurationVar(&testrunOpts.Timeout, "timeout", 30*time.Minute, "kill the command after this long")
	f.IntVar(&testrunOpts.Slots, "slots", 1, "how many testruns may execute at once")
	f.IntVar(&testrunOpts.Nice, "nice", 10, "scheduling niceness for the command, 0 to 19")
	f.DurationVar(&testrunOpts.SlotWait, "slot-wait", 10*time.Minute, "how long to wait for a free slot")
	f.StringVar(&testrunOpts.Receipt, "receipt", "", "write the JSON receipt to this file")
	testrunCmd.Flags().SetInterspersed(false)
	rootCmd.AddCommand(testrunCmd)
}

// isTestrunCommand: testrun is local and offline, so it skips CA trust, the
// update check and node startup like the other local leaves.
func isTestrunCommand(cmd *cobra.Command) bool {
	return cmd == testrunCmd
}

// runTestrun returns the exit code the CLI should end with. An error means the
// command did not run at all.
func runTestrun(ctx context.Context, opts testrunOptions, argv []string, d testrunDeps) (int, error) {
	node, err := d.hostname()
	if err != nil || node == "" {
		node = "unknown"
	}
	spec := testrun.Spec{Argv: argv, Dir: opts.Dir, Timeout: opts.Timeout}
	c := testrun.Cap{SlotDir: d.slotDir(), Slots: opts.Slots, Nice: opts.Nice, SlotWait: opts.SlotWait}
	r, err := d.run(ctx, spec, c, node, d.stdout, d.stderr)
	if err != nil {
		if errors.Is(err, testrun.ErrNoSlot) {
			return 0, fmt.Errorf("%w within %s; raise --slot-wait or --slots", err, opts.SlotWait)
		}
		return 0, err
	}
	if opts.Receipt != "" {
		if err := writeTestrunReceipt(opts.Receipt, r); err != nil {
			return 0, err
		}
	}
	fmt.Fprintf(d.stderr, "testrun: placement=%s (%s) node=%s exit=%d wall=%s\n",
		r.Placement, r.FallbackReason, r.Node, r.ExitCode, time.Duration(r.WallMS)*time.Millisecond)
	switch {
	case r.TimedOut:
		return testrunTimeoutExitCode, nil
	case r.ExitCode < 0:
		return 1, nil
	default:
		return r.ExitCode, nil
	}
}

func writeTestrunReceipt(path string, r testrun.Receipt) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("write receipt: %w", err)
	}
	return nil
}
