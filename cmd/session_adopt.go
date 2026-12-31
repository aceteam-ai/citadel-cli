package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/sessionadopt"
	"github.com/spf13/cobra"
)

// sessionAdoptDeps are the observations `sessions adopt` reads. Every one is
// read-only: the plan writes no declaration and touches no pane.
type sessionAdoptDeps struct {
	collect      func(context.Context, string) (laneinventory.Report, error)
	declarations func(string) (declaredsession.Snapshot, error)
	exec         func() laneop.Exec
}

func nativeSessionAdoptDeps() sessionAdoptDeps {
	return sessionAdoptDeps{
		collect:      collectNativeSessionPlacement,
		declarations: declaredsession.LoadConfig,
		exec:         func() laneop.Exec { return nativeLaneExec() },
	}
}

// paneCapture reads one pane's visible screen as plain text. The target is a
// validated pane id, never a name the shell could expand.
func paneCapture(run laneop.Exec) func(context.Context, string) (string, error) {
	return func(ctx context.Context, target string) (string, error) {
		if run == nil || !sessionadopt.ValidTarget(target) {
			return "", laneop.ErrTmuxUnavailable
		}
		raw, err := run(ctx, nil, "capture-pane", "-p", "-J", "-t", target)
		if err != nil || !utf8.Valid(raw) {
			return "", laneop.ErrTmuxUnavailable
		}
		return string(raw), nil
	}
}

func newSessionAdoptCommand(selected *string, deps sessionAdoptDeps) *cobra.Command {
	var target, name string
	command := &cobra.Command{
		Use:   "adopt",
		Short: "Plan moving live tmux harness panes into declared sessions (dry run only)",
		Long: "Print, without changing anything, which tmux harness panes could be moved into a declared session " +
			"and why the others cannot: a busy harness, an open prompt, unsent input, no single resume reference, " +
			"or a name that is missing or already declared. The cutover itself is not available yet; it needs " +
			"the declared-session resume form.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if target != "" && !sessionadopt.ValidTarget(target) {
				return errors.New("--pane takes a tmux pane id such as %3")
			}
			if name != "" && target == "" {
				return errors.New("--name needs --pane: one name cannot cover several panes")
			}
			dir, err := selectedDeclaredNodeDir(cmd, *selected)
			if err != nil {
				return err
			}
			report, err := deps.collect(cmd.Context(), dir)
			if err != nil {
				return laneinventory.ErrUnavailable
			}
			snapshot, declErr := deps.declarations(dir)
			plan := sessionadopt.Build(cmd.Context(), sessionadopt.Inputs{
				Report: report, Declarations: snapshot, DeclarationsErr: declErr,
				Capture: paneCapture(deps.exec()), Target: target, Name: name,
			})
			return json.NewEncoder(cmd.OutOrStdout()).Encode(plan)
		},
	}
	command.Flags().StringVar(&target, "pane", "", "Plan only this tmux pane id (for example %3)")
	command.Flags().StringVar(&name, "name", "", "Declared session name for --pane (the session's AceTeam name)")
	return command
}
