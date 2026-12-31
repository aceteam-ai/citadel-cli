package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
	"github.com/spf13/cobra"
)

var errHousekeepingRunAsRoot = errors.New("housekeeping_run_as_root_refused")

// housekeepingEuid is a seam so tests run the command regardless of the
// account the test process uses.
var housekeepingEuid = os.Geteuid

// newHousekeepingRunCommand is the manual native-prune entry point. It reads
// only the node's declared policy and writes receipts only to the node
// journal; it has no startup exemption, timer or remote trigger.
func newHousekeepingRunCommand(envFn func() housekeeping.NativePruneEnv) *cobra.Command {
	return &cobra.Command{
		Use: "run", Short: "Prune declared uv and pnpm stores below their free-space threshold",
		Long: "For each target in the node housekeeping policy whose filesystem has less than keep_free_bytes available, run the package manager's own prune (uv cache prune, pnpm store prune), which removes entries the tool considers unreferenced. Other kinds are reported as unsupported and left alone. A target is skipped when its root is missing, a symlink, owned by another user or not recognizably a store of the declared kind (any unknown entry in it counts), when a process is observed holding it, or when the tool is not installed. Each prune is recorded in the node housekeeping journal with the measured change in free space; a failed prune keeps the journal hold so later runs refuse until it is inspected. Refuses to run as root.",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
				return housekeeping.ErrJournalUnsupported
			}
			// Running a user-writable tool from PATH as root would be code
			// execution as root; prune each account's stores as that account.
			if housekeepingEuid() == 0 {
				return errHousekeepingRunAsRoot
			}
			nodeDir := nodeConfigDirFn()
			policyPath := housekeepingPolicyPath(nodeDir)
			journalPath := housekeepingJournalPath(nodeDir)
			if policyPath == "" || journalPath == "" {
				return housekeeping.ErrInput
			}
			policy, err := readHousekeepingPolicyFile(policyPath)
			if err != nil {
				return err
			}
			journal, err := openHousekeepingJournalForRun(journalPath)
			if err != nil {
				return err
			}
			defer journal.Close()
			receipt, runErr := housekeeping.RunNativePrune(cmd.Context(), journal, policy, envFn())
			if receipt.Version != 0 {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(receipt); err != nil {
					return errors.New("housekeeping_output_failed")
				}
			}
			return runErr
		},
	}
}

// openHousekeepingJournalForRun creates the private journal directory when it
// is absent. An existing one is never repaired: the journal lock refuses a
// wrong owner or mode, and that refusal is left for an operator.
func openHousekeepingJournalForRun(path string) (*os.Root, error) {
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, housekeeping.ErrJournalIO
	}
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, housekeeping.ErrJournalIO
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, housekeeping.ErrJournalInput
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, housekeeping.ErrJournalIO
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, housekeeping.ErrJournalInput
	}
	return root, nil
}
