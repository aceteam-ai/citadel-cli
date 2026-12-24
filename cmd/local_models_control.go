package cmd

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/spf13/cobra"
)

// localModelsControlCommands are the GPU sharing hooks of the per-user model
// host: unload frees GPU memory now, hold also refuses loads until release.
// They reach the host only with its control key, which agent apps never
// get, so only this OS user's own tools can unload or hold the model.
var localModelsControlCommands = []struct {
	action, short string
}{
	{localmodels.HostControlStatus, "Show the local model host's state"},
	{localmodels.HostControlUnload, "Unload the running local model now, freeing GPU memory"},
	{localmodels.HostControlHold, "Unload the local model and refuse loads until `release`"},
	{localmodels.HostControlRelease, "Allow the local model to load again after `hold`"},
}

func runLocalModelsControl(ctx context.Context, stateDir, action string, out io.Writer) error {
	status, err := localmodels.ControlHost(ctx, stateDir, action)
	if err != nil {
		return err
	}
	line := fmt.Sprintf("Model %s: %s", status.Model, status.State)
	if status.Held {
		line += " (held: loads refused until `citadel local models release`)"
	} else if status.Reason != "" {
		line += " (" + status.Reason + ")"
	}
	_, err = fmt.Fprintln(out, line)
	return err
}

func init() {
	for _, c := range localModelsControlCommands {
		action := c.action
		localModelsCmd.AddCommand(&cobra.Command{
			Use:   action,
			Short: c.short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return runLocalModelsControl(cmd.Context(),
					filepath.Join(localStateDir(), "models"), action, cmd.OutOrStdout())
			},
		})
	}
}
