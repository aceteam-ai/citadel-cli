package cmd

import (
	"fmt"
	"io"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowseprofile"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/spf13/cobra"
)

// browserUnlockKeyCmd shows or rotates the sealing key a browser seals a
// saved-profile PIN to (citadel-cli#2595). Rotation happens only here.
var browserUnlockKeyCmd = &cobra.Command{
	Use:   "browser-unlock-key [show|rotate]",
	Short: "Show or rotate the key browsers use to send a saved-profile PIN to this node",
	Long: `A browser unlocking a saved browser profile on this node seals the PIN to
this node's browser unlock key, so AceTeam relays only ciphertext. The browser
remembers the key's fingerprint the first time; compare it once with the one
shown here.

'rotate' replaces the key. Every browser that remembered the old fingerprint
then reports a changed key and must be told to trust the new one. The key is
never rotated automatically.`,
	Args:      cobra.MaximumNArgs(1),
	ValidArgs: []string{"show", "rotate"},
	RunE: func(cmd *cobra.Command, args []string) error {
		action := "show"
		if len(args) == 1 {
			action = args[0]
		}
		return runBrowserUnlockKey(cmd.OutOrStdout(), network.GetNodeConfigDir(), action)
	},
}

func init() {
	rootCmd.AddCommand(browserUnlockKeyCmd)
}

func runBrowserUnlockKey(w io.Writer, nodeConfigDir, action string) error {
	keys := cobrowseprofile.OpenSealingKeyStore(nodeConfigDir)
	switch action {
	case "show":
		fp, err := keys.Fingerprint()
		if err != nil {
			return err
		}
		if fp == "" {
			fmt.Fprintln(w, "No browser unlock key yet; one is created the first time AceTeam asks this node for its capabilities.")
			return nil
		}
		fmt.Fprintf(w, "Browser unlock key: %s\n", fp)
		return nil
	case "rotate":
		v, err := keys.Rotate()
		if err != nil {
			return err
		}
		fp, err := keys.Fingerprint()
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "Browser unlock key rotated to version %d: %s\n", v, fp)
		return nil
	}
	return fmt.Errorf("unknown action %q (want show or rotate)", action)
}

// browserUnlockKeyStatusLine is the status line for the key, or "" when the
// node has none yet or it cannot be read.
func browserUnlockKeyStatusLine(nodeConfigDir string) string {
	fp, err := cobrowseprofile.OpenSealingKeyStore(nodeConfigDir).Fingerprint()
	if err != nil || fp == "" {
		return ""
	}
	return fp
}
