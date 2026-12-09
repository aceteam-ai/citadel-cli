package cmd

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/laneenroll"
	"github.com/spf13/cobra"
)

// The production issuer remains nil until the versioned server contract
// exists. This command is present for local validation but cannot issue or
// persist a credential from an unversioned endpoint.
type laneEnrollmentDeps struct {
	issuer laneenroll.Issuer
	nodeID func(context.Context) string
	store  func(string) laneenroll.Store
	load   func(string) (declaredsession.Snapshot, error)
}

func newLanesCommand(deps laneEnrollmentDeps) *cobra.Command {
	var nodeDir string
	parent := &cobra.Command{
		Use:              "lanes",
		Short:            "Manage enrolled agent lanes",
		Args:             cobra.NoArgs,
		PersistentPreRun: declaredLocalOnly,
		SilenceUsage:     true,
	}
	parent.PersistentFlags().StringVar(&nodeDir, "node-config-dir", "", "Existing node configuration directory")
	parent.AddCommand(&cobra.Command{
		Use:   "enroll <session>",
		Short: "Enroll a declared lane credential after host approval",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if declaredsession.ValidateName(args[0]) != nil {
				return declaredsession.ErrConfig
			}
			selected, err := selectedDeclaredNodeDir(cmd, nodeDir)
			if err != nil {
				return err
			}
			load := deps.load
			if load == nil {
				load = declaredsession.LoadConfig
			}
			snapshot, err := load(selected)
			if err != nil {
				return err
			}
			d, ok := snapshot.Lookup(args[0])
			if !ok || !d.Enabled {
				return declaredsession.ErrConfig
			}
			if deps.issuer == nil {
				return laneenroll.ErrContractUnavailable
			}
			if deps.nodeID == nil || deps.store == nil {
				return errors.New("lane enrollment dependencies unavailable")
			}
			service := laneenroll.Service{Snapshot: snapshot, NodeID: deps.nodeID(cmd.Context()), Issuer: deps.issuer, Store: deps.store(selected)}
			receipt, err := service.Enroll(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(receipt)
		},
	})
	return parent
}

func init() {
	rootCmd.AddCommand(newLanesCommand(laneEnrollmentDeps{}))
}
