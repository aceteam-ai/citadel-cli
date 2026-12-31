package cmd

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/computeruse"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(newComputerUseCommand(nodePermissionsDir))
}

// newPermissionComputerUseCommand is the only writer of the local computer_use
// permission. No job, page or MCP tool reaches it.
func newPermissionComputerUseCommand(dir func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "computer-use <enable|disable>",
		Short: "Allow computer-use targets on this node (default off)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			enabled, err := parseEnableDisable("computer-use", args[0])
			if err != nil {
				return err
			}
			p, err := config.LoadPermissionsStrict(dir())
			if err != nil {
				return errors.New("node permission settings are unreadable; no changes saved")
			}
			if enabled && config.SetupPostureActive(dir()) {
				return errors.New("this PC is in the co-browse-only setup posture; computer use cannot be enabled")
			}
			p.ComputerUse = enabled
			if err := config.SavePermissions(dir(), p); err != nil {
				return errors.New("could not save the computer-use setting")
			}
			log.Printf("[permission] audit computer_use=%s actor=local via=cli", onOff(enabled))
			fmt.Fprintf(cmd.OutOrStdout(), "Computer use %s.\n", enabledLabel(enabled))
			return nil
		},
	}
}

// newComputerUseCommand builds `citadel computer-use target add|list|remove|check`.
// The config dir is injected so tests never resolve a real node. add and check
// need the local permission; list and remove stay available while it is off.
func newComputerUseCommand(dir func() string) *cobra.Command {
	root := &cobra.Command{Use: "computer-use", Short: "Register and check computer-use guest targets"}
	target := &cobra.Command{Use: "target", Short: "Manage operator-prepared guest targets"}
	root.AddCommand(target, newComputerUseRunCommand(dir))

	var t computeruse.Target
	var pin string
	add := &cobra.Command{
		Use:   "add <alias>",
		Short: "Register a guest by address, pinned certificate key and token file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := computeruse.Allowed(dir()); err != nil {
				return err
			}
			t.Alias, t.LeafSPKISHA256 = args[0], computeruse.NormalizePin(pin)
			if abs, err := filepath.Abs(t.TokenFile); err == nil {
				t.TokenFile = abs
			}
			if err := t.Validate(); err != nil {
				return err
			}
			if _, err := computeruse.ReadToken(t.TokenFile); err != nil {
				return err
			}
			if err := computeruse.NewRegistry(dir()).Add(t); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Target %s added. Run: citadel computer-use target check %s\n", t.Alias, t.Alias)
			return nil
		},
	}
	f := add.Flags()
	f.StringVar(&t.Address, "address", "", "guest IP address or host name (required)")
	f.IntVar(&t.ComputerPort, "computer-port", computeruse.DefaultComputerPort, "computer controller port")
	f.IntVar(&t.BrowserPort, "browser-port", computeruse.DefaultBrowserPort, "browser controller port")
	f.IntVar(&t.TerminalPort, "terminal-port", computeruse.DefaultTerminalPort, "terminal controller port")
	f.StringVar(&pin, "pin", "", "SHA-256 of the guest leaf public key, hex (openssl x509 -in cert.pem -pubkey -noout | openssl pkey -pubin -outform der | sha256sum)")
	f.StringVar(&t.TokenFile, "token-file", "", "path of the owner-only file holding the controller token (required)")
	_ = add.MarkFlagRequired("address")
	_ = add.MarkFlagRequired("pin")
	_ = add.MarkFlagRequired("token-file")

	list := &cobra.Command{
		Use:  "list",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ts, err := computeruse.NewRegistry(dir()).List()
			if err != nil {
				return err
			}
			for _, x := range ts {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%d/%d/%d\tpin:%.12s\n", x.Alias, x.Address, x.ComputerPort, x.BrowserPort, x.TerminalPort, x.LeafSPKISHA256)
			}
			if len(ts) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No targets registered.")
			}
			return nil
		},
	}
	remove := &cobra.Command{
		Use:   "remove <alias>",
		Short: "Forget a target (the token file is left alone)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return computeruse.NewRegistry(dir()).Remove(args[0])
		},
	}

	var shot string
	check := &cobra.Command{
		Use:   "check <alias>",
		Short: "Check the three controllers over pinned TLS and save one screenshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := computeruse.Allowed(dir()); err != nil {
				return err
			}
			tg, err := computeruse.NewRegistry(dir()).Get(args[0])
			if err != nil {
				return err
			}
			token, err := computeruse.ReadToken(tg.TokenFile)
			if err != nil {
				return err
			}
			if shot == "" {
				shot = "citadel-" + tg.Alias + "-screenshot.png"
			}
			rep := computeruse.Check(cmd.Context(), tg, token, shot)
			out := cmd.OutOrStdout()
			for _, s := range rep.Services {
				switch {
				case s.Err != nil:
					fmt.Fprintf(out, "%-9s FAIL  %v\n", s.Name, s.Err)
				case s.Ready:
					fmt.Fprintf(out, "%-9s ready\n", s.Name)
				default:
					fmt.Fprintf(out, "%-9s not ready  %s\n", s.Name, s.Detail)
				}
			}
			if rep.ScreenshotErr != nil {
				fmt.Fprintf(out, "screenshot FAIL  %v\n", rep.ScreenshotErr)
			} else {
				fmt.Fprintf(out, "screenshot saved to %s (%d bytes)\n", rep.ScreenshotPath, rep.ScreenshotBytes)
			}
			if !rep.OK() {
				cmd.SilenceUsage = true
				return fmt.Errorf("target %s is not ready", tg.Alias)
			}
			return nil
		},
	}
	check.Flags().StringVar(&shot, "screenshot", "", "where to save the screenshot (default ./citadel-<alias>-screenshot.png)")

	target.AddCommand(add, list, remove, check)
	return root
}
