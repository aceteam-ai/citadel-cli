package cmd

import (
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/spf13/cobra"
)

var permissionCmd = &cobra.Command{
	Use:   "permission",
	Short: "Inspect and change this node's local permission policy",
	Long: `Inspect or change the local policy enforced by this node's running worker.

The policy is stored in the enrolled node's machine-wide configuration, so an
interactive command and a system service always address the same node. Local
Shell disable is a kill switch: it is checked before each shell job and is not
changed by a node:exec grant.`,
	RunE: runPermissionStatus,
}

var permissionShellCmd = &cobra.Command{
	Use:   "shell <enable|disable>",
	Short: "Enable or disable remote SHELL_COMMAND execution",
	Args:  cobra.ExactArgs(1),
	RunE:  runPermissionShell,
}

var permissionFilesCmd = &cobra.Command{
	Use:   "files <enable|disable>",
	Short: "Allow or refuse AceTeam agents reading and uploading files in the workspace",
	Long: `Allow or refuse the Files permission: AceTeam agents may read files in this
node's workspace folder and upload files through co-browse. Takes effect on the
next job; no worker restart is needed. Remote configuration can also change it.`,
	Args: cobra.ExactArgs(1),
	RunE: runPermissionFiles,
}

var permissionShareComputeCmd = &cobra.Command{
	Use:   "share-compute <enable|disable>",
	Short: "Allow or refuse AceTeam running embeddings and local inference on this setup-page PC",
	Long: `On a PC connected to AceTeam from its setup page, allow or refuse sharing
this PC's compute: AceTeam may run embeddings and local model inference here.
That uses this PC's CPU and GPU and raises its power draw while a job runs.

Takes effect on the next job; no worker restart is needed. Default off. Only a
person at this PC (this command, the setup page or the local viewer) can turn
it on; remote configuration cannot. On a node without the setup page's
co-browse-only setting it changes nothing.`,
	Args: cobra.ExactArgs(1),
	RunE: runPermissionShareCompute,
}

var permissionSetupPostureCmd = &cobra.Command{
	Use:   "setup-posture disable",
	Short: "Remove the co-browse-only setting a setup-page connect wrote",
	Long: `A PC connected to AceTeam from its setup page keeps a co-browse-only
setting: remote configuration cannot turn anything on, and the worker runs only
co-browse sessions (plus Files or Shell when you allow them here). The setting
stays after Disconnect, so connecting again keeps the PC co-browse only.

'disable' removes that setting. It turns nothing on by itself; the other
permissions keep their current values.`,
	Args: cobra.ExactArgs(1),
	RunE: runPermissionSetupPosture,
}

var permissionCobrowsePublicOnlyCmd = &cobra.Command{
	Use:   "cobrowse-public-only <enable|disable>",
	Short: "Limit remote co-browse sessions to public internet addresses",
	Long: `When enabled, every remote co-browse session on this node runs its browser
behind an egress guard: it can reach public websites, but not this computer,
your home or office network (router, NAS, printers), link-local addresses or
other AceTeam Network devices. Takes effect at the next session start.

Remote configuration can turn this on, but only this command turns it off.
Leave it off on a server node that must browse an intranet.`,
	Args: cobra.ExactArgs(1),
	RunE: runPermissionCobrowsePublicOnly,
}

func init() {
	rootCmd.AddCommand(permissionCmd)
	permissionCmd.AddCommand(permissionShellCmd)
	permissionCmd.AddCommand(permissionFilesCmd)
	addPermissionExpiryFlag(permissionShellCmd)
	addPermissionExpiryFlag(permissionFilesCmd)
	permissionCmd.AddCommand(newPermissionBrowserCommand(nodePermissionsDir))
	for _, surface := range []string{"desktop", "console", "container_host"} {
		permissionCmd.AddCommand(newTimedPermissionCommand(surface, nodePermissionsDir))
	}
	permissionCmd.AddCommand(permissionShareComputeCmd)
	permissionCmd.AddCommand(permissionSetupPostureCmd)
	permissionCmd.AddCommand(permissionCobrowsePublicOnlyCmd)
	permissionCmd.AddCommand(newPermissionHarnessCommand(nodePermissionsDir))
	permissionCmd.AddCommand(newPermissionStreamsCommand(nodePermissionsDir))
	permissionCmd.AddCommand(newPermissionComputerUseCommand(nodePermissionsDir))
	permissionCmd.AddCommand(newPermissionWorkspaceUncappedDiskCommand(nodePermissionsDir))
}

func runPermissionStatus(cmd *cobra.Command, args []string) error {
	perms := loadNodePermissions()
	fmt.Fprintf(cmd.OutOrStdout(), "Shell: %s\n", enabledLabel(perms.Shell))
	fmt.Fprintf(cmd.OutOrStdout(), "Harness: %s (local setting; execution not wired)\n", enabledLabel(perms.Harness))
	fmt.Fprintf(cmd.OutOrStdout(), "Streams: %s\n", enabledLabel(perms.Streams))
	fmt.Fprintf(cmd.OutOrStdout(), "Computer use: %s (local setting)\n", enabledLabel(perms.ComputerUse))
	fmt.Fprintf(cmd.OutOrStdout(), "Workspaces with no disk limit: %s (local setting)\n", enabledLabel(perms.WorkspaceUncappedDisk))
	fmt.Fprintf(cmd.OutOrStdout(), "Files: %s\n", enabledLabel(perms.Files))
	fmt.Fprintf(cmd.OutOrStdout(), "Browser: %s\n", enabledLabel(perms.Browser))
	fmt.Fprintf(cmd.OutOrStdout(), "Desktop: %s\n", enabledLabel(perms.Desktop))
	fmt.Fprintf(cmd.OutOrStdout(), "Console: %s\n", enabledLabel(perms.Console))
	fmt.Fprintf(cmd.OutOrStdout(), "Container host: %s\n", enabledLabel(perms.ContainerHost))
	for _, surface := range []string{"browser", "desktop", "console", "container_host", "files", "shell"} {
		if deadline, ok := perms.ExpiresAt[surface]; ok {
			fmt.Fprintf(cmd.OutOrStdout(), "%s expires at: %s (node clock)\n", surface, deadline.Format(time.RFC3339))
		}
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Co-browse-only setup posture: %s\n", enabledLabel(config.SetupPostureActive(nodePermissionsDir())))
	fmt.Fprintf(cmd.OutOrStdout(), "Share compute (setup posture only): %s\n", enabledLabel(perms.ShareCompute))
	fmt.Fprintf(cmd.OutOrStdout(), "Passcode: %s\n", enabledLabel(perms.HasPasscode()))
	fmt.Fprintf(cmd.OutOrStdout(), "Co-browse public-only: %s\n", enabledLabel(cobrowsePublicOnlyIn(nodePermissionsDir())))
	return nil
}

func runPermissionCobrowsePublicOnly(cmd *cobra.Command, args []string) error {
	var enabled bool
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "enable", "enabled":
		enabled = true
	case "disable", "disabled":
		enabled = false
	default:
		return fmt.Errorf("cobrowse-public-only must be 'enable' or 'disable'")
	}
	if err := setCobrowsePublicOnly(nodePermissionsDir(), enabled); err != nil {
		return err
	}
	if enabled {
		fmt.Fprintln(cmd.OutOrStdout(), "Remote co-browse sessions will reach public internet addresses only. Takes effect at the next session start; running sessions keep their current setting.")
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "Remote co-browse sessions may reach any address this computer can, including your local network. Takes effect at the next session start.")
	}
	return nil
}

func runPermissionShell(cmd *cobra.Command, args []string) error {
	enabled, err := parseEnableDisable("shell", args[0])
	if err != nil {
		return err
	}
	deadline, err := permissionExpiry(cmd, enabled)
	if err != nil {
		return err
	}
	perms, err := setNodeSurface(nodePermissionsDir(), localviewer.SurfaceShell, enabled, "cli", deadline)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Shell remote command access %s. Takes effect on the next shell job; no worker restart is needed.\n", enabledLabel(enabled))
	if enabled && !perms.HasPasscode() {
		fmt.Fprintln(cmd.OutOrStdout(), "Shell remains fail-closed until a node passcode or master PIN is configured.")
	}
	return nil
}

// setShellPermission refuses a permissions file it cannot parse rather than
// rewrite it from the defaults (setNodeSurface).
func setShellPermission(configDir string, enabled bool) (*config.Permissions, error) {
	return setNodeSurface(configDir, localviewer.SurfaceShell, enabled, "cli")
}

func runPermissionFiles(cmd *cobra.Command, args []string) error {
	enabled, err := parseEnableDisable("files", args[0])
	if err != nil {
		return err
	}
	deadline, err := permissionExpiry(cmd, enabled)
	if err != nil {
		return err
	}
	if _, err := setNodeSurface(nodePermissionsDir(), localviewer.SurfaceFiles, enabled, "cli", deadline); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Files access %s. Takes effect on the next job; no worker restart is needed.\n", enabledLabel(enabled))
	return nil
}

func runPermissionShareCompute(cmd *cobra.Command, args []string) error {
	enabled, err := parseEnableDisable("share-compute", args[0])
	if err != nil {
		return err
	}
	if _, err := setNodeSurface(nodePermissionsDir(), localviewer.SurfaceCompute, enabled, "cli"); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Compute sharing %s. Takes effect on the next job; no worker restart is needed.\n", enabledLabel(enabled))
	return nil
}

func runPermissionSetupPosture(cmd *cobra.Command, args []string) error {
	if strings.ToLower(strings.TrimSpace(args[0])) != "disable" {
		return fmt.Errorf("setup-posture only supports 'disable'; the setup page sets it when it connects this PC")
	}
	if err := clearSetupPosture(nodePermissionsDir()); err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "The co-browse-only setting is removed. Nothing else changed; remote configuration can now change this PC's permissions again.")
	return nil
}

func parseEnableDisable(what, arg string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "enable", "enabled", "on":
		return true, nil
	case "disable", "disabled", "off":
		return false, nil
	}
	return false, fmt.Errorf("%s permission must be 'enable' or 'disable'", what)
}

func addPermissionExpiryFlag(cmd *cobra.Command) {
	cmd.Flags().String("expires-at", "", "Optional RFC 3339 enable deadline, evaluated against this node's clock; omitted means permanent")
}

func permissionExpiry(cmd *cobra.Command, enabled bool) (*time.Time, error) {
	value, _ := cmd.Flags().GetString("expires-at")
	if !enabled || value == "" {
		return nil, nil
	}
	deadline, err := time.Parse(time.RFC3339, value)
	if err != nil || deadline.IsZero() {
		return nil, fmt.Errorf("expires-at must be a nonzero RFC 3339 timestamp")
	}
	return &deadline, nil
}

func newTimedPermissionCommand(surface string, dir func() string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   surface + " <on|off>",
		Short: "Enable or disable this node's " + surface + " permission",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			enabled, err := parseEnableDisable(surface, args[0])
			if err != nil {
				return err
			}
			deadline, err := permissionExpiry(cmd, enabled)
			if err != nil {
				return err
			}
			if _, err := config.UpdatePermissions(dir(), func(p *config.Permissions) error {
				return p.SetSurface(surface, enabled, deadline)
			}); err != nil {
				return err
			}
			log.Printf("[permission] audit %s=%s actor=human via=cli", surface, onOff(enabled))
			fmt.Fprintf(cmd.OutOrStdout(), "%s access %s. Takes effect on the next gated job; no worker restart is needed.\n", surface, enabledLabel(enabled))
			return nil
		},
	}
	addPermissionExpiryFlag(cmd)
	return cmd
}
