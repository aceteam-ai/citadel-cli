package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

type housekeepingStatusOutput struct {
	housekeeping.JournalStatus
	Policy *housekeepingPolicyDoctorStatus `json:"policy,omitempty"`
}

func newHousekeepingCommand(now func() time.Time) *cobra.Command {
	parent := &cobra.Command{
		Use: "housekeeping", Short: "Preview housekeeping policy without changing the node",
	}
	var inspectRoot, targetID, targetKind, policyFile string
	var nodePolicy bool
	var minimumAgeHours int
	var keepFreeBytes uint64
	plan := &cobra.Command{
		Use: "plan", Short: "Evaluate housekeeping policy (dry run only)",
		Long: "Evaluate bounded observation metadata from stdin, inspect one explicitly selected directory with --inspect-root, or inspect roots from a bounded JSON --policy-file or the fixed node policy with --node-policy. Native inspection reports logical bytes and filesystem free space. On Linux it can also report a positively observed open file descriptor, process working directory or executable; a scan without one remains unknown. Worktree inspection reports local Git changes and commits absent from local remote-tracking refs, but cannot prove remote reachability or producer exclusion. It never authorizes cleanup. No data is deleted.",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var input housekeeping.Input
			var err error
			selectedPolicy := policyFile
			if nodePolicy {
				if cmd.Flags().Changed("policy-file") || cmd.Flags().Changed("inspect-root") ||
					cmd.Flags().Changed("id") || cmd.Flags().Changed("kind") ||
					cmd.Flags().Changed("minimum-age-hours") || cmd.Flags().Changed("keep-free-bytes") {
					return housekeeping.ErrInput
				}
				selectedPolicy = housekeepingPolicyPath(nodeConfigDirFn())
				if selectedPolicy == "" {
					return housekeeping.ErrInput
				}
			}
			if selectedPolicy != "" {
				if inspectRoot != "" || targetID != "" || targetKind != "" ||
					cmd.Flags().Changed("minimum-age-hours") || cmd.Flags().Changed("keep-free-bytes") {
					return housekeeping.ErrInput
				}
				input, err = inspectHousekeepingPolicy(cmd.Context(), now(), selectedPolicy)
			} else if inspectRoot == "" {
				if targetID != "" || targetKind != "" ||
					cmd.Flags().Changed("minimum-age-hours") || cmd.Flags().Changed("keep-free-bytes") {
					return housekeeping.ErrInput
				}
				input, err = housekeeping.ReadInput(cmd.InOrStdin())
			} else {
				input, err = inspectHousekeepingRoot(cmd.Context(), now(), inspectRoot, targetID, targetKind, minimumAgeHours, keepFreeBytes)
			}
			if err != nil {
				return err
			}
			receipt, err := housekeeping.Plan(now(), input)
			if err != nil {
				return err
			}
			if nodePolicy {
				receipt.Source = "node_policy_roots_metadata_only"
			} else if inspectRoot != "" {
				receipt.Source = "explicit_root_metadata_only"
			} else if policyFile != "" {
				receipt.Source = "explicit_policy_roots_metadata_only"
			}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(receipt); err != nil {
				return errors.New("housekeeping_output_failed")
			}
			return nil
		},
	}
	plan.Flags().StringVar(&inspectRoot, "inspect-root", "", "Explicit absolute directory to inspect (read only)")
	plan.Flags().StringVar(&policyFile, "policy-file", "", "Explicit JSON policy file listing bounded roots (read only)")
	plan.Flags().BoolVar(&nodePolicy, "node-policy", false, "Inspect the fixed node housekeeping policy (read only)")
	plan.Flags().StringVar(&targetID, "id", "", "Nonidentifying target alias for --inspect-root")
	plan.Flags().StringVar(&targetKind, "kind", "", "Housekeeping target kind for --inspect-root")
	plan.Flags().IntVar(&minimumAgeHours, "minimum-age-hours", 0, "Minimum entry age; 0 uses the default (requires --inspect-root)")
	plan.Flags().Uint64Var(&keepFreeBytes, "keep-free-bytes", 0, "Only consider cleanup below this free-space threshold; 0 uses the default (requires --inspect-root)")
	parent.AddCommand(plan)
	var journalDir string
	var includeLatestReceipt bool
	var includeReceipts bool
	status := &cobra.Command{
		Use: "status", Short: "Observe the node's private housekeeping journal without changing it",
		Long: "Report bounded directory-entry counts, interrupted-run evidence and capacity for the node's private journal, or an explicitly selected journal with --journal-dir. An absent node journal is reported without creating it. With --latest-receipt or --receipts, validate observed receipts and show the latest or all settled records. Does not clear holds, create locks, scan caches or enable cleanup. This is a non-atomic observation, not cleanup admission.",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var result housekeeping.JournalStatus
			var err error
			var policyPath string
			if includeLatestReceipt && includeReceipts {
				return housekeeping.ErrJournalInput
			}
			selected := journalDir
			absent := false
			if selected == "" {
				if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
					return housekeeping.ErrJournalUnsupported
				}
				nodeDir := nodeConfigDirFn()
				selected = housekeepingJournalPath(nodeDir)
				if selected == "" {
					return housekeeping.ErrJournalInput
				}
				policyPath = housekeepingPolicyPath(nodeDir)
				if _, statErr := os.Lstat(selected); errors.Is(statErr, os.ErrNotExist) {
					absent = true
				} else if statErr != nil {
					return housekeeping.ErrJournalInput
				}
			}
			if absent {
				result = housekeeping.JournalStatus{Version: 1, Source: "node_journal_absent", State: "absent"}
			} else if includeReceipts {
				result, err = housekeeping.ReadJournalStatusWithReceipts(selected)
			} else if includeLatestReceipt {
				result, err = housekeeping.ReadJournalStatusWithLatestReceipt(selected)
			} else {
				result, err = housekeeping.ReadJournalStatus(selected)
			}
			if err != nil {
				return err
			}
			output := housekeepingStatusOutput{JournalStatus: result}
			if policyPath != "" {
				output.Policy = housekeepingDoctorFromPolicy(policyPath)
			}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(output); err != nil {
				return errors.New("housekeeping_output_failed")
			}
			return nil
		},
	}
	status.Flags().StringVar(&journalDir, "journal-dir", "", "Override with an explicit absolute existing private journal directory")
	status.Flags().BoolVar(&includeLatestReceipt, "latest-receipt", false, "Include the latest observed validated receipt (read only)")
	status.Flags().BoolVar(&includeReceipts, "receipts", false, "Include all observed validated receipts (read only)")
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
	parent.AddCommand(newHousekeepingRunCommand(housekeeping.DefaultNativePruneEnv))
	return parent
}

func init() { rootCmd.AddCommand(newHousekeepingCommand(time.Now)) }

// housekeepingPolicyPath selects the node's declared policy without creating it.
func housekeepingPolicyPath(nodeDir string) string {
	if !filepath.IsAbs(nodeDir) || filepath.Clean(nodeDir) != nodeDir {
		return ""
	}
	return filepath.Join(nodeDir, "housekeeping", "policy.json")
}

func inspectHousekeepingRoot(parent context.Context, now time.Time, path, id, kind string, minimumAgeHours int, keepFreeBytes uint64) (housekeeping.Input, error) {
	if !filepath.IsAbs(path) || id == "" || kind == "" {
		return housekeeping.Input{}, housekeeping.ErrInput
	}
	switch kind {
	case "go_build_cache", "pnpm_store", "npm_cache", "uv_cache", "gradle_cache", "docker_builder_cache", "scratch", "worktree":
	default:
		return housekeeping.Input{}, housekeeping.ErrInput
	}
	declaration := housekeeping.Input{Version: 1, Targets: []housekeeping.Target{{ID: id, Kind: kind, MinimumAgeHours: minimumAgeHours, KeepFreeBytes: keepFreeBytes}}}
	if _, err := housekeeping.Plan(now, declaration); err != nil {
		return housekeeping.Input{}, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return housekeeping.Input{}, housekeeping.ErrTreeRead
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return housekeeping.Input{}, housekeeping.ErrTreeRead
	}
	defer root.Close()
	if !sameOpenedHousekeepingRoot(info, root) {
		return housekeeping.Input{}, housekeeping.ErrTreeRead
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	age := minimumAgeHours
	if age == 0 {
		age = housekeeping.DefaultMinimumAgeHours
	}
	tree, err := housekeeping.InspectAgedTree(ctx, root, housekeeping.TreeLimits{MaxEntries: 100000, MaxDepth: 32}, now.Add(-time.Duration(age)*time.Hour))
	if err != nil {
		return housekeeping.Input{}, err
	}
	free, err := housekeeping.AvailableSpace(root)
	if err != nil {
		return housekeeping.Input{}, err
	}
	// Our inspection descriptor must not count as a held target handle.
	if err := root.Close(); err != nil {
		return housekeeping.Input{}, housekeeping.ErrTreeRead
	}
	observation := tree.Observation(now)
	observation.AvailableBytes = &free
	observation.OpenHandles = housekeeping.ObserveOpenHandles(ctx, path)
	if kind == "worktree" {
		evidence, err := housekeeping.InspectWorktree(ctx, path)
		if err != nil {
			return housekeeping.Input{}, err
		}
		observation.WorktreeClean = evidence.Clean
		observation.FullyPushed = evidence.FullyPushed
	}
	// Path-based handle and Git observations cannot be trusted if the selected
	// root was replaced while the descriptor-based inventory was collected.
	if !sameHousekeepingRootPath(path, info) {
		return housekeeping.Input{}, housekeeping.ErrTreeRead
	}
	declaration.Targets[0].Observation = &observation
	return declaration, nil
}

func sameOpenedHousekeepingRoot(before os.FileInfo, root *os.Root) bool {
	if before == nil || root == nil {
		return false
	}
	opened, err := root.Stat(".")
	return err == nil && opened.IsDir() && os.SameFile(before, opened)
}

func sameHousekeepingRootPath(path string, before os.FileInfo) bool {
	if before == nil {
		return false
	}
	current, err := os.Lstat(path)
	return err == nil && current.IsDir() && current.Mode()&os.ModeSymlink == 0 && os.SameFile(before, current)
}

// readHousekeepingPolicyFile opens one regular policy file without following a
// final symlink and parses it with the bounded policy reader.
func readHousekeepingPolicyFile(path string) (housekeeping.Policy, error) {
	if !filepath.IsAbs(path) {
		return housekeeping.Policy{}, housekeeping.ErrInput
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return housekeeping.Policy{}, housekeeping.ErrInput
	}
	file, err := openHousekeepingPolicy(path)
	if err != nil {
		return housekeeping.Policy{}, housekeeping.ErrInput
	}
	defer file.Close()
	opened, statErr := file.Stat()
	if statErr != nil || !housekeepingPolicyTrusted(opened) || !os.SameFile(info, opened) {
		return housekeeping.Policy{}, housekeeping.ErrInput
	}
	return housekeeping.ReadPolicy(file)
}

func inspectHousekeepingPolicy(parent context.Context, now time.Time, path string) (housekeeping.Input, error) {
	policy, err := readHousekeepingPolicyFile(path)
	if err != nil {
		return housekeeping.Input{}, err
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	input := housekeeping.Input{Version: 1, Targets: make([]housekeeping.Target, 0, len(policy.Targets))}
	resolvedRoots := make([]string, 0, len(policy.Targets))
	rootInfos := make([]os.FileInfo, 0, len(policy.Targets))
	for _, target := range policy.Targets {
		resolved, err := filepath.EvalSymlinks(target.Root)
		if err != nil {
			return housekeeping.Input{}, housekeeping.ErrTreeRead
		}
		info, err := os.Stat(target.Root)
		if err != nil {
			return housekeeping.Input{}, housekeeping.ErrTreeRead
		}
		for i, prior := range resolvedRoots {
			if housekeeping.RootsOverlap(prior, resolved) || os.SameFile(rootInfos[i], info) {
				return housekeeping.Input{}, housekeeping.ErrInput
			}
		}
		// The overlap check and each root's later Lstat are separate lookups,
		// which is enough for advisory output. A cleanup step must not reuse
		// this as proof that targets exclude one another.
		resolvedRoots = append(resolvedRoots, resolved)
		rootInfos = append(rootInfos, info)
		one, err := inspectHousekeepingRoot(ctx, now, target.Root, target.ID, target.Kind, target.MinimumAgeHours, target.KeepFreeBytes)
		if err != nil {
			return housekeeping.Input{}, err
		}
		input.Targets = append(input.Targets, one.Targets[0])
	}
	return input, nil
}
