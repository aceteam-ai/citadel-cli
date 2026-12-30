package housekeeping

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"time"
)

var (
	ErrNativePruneInput  = errors.New("housekeeping_native_prune_input_invalid")
	ErrNativePruneFailed = errors.New("housekeeping_native_prune_failed")

	errNativePruneNotStore = errors.New("housekeeping_native_prune_root_not_a_store")
)

// NativePruneTimeout bounds one package-manager prune. A timeout is a failure
// and keeps the journal hold, like any other failed prune.
const NativePruneTimeout = 10 * time.Minute

// NativePruneCommand returns the package manager's own prune for a target kind.
// Inside a real store these commands remove only entries the tool considers
// unreferenced and coordinate with that tool's own writers. In any other
// directory they also delete files that are not theirs, so a caller must pass
// CheckRoot first. Every other kind needs whole-entry removal, which
// still lacks producer exclusion, and returns ok == false.
func NativePruneCommand(kind, root string) (tool string, args []string, ok bool) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", nil, false
	}
	switch kind {
	case "uv_cache":
		return "uv", []string{"cache", "prune", "--cache-dir", root}, true
	case "pnpm_store":
		return "pnpm", []string{"store", "prune", "--store-dir", root}, true
	}
	return "", nil, false
}

// NativePruneEnv holds every side effect of RunNativePrune so tests can
// replace the tool, the free-space reading and the handle observation.
type NativePruneEnv struct {
	Now         func() time.Time
	LookPath    func(string) (string, error)
	Run         func(ctx context.Context, path string, args []string) error
	OpenHandles func(ctx context.Context, root string) State
	Available   func(root string) (uint64, error)
	CheckRoot   func(kind, root string) error
}

// DefaultNativePruneEnv is the production wiring.
func DefaultNativePruneEnv() NativePruneEnv {
	return NativePruneEnv{
		Now: time.Now, LookPath: exec.LookPath, Run: runNativePruneTool,
		OpenHandles: ObserveOpenHandles, Available: availableAt, CheckRoot: checkNativePruneRoot,
	}
}

// NativePruneTarget reports one target. FreedBytes is the measured growth of
// available space on the target's filesystem around the prune; other writers
// on that filesystem can make it larger or smaller than what the tool removed.
type NativePruneTarget struct {
	ID                   string  `json:"id"`
	Kind                 string  `json:"kind"`
	Outcome              string  `json:"outcome"`
	Reason               string  `json:"reason,omitempty"`
	KeepFreeBytes        uint64  `json:"keep_free_bytes"`
	AvailableBeforeBytes *uint64 `json:"available_before_bytes,omitempty"`
	AvailableAfterBytes  *uint64 `json:"available_after_bytes,omitempty"`
	FreedBytes           uint64  `json:"freed_bytes"`
	RunID                string  `json:"run_id,omitempty"`
}

// NativePruneReceipt never carries paths, commands or tool output.
type NativePruneReceipt struct {
	Version    int                 `json:"version"`
	Mode       string              `json:"mode"`
	CreatedAt  time.Time           `json:"created_at"`
	FreedBytes uint64              `json:"freed_bytes"`
	Stopped    string              `json:"stopped,omitempty"`
	Targets    []NativePruneTarget `json:"targets"`
}

// RunNativePrune applies the free-space guard to each declared target in alias
// order. A target is pruned only when its filesystem is below keep_free_bytes,
// its kind has a native prune, its root passes CheckRoot, no process is
// positively observed holding it and the tool is installed. Each prune is
// journaled: the pending marker is written first and settled with the
// measured bytes only after the tool exits successfully. A failed prune or
// settlement keeps the hold and stops the run, so the next run refuses until
// an operator has looked. Skips are reported in the receipt, not journaled,
// so a scheduled caller does not exhaust journal capacity with them.
//
// The age threshold is not applied: reachability, not age, decides what a
// native prune removes. Positive open-handle evidence skips the target, but
// unknown evidence does not, because the tool coordinates with its own
// writers. Whole-directory removal must not reuse this rule.
func RunNativePrune(ctx context.Context, journal *os.Root, policy Policy, env NativePruneEnv) (NativePruneReceipt, error) {
	if ctx == nil || journal == nil || env.Now == nil || env.LookPath == nil || env.Run == nil ||
		env.OpenHandles == nil || env.Available == nil || env.CheckRoot == nil {
		return NativePruneReceipt{}, ErrNativePruneInput
	}
	targets := append([]PolicyTarget(nil), policy.Targets...)
	sort.Slice(targets, func(i, j int) bool { return targets[i].ID < targets[j].ID })
	receipt := NativePruneReceipt{Version: 1, Mode: "native_prune", CreatedAt: env.Now().UTC(), Targets: []NativePruneTarget{}}
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			receipt.Stopped = "cancelled"
			return receipt, err
		}
		result, err := pruneOne(ctx, journal, target, env)
		receipt.Targets = append(receipt.Targets, result)
		receipt.FreedBytes += result.FreedBytes
		if err != nil {
			receipt.Stopped = err.Error()
			return receipt, err
		}
	}
	return receipt, nil
}

func pruneOne(ctx context.Context, journal *os.Root, target PolicyTarget, env NativePruneEnv) (NativePruneTarget, error) {
	keepFree := target.KeepFreeBytes
	if keepFree == 0 {
		keepFree = DefaultKeepFreeBytes
	}
	result := NativePruneTarget{ID: target.ID, Kind: target.Kind, Outcome: "skipped", KeepFreeBytes: keepFree}
	tool, args, ok := NativePruneCommand(target.Kind, target.Root)
	if !ok || !targetID.MatchString(target.ID) {
		result.Reason = "native_prune_unsupported"
		return result, nil
	}
	if err := env.CheckRoot(target.Kind, target.Root); err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			result.Reason = "target_missing"
		case errors.Is(err, errNativePruneNotStore):
			result.Reason = "root_not_a_store"
		default:
			result.Reason = "root_refused"
		}
		return result, nil
	}
	before, err := env.Available(target.Root)
	if err != nil {
		result.Reason = "free_space_unknown"
		return result, nil
	}
	result.AvailableBeforeBytes = &before
	if before >= keepFree {
		result.Reason = "free_space_sufficient"
		return result, nil
	}
	if env.OpenHandles(ctx, target.Root) == Yes {
		result.Reason = "open_handles"
		return result, nil
	}
	path, err := env.LookPath(tool)
	if err != nil || !filepath.IsAbs(path) {
		result.Reason = "native_tool_missing"
		return result, nil
	}
	run, err := BeginCleanup(journal, env.Now(), target.ID, target.Kind)
	if err != nil {
		result.Reason = "journal_refused"
		return result, err
	}
	defer run.Close()
	result.RunID = run.record.RunID
	pruneCtx, cancel := context.WithTimeout(ctx, NativePruneTimeout)
	runErr := env.Run(pruneCtx, path, args)
	cancel()
	if runErr != nil {
		// The tool may have removed part of its unreferenced set. Keep the
		// pending marker rather than recasting an uncertain run as a skip.
		result.Outcome, result.Reason = "failed", "native_prune_failed"
		return result, ErrNativePruneFailed
	}
	if after, err := env.Available(target.Root); err == nil {
		result.AvailableAfterBytes = &after
		if after > before {
			result.FreedBytes = after - before
		}
	}
	if err := run.Settle(env.Now(), result.FreedBytes); err != nil {
		result.Outcome, result.Reason = "failed", "journal_settle_failed"
		return result, err
	}
	result.Outcome = "pruned"
	return result, nil
}

func availableAt(path string) (uint64, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return 0, ErrSpaceRead
	}
	free, err := AvailableSpace(root)
	if closeErr := root.Close(); err == nil && closeErr != nil {
		return 0, ErrSpaceRead
	}
	return free, err
}

// runNativePruneTool runs the resolved binary directly, never through a
// shell, from a neutral working directory so no project configuration in the
// caller's directory applies. Its output is discarded, never reflected.
func runNativePruneTool(ctx context.Context, path string, args []string) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = string(filepath.Separator)
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.WaitDelay = 10 * time.Second
	return cmd.Run()
}
