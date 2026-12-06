//go:build !windows

package agentsprobe

import (
	"os"
	"path/filepath"
	"syscall"
)

// rootExecRefusal is the fixed text reported when a root exec is refused. It
// names no path, so it is safe to show.
const rootExecRefusal = "refused: binary or a parent directory is not root-owned or is writable by others"

// resolveForRootExec makes path absolute, resolves its symlinks once and checks
// the result: the file and every parent directory must be owned by uid 0 and not
// writable by group or others. It returns the resolved path the caller must exec
// (never the original, whose symlink directory is not checked) or a non-empty
// refusal reason. Any stat failure refuses.
func resolveForRootExec(path string) (string, string) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", rootExecRefusal
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", rootExecRefusal
	}
	for p := resolved; ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return "", rootExecRefusal
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return "", rootExecRefusal
		}
		if p == filepath.Dir(p) {
			return resolved, ""
		}
	}
}
