// cmd/lane_run.go
//
// `citadel lane run` runs one task through one harness in a per-repo
// quarantined lane (citadel-cli#2205). internal/lanerun owns everything: the
// profile, the registry rendering, the contained process, the output gate and
// the outbox. This file only wires the node's own directories and the seams
// that later slices fill (the sealed key store and forwarder, #2207, and the
// egress lock check, #2208). Until then the production gateway reports the
// lane credential as unavailable, so a run that gets past every refusal ends as
// a recorded credential outcome rather than starting without one.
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
	"github.com/aceteam-ai/citadel-cli/internal/laneenroll"
	"github.com/aceteam-ai/citadel-cli/internal/lanegateway"
	"github.com/aceteam-ai/citadel-cli/internal/lanerun"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/spf13/cobra"
)

// laneRunDeps are the seams newLaneRunCommand runs on, so tests never resolve
// real node directories, start a harness or open a gateway.
type laneRunDeps struct {
	registry    func() (*harnessregistry.Registry, error)
	profilesDir func() string
	outboxRoot  func() string
	gateway     lanerun.Gateway
	egress      lanerun.EgressLock
	identity    lanerun.IdentityCheck
	// forwarder builds the real gateway and its identity check for an upstream
	// origin. Nil means --gateway-url is not available.
	forwarder func(upstream string) (lanerun.Gateway, lanerun.IdentityCheck)
	run       func(context.Context, lanerun.Deps, lanerun.Profile, lanerun.Task) (*lanerun.Result, error)
}

func liveLaneRunDeps() laneRunDeps {
	return laneRunDeps{
		registry:    harnessregistry.Default,
		profilesDir: network.GetNodeConfigDir,
		outboxRoot:  func() string { return filepath.Join(network.GetNodeConfigDir(), "lane-outbox") },
		gateway:     lanerun.UnwiredGateway{},
		forwarder:   liveLaneForwarder,
		run:         lanerun.Run,
	}
}

// liveLaneForwarder wires the sealed lane key store under the node config
// directory and the identity rule. The harness runs as this process's own user
// until the launcher can start it under another uid, so that is the uid the rule
// is told: the same value the egress check receives. The check therefore refuses
// every run on a real host today, which is the safe direction.
func liveLaneForwarder(upstream string) (lanerun.Gateway, lanerun.IdentityCheck) {
	keys := lanegateway.SealedKeys{Store: laneenroll.FileStore{NodeDir: network.GetNodeConfigDir()}}
	cfg := func() lanegateway.IdentityConfig {
		return lanegateway.IdentityConfig{HarnessUID: os.Geteuid(), Paths: keys.Paths()}
	}
	gw := lanerun.ForwarderGateway{Keys: keys, Upstream: upstream, Identity: func() error { return lanegateway.Check(cfg()) }}
	return gw, func(context.Context, lanerun.Profile) error { return lanegateway.Check(cfg()) }
}

func newLaneRunCommand(d laneRunDeps) *cobra.Command {
	var profileName, taskFile, bundle, base, currentHead, profilesDir, outbox, gatewayURL string
	var asJSON bool
	c := &cobra.Command{
		Use:   "run",
		Short: "Run one task through one harness in a quarantined lane",
		Long: `Runs exactly one task with the harness named by a lane profile.

The profile (lane-profiles.yaml in the node config directory, owner-only) names
the harness, the pinned model, a sealed-store credential reference, protected
paths, hard caps and the per-repo toolchain. The harness is refused unless the
registry says it can be pointed at the gateway. The run starts from a git bundle
at the base commit (history up to the base only, no remote), in a per-run
directory that is removed on every exit path, and ends with an outbox holding
patch.diff, patch.sha256, REPORT.md and run.json. Output that touches a
protected path, exceeds a cap or carries a secret or a private detail is
recorded as gate_refused and marked unpublishable.`,
		Example: `  citadel lane run --profile example --task-file issue.txt --bundle repo.bundle --base <commit>`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			reg, err := d.registry()
			if err != nil {
				return err
			}
			dir := profilesDir
			if dir == "" {
				dir = d.profilesDir()
			}
			if dir, err = filepath.Abs(dir); err != nil {
				return err
			}
			set, err := lanerun.LoadProfiles(dir, reg)
			if err != nil {
				return err
			}
			profile, err := set.Lookup(profileName)
			if err != nil {
				return err
			}
			text, err := readBoundedFile(taskFile, 64<<10)
			if err != nil {
				return fmt.Errorf("task file is unreadable or too large")
			}
			root := outbox
			if root == "" {
				root = d.outboxRoot()
			}
			// Paths given relative to the caller's directory are made absolute here;
			// the runner itself accepts only absolute ones.
			if root, err = filepath.Abs(root); err != nil {
				return err
			}
			if bundle, err = filepath.Abs(bundle); err != nil {
				return err
			}
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			gw, identity := d.gateway, d.identity
			if gatewayURL != "" {
				if d.forwarder == nil {
					return fmt.Errorf("--gateway-url is not available")
				}
				gw, identity = d.forwarder(gatewayURL)
			}
			res, err := d.run(ctx, lanerun.Deps{
				Registry: reg, Gateway: gw, Egress: d.egress, Identity: identity, OutboxRoot: root,
				ReportSweep: func(rep lanerun.SweepReport) {
					// Diagnostics for the operator; the JSON record on stdout stays clean.
					if line := rep.String(); line != "" {
						_, _ = fmt.Fprintln(cmd.ErrOrStderr(), line)
					}
				},
			}, profile, lanerun.Task{Text: text, Bundle: bundle, Base: base, CurrentHead: currentHead})
			if res != nil {
				if werr := writeLaneRunSummary(cmd.OutOrStdout(), res, asJSON); werr != nil {
					return werr
				}
			}
			if err != nil {
				return err
			}
			// The record's own flag, not the outcome alone: it also reflects a failed
			// cleanup of the run directory.
			if !res.Record.Publishable {
				return fmt.Errorf("lane run ended %s (%s); the outbox is kept for audit and is not publishable",
					res.Record.Outcome, res.Record.OutcomeClass)
			}
			return nil
		},
	}
	c.Flags().StringVar(&profileName, "profile", "", "Lane profile name (required)")
	c.Flags().StringVar(&taskFile, "task-file", "", "File holding the task text as filed (required)")
	c.Flags().StringVar(&bundle, "bundle", "", "Absolute path of a git bundle holding the repository (required)")
	c.Flags().StringVar(&base, "base", "", "Full commit id the run starts from (required)")
	c.Flags().StringVar(&currentHead, "current-head", "", "The repository's current head; a different base is a stale base")
	c.Flags().StringVar(&profilesDir, "profiles-dir", "", "Directory holding lane-profiles.yaml (default: the node config directory)")
	c.Flags().StringVar(&outbox, "outbox", "", "Directory that receives one outbox directory per run (default: lane-outbox in the node config directory)")
	c.Flags().StringVar(&gatewayURL, "gateway-url", "", "Gateway origin (https, or http on loopback) the sealed lane key is sent to through a per-run loopback forwarder; without it no credential is available")
	c.Flags().BoolVar(&asJSON, "json", false, "Print the run record as JSON")
	for _, f := range []string{"profile", "task-file", "bundle", "base"} {
		_ = c.MarkFlagRequired(f)
	}
	return c
}

func readBoundedFile(path string, max int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return "", fmt.Errorf("too large")
	}
	return string(b), nil
}

// writeLaneRunSummary prints the run id, outcome and outbox path, or the run
// record. Nothing here carries a host detail: the record holds closed codes.
func writeLaneRunSummary(w io.Writer, res *lanerun.Result, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(res.Record)
	}
	_, err := fmt.Fprintf(w, "run %s: %s (%s), publishable=%v\noutbox: %s\n",
		res.RunID, res.Record.Outcome, res.Record.OutcomeClass, res.Record.Publishable, res.OutboxDir)
	return err
}
