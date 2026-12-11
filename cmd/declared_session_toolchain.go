package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/toolchain"
	"github.com/spf13/cobra"
)

// Declared-session toolchain verbs (#1701). check observes the session's own
// runtime and reports satisfied or a diff; ensure materializes a host-mode
// session's toolchain from its pinned flake as this user. Neither one launches a
// session, and neither one asks anyone else to run anything.
const (
	toolchainCheckWait  = 90 * time.Second
	toolchainEnsureWait = 10 * time.Minute
)

func declaredToolchainDeclaration(store *declaredsession.Store, name string) (declaredsession.Declaration, error) {
	snapshot, err := store.LoadConfig()
	if err != nil {
		return declaredsession.Declaration{}, err
	}
	declaration, found := snapshot.Lookup(name)
	if !found {
		return declaredsession.Declaration{}, declaredsession.ErrConfig
	}
	if declaration.Toolchain == nil {
		return declaredsession.Declaration{}, errors.New("this session declares no toolchain manifest")
	}
	return declaration, nil
}

func newDeclaredToolchainCommand(nodeDir *string) *cobra.Command {
	var mode string
	var profile string
	// No PersistentPreRun here: the parent "sessions" command already installs
	// declaredLocalOnly, and a second hook on this subtree would shadow the
	// audited exception list without adding anything (network_logf_test.go).
	command := &cobra.Command{
		Use:          "toolchain",
		Short:        "Check or materialize a declared session's toolchain",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
	}
	check := &cobra.Command{
		Use:   "check <name>",
		Short: "Report whether the session's runtime satisfies its toolchain manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, names []string) error {
			if declaredsession.ValidateName(names[0]) != nil {
				return declaredsession.ErrConfig
			}
			selected, err := selectedDeclaredNodeDir(cmd, *nodeDir)
			if err != nil {
				return err
			}
			store, err := declaredsession.OpenStore(selected)
			if err != nil {
				return err
			}
			declaration, err := declaredToolchainDeclaration(store, names[0])
			if err != nil {
				return errors.Join(err, store.Close())
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), toolchainCheckWait)
			defer cancel()
			report, checkErr := declaredsession.CheckToolchain(ctx, declaration)
			writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(report)
			// An unsatisfied manifest is a non-zero result: the report already
			// carries the diff, so the operator sees exactly what is missing.
			return errors.Join(checkErr, writeErr, store.Close())
		},
	}
	ensure := &cobra.Command{
		Use:   "ensure <name>",
		Short: "Build a host-mode session's toolchain from its pinned flake as this user",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, names []string) error {
			if declaredsession.ValidateName(names[0]) != nil {
				return declaredsession.ErrConfig
			}
			if mode != string(toolchain.ModeBuild) && mode != string(toolchain.ModeInstall) {
				return fmt.Errorf("ensure mode must be %q or %q", toolchain.ModeBuild, toolchain.ModeInstall)
			}
			selected, err := selectedDeclaredNodeDir(cmd, *nodeDir)
			if err != nil {
				return err
			}
			store, err := declaredsession.OpenStore(selected)
			if err != nil {
				return err
			}
			declaration, err := declaredToolchainDeclaration(store, names[0])
			if err != nil {
				return errors.Join(err, store.Close())
			}
			if declaration.IsContainer() {
				return errors.Join(errors.New("ensure materializes a host-mode session's toolchain; this session runs in a container"), store.Close())
			}
			if declaration.Toolchain.Flake == nil {
				return errors.Join(toolchain.ErrUnpinnedFlake, store.Close())
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), toolchainEnsureWait)
			defer cancel()
			result, ensureErr := toolchain.Ensure(ctx, toolchain.EnsureRequest{
				Mode:       toolchain.Mode(mode),
				Flake:      *declaration.Toolchain.Flake,
				ProfileDir: profile,
			}, nil, nil)
			// The outcome is logged; the build output itself is not, so no node
			// path or environment value reaches the log.
			outcome := "succeeded"
			if ensureErr != nil {
				outcome = "failed: " + ensureErr.Error()
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "toolchain ensure %s for %s %s\n", mode, names[0], outcome)
			writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			return errors.Join(ensureErr, writeErr, store.Close())
		},
	}
	ensure.Flags().StringVar(&mode, "mode", string(toolchain.ModeBuild), "build only the pinned attribute, or install it into the user's own profile")
	ensure.Flags().StringVar(&profile, "profile", "", "Profile directory for --mode install (must be owned by this user)")
	command.AddCommand(check, ensure)
	return command
}

// declaredToolchainPreflight runs the manifest check before a container session
// is woken, so a session is never launched into a runtime that cannot serve it.
func declaredToolchainPreflight(ctx context.Context, declaration declaredsession.Declaration) error {
	if declaration.Toolchain == nil {
		return nil
	}
	report, err := declaredsession.CheckToolchain(ctx, declaration)
	if err == nil {
		return nil
	}
	if len(report.Diff()) > 0 {
		return errors.Join(err, errors.New(report.Refusal()))
	}
	return err
}
