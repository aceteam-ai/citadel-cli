package cmd

import (
	"net"

	"github.com/aceteam-ai/citadel-cli/internal/workspaceproxy"
	"github.com/spf13/cobra"
)

// This helper is run only inside a networkless workspace. The node's guard
// owns all destination checks and outbound dials; the helper copies bytes.
func newWorkspaceProxyShimCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "workspace-proxy-shim <socket> <canary-url>",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			listener, err := net.Listen("tcp", "127.0.0.1:3128")
			if err != nil {
				return err
			}
			defer listener.Close()
			return workspaceproxy.ServeBridgeWithCanary(cmd.Context(), args[0], listener, args[1])
		},
	}
}

func isWorkspaceProxyShimCommand(cmd *cobra.Command) bool {
	return cmd != nil && cmd.CommandPath() == "citadel workspace-proxy-shim"
}

func init() { rootCmd.AddCommand(newWorkspaceProxyShimCommand()) }
