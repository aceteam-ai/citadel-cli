package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/aceteam-ai/citadel-cli/internal/heavyslot"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/spf13/cobra"
)

// runClass selects a run class for `citadel run --class <class> -- <command>`
// (citadel-cli#2181). Empty keeps `citadel run` a service command.
var runClass string

func init() {
	runCmd.Flags().StringVar(&runClass, "class", "",
		"Run a command (after --) in a resource class instead of starting a service. "+
			"\"heavy\" waits for the host's heavy slot ("+heavyslot.CountEnv+", default 1) so heavy runs never stack.")
}

// runCmdArgs keeps `citadel run` at most one service name, except for a class
// run, whose command follows --.
func runCmdArgs(cmd *cobra.Command, args []string) error {
	if runClass != "" {
		return nil
	}
	return cobra.MaximumNArgs(1)(cmd, args)
}

// runCmdDispatchClass handles `citadel run --class`. It returns false when no
// class was given. Otherwise it exits with the command's own exit code.
func runCmdDispatchClass(cmd *cobra.Command, args []string) bool {
	if runClass == "" {
		return false
	}
	if err := checkHeavyRunInvocation(runClass, cmd.ArgsLenAtDash(), args, exclusiveRun, restartServices); err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(2)
	}
	os.Exit(runHeavyCommand(network.HeavySlotsDir(), os.Getenv, args, os.Stdin, os.Stdout, os.Stderr))
	return true
}

// checkHeavyRunInvocation decides whether a class run is well formed. The
// command must follow --, so none of its flags can be read as citadel's.
func checkHeavyRunInvocation(class string, argsAtDash int, args []string, exclusive, restart bool) error {
	if class != heavyslot.ClassHeavy {
		return fmt.Errorf("unknown run class %q (supported: %s)", class, heavyslot.ClassHeavy)
	}
	if exclusive || restart {
		return errors.New("--class cannot be combined with --exclusive or --restart")
	}
	if argsAtDash != 0 || len(args) == 0 {
		return errors.New("put the command after --: citadel run --class heavy -- <command> [args...]")
	}
	return nil
}

// runHeavyCommand waits for a heavy slot, runs argv holding it and returns
// its exit code. Status lines go to stderr so the command's stdout is
// unchanged. A run that never started returns 125, or 130 when interrupted
// while queued, like a shell.
func runHeavyCommand(dir string, getenv func(string) string, argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	count, err := heavyslot.ResolveCount(getenv)
	if err != nil {
		fmt.Fprintf(stderr, "citadel: %v\n", err)
		return 125
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	// While queued, a signal cancels the wait. Once the command runs,
	// Execute forwards signals to it instead.
	forward := make(chan os.Signal, 4)
	running := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigs:
				select {
				case <-running:
					select {
					case forward <- sig:
					default:
					}
				default:
					cancel()
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	code, run, err := heavyslot.Execute(ctx, heavyslot.ExecOptions{
		Slots:   heavyslot.Slots{Dir: dir, Count: count},
		Journal: heavyslot.Journal{Dir: dir},
		Argv:    argv,
		Stdin:   stdin,
		Stdout:  stdout,
		Stderr:  stderr,
		Signals: forward,
		OnWait: func() {
			fmt.Fprintf(stderr, "citadel: heavy slot busy (%d of %d in use); queued\n", count, count)
		},
		OnStart: func() { close(running) },
		Logf: func(format string, args ...any) {
			fmt.Fprintf(stderr, "citadel: "+format+"\n", args...)
		},
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(stderr, "citadel: interrupted while queued for the heavy slot")
			return 130
		}
		fmt.Fprintf(stderr, "citadel: %v\n", err)
		return 125
	}
	peak := "unknown"
	if run.PeakMemoryMB != nil {
		peak = fmt.Sprintf("%d MB", *run.PeakMemoryMB)
	}
	fmt.Fprintf(stderr, "citadel: heavy run exit=%d waited=%dms peak_memory=%s\n", code, run.WaitMS, peak)
	return code
}

// heavyRunActivity is the heartbeat provider for NodeStatus.HeavyRuns. It
// reads the bounded journal on each heartbeat and never takes a slot.
func heavyRunActivity() *status.HeavyRunActivity {
	return heavyRunActivityAt(network.HeavySlotsDir(), os.Getenv)
}

func heavyRunActivityAt(dir string, getenv func(string) string) *status.HeavyRunActivity {
	out := &status.HeavyRunActivity{Slots: heavyslot.DefaultCount}
	count, err := heavyslot.ResolveCount(getenv)
	if err != nil {
		out.Reason = "heavy slot count is misconfigured"
	} else {
		out.Slots = count
	}
	runs, err := heavyslot.Journal{Dir: dir}.Read()
	if err != nil {
		out.Reason = "heavy run journal is unreadable"
		return out
	}
	out.Recent = runs
	return out
}
