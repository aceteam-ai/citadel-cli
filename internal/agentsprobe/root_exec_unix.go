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

// unsafeForRootExec returns a non-empty reason when running path as root would
// execute something a non-root account can change: after resolving symlinks,
// the file and every parent directory must be owned by uid 0 and not writable
// by group or others. Any stat failure refuses.
func unsafeForRootExec(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return rootExecRefusal
	}
	for p := resolved; ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return rootExecRefusal
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return rootExecRefusal
		}
		if p == filepath.Dir(p) {
			return ""
		}
	}
}
