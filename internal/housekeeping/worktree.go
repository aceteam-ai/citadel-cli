package housekeeping

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var ErrWorktreeInspect = errors.New("housekeeping_worktree_inspection_failed")

// WorktreeEvidence is negative evidence only. A clean local status and local
// remote-tracking refs cannot prove that every commit is still present upstream.
// FullyPushed therefore never becomes Yes from this inspection.
type WorktreeEvidence struct {
	Clean       State  `json:"clean"`
	FullyPushed State  `json:"fully_pushed"`
	Reason      string `json:"reason"`
}

// InspectWorktree inspects only an explicitly supplied top-level worktree. It
// neither contacts a remote nor removes files. Any failure returns no evidence.
// The bounded Git calls disable prompts, system and global Git config,
// fsmonitor and optional locks. Repository-local config is still read, so
// git status can run that repository's (or a submodule's) clean and process
// filter drivers. With no global config there is no safe.directory exemption,
// so Git's ownership check limits that to repositories the caller owns.
// Callers must not treat this as cleanup authorization.
func InspectWorktree(ctx context.Context, path string) (WorktreeEvidence, error) {
	if ctx == nil || path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Git reports the top level with symlinks resolved, so compare it with the
	// resolved path: a worktree under a symlinked parent is still top level.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	root, err := gitRead(ctx, path, 4096, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(root) != resolved {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	inside, err := gitRead(ctx, path, 16, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(inside) != "true" {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	status, err := gitRead(ctx, path, 64<<10, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--ignore-submodules=none")
	if err != nil {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	if status != "" {
		return WorktreeEvidence{Clean: No, FullyPushed: Unknown, Reason: "worktree_not_clean"}, nil
	}
	// Git status intentionally hides tracked changes marked assume-unchanged or
	// skip-worktree. A future cleaner must not mistake that quiet status for a
	// clean tree. The index output is bounded; an oversized index fails closed.
	index, err := gitRead(ctx, path, 16<<20, "ls-files", "-v", "-z", "--cached")
	if err != nil {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	for index != "" {
		end := strings.IndexByte(index, 0)
		if end < 3 || index[1] != ' ' {
			return WorktreeEvidence{}, ErrWorktreeInspect
		}
		if index[0] != 'H' {
			return WorktreeEvidence{Clean: No, FullyPushed: Unknown, Reason: "worktree_index_flags"}, nil
		}
		index = index[end+1:]
	}
	// Only commits reachable from this worktree's HEAD matter. An unrelated
	// local branch can be unpushed without making this worktree unpushed.
	// A zero count is only unknown: remote-tracking refs can be stale.
	unpushed, err := gitRead(ctx, path, 32, "rev-list", "--count", "HEAD", "--not", "--remotes")
	if err != nil {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	count := strings.TrimSpace(unpushed)
	if count == "" || strings.Trim(count, "0123456789") != "" {
		return WorktreeEvidence{}, ErrWorktreeInspect
	}
	if count != "0" {
		return WorktreeEvidence{Clean: Yes, FullyPushed: No, Reason: "local_commits_not_on_remote_refs"}, nil
	}
	return WorktreeEvidence{Clean: Yes, FullyPushed: Unknown, Reason: "remote_reachability_unverified"}, nil
}

func gitRead(ctx context.Context, path string, limit int, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", path, "-c", "core.fsmonitor=false", "-c", "maintenance.auto=false"}, args...)...)
	// Worktree inspection never needs credentials or the caller's Git settings.
	// Pass only process-location variables needed to launch git on each host.
	cmd.Env = gitReadEnv()
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var out bytes.Buffer
	cmd.Stdout = &limitedOutput{buffer: &out, remaining: limit}
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil || ctx.Err() != nil {
		return "", ErrWorktreeInspect
	}
	return out.String(), nil
}

func gitReadEnv() []string {
	var env []string
	for _, key := range []string{"PATH", "SystemRoot", "WINDIR", "TMPDIR", "TMP", "TEMP"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

type limitedOutput struct {
	buffer    *bytes.Buffer
	remaining int
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, ErrWorktreeInspect
	}
	w.remaining -= len(p)
	return w.buffer.Write(p)
}
