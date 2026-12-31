package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func newPermissionBrowserCommand(dir func() string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "browser <on|off>",
		Short: "Allow or refuse isolated co-browse sessions",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var enabled bool
			switch strings.ToLower(strings.TrimSpace(args[0])) {
			case "on", "enable", "enabled":
				enabled = true
			case "off", "disable", "disabled":
			default:
				return fmt.Errorf("browser permission must be 'on' or 'off'")
			}
			deadline, err := permissionExpiry(cmd, enabled)
			if err != nil {
				return err
			}
			perms, err := setNodeSurface(dir(), "browser", enabled, "cli", deadline)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Browser access %s. Takes effect on the next co-browse job; no worker restart is needed.\n", enabledLabel(enabled))
			if enabled && !perms.HasPasscode() && perms.SetupPosture == "" {
				fmt.Fprintln(cmd.OutOrStdout(), "Browser remains fail-closed until a node passcode or master PIN is configured.")
			}
			return nil
		},
	}
	addPermissionExpiryFlag(cmd)
	return cmd
}
