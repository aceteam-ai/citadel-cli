package cmd

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
	"github.com/spf13/cobra"
)

// Keep the startup exception exact and after run-profile admission. Future
// commands must not inherit an offline exception by subtree name.
func isHousekeepingReadOnlyCommand(cmd *cobra.Command) bool {
	switch cmd.CommandPath() {
	case "citadel housekeeping plan", "citadel housekeeping status", "citadel housekeeping receipt":
		return true
	}
	return false
}

func newHousekeepingCommand(now func() time.Time) *cobra.Command {
	parent := &cobra.Command{
		Use: "housekeeping", Short: "Preview housekeeping policy without changing the node",
	}
	parent.AddCommand(&cobra.Command{
		Use: "plan", Short: "Evaluate a supplied JSON inventory from stdin (dry run only)",
		Long: "Evaluate bounded policy and observation metadata from stdin and print a JSON receipt. This does not scan directories, inspect processes, verify Git state or delete anything. Candidate estimates require native revalidation before any future cleanup.",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			input, err := housekeeping.ReadInput(cmd.InOrStdin())
			if err != nil {
				return err
			}
			receipt, err := housekeeping.Plan(now(), input)
			if err != nil {
				return err
			}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(receipt); err != nil {
				return errors.New("housekeeping_output_failed")
			}
			return nil
		},
	})
	var journalDir string
	status := &cobra.Command{
		Use: "status", Short: "Observe an explicitly selected private journal without changing it",
		Long: "Report bounded directory-entry counts, interrupted-run evidence and capacity for an existing private journal. Does not read receipt contents, clear holds, create locks, scan caches or enable cleanup. This is a non-atomic observation, not cleanup admission.",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := housekeeping.ReadJournalStatus(journalDir)
			if err != nil {
				return err
			}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
				return errors.New("housekeeping_output_failed")
			}
			return nil
		},
	}
	status.Flags().StringVar(&journalDir, "journal-dir", "", "Explicit absolute existing private journal directory (no default or creation)")
	parent.AddCommand(status)
	var receiptDir string
	receipt := &cobra.Command{
		Use: "receipt RUN_ID", Short: "Read one recorded outcome from an explicit private journal",
		Long: "Read one bounded, schema-checked cleanup receipt from an existing private journal. This is recorded metadata, not independent freed-space evidence or current cleanup authority. It does not clear pending evidence, acquire a cleanup lock, scan caches or enable cleanup.",
		Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := housekeeping.ReadJournalReceipt(receiptDir, args[0])
			if err != nil {
				return err
			}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
				return errors.New("housekeeping_output_failed")
			}
			return nil
		},
	}
	receipt.Flags().StringVar(&receiptDir, "journal-dir", "", "Explicit absolute existing private journal directory (no default or creation)")
	parent.AddCommand(receipt)
	return parent
}

func init() { rootCmd.AddCommand(newHousekeepingCommand(time.Now)) }
