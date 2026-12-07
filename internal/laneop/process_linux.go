//go:build linux

package laneop

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	maxProcessEntries   = 20000
	maxProcStatBytes    = 4096
	maxProcCmdlineBytes = 8192
)

type procIdentity struct {
	parent int
	start  string
}

func parseProcIdentity(raw []byte) (procIdentity, bool) {
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 || end+2 >= len(raw) {
		return procIdentity{}, false
	}
	fields := strings.Fields(string(raw[end+2:]))
	if len(fields) < 20 {
		return procIdentity{}, false
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil || parent < 0 {
		return procIdentity{}, false
	}
	return procIdentity{parent: parent, start: fields[19]}, true
}

// procStateAt returns the scheduler state letter from /proc/<pid>/stat.
func procStateAt(pid int) (byte, bool) {
	raw, ok := readBoundedFile("/proc/"+strconv.Itoa(pid)+"/stat", maxProcStatBytes)
	if !ok {
		return 0, false
	}
	return parseProcState(raw)
}

func parseProcState(raw []byte) (byte, bool) {
	end := strings.LastIndexByte(string(raw), ')')
	if end < 0 || end+2 >= len(raw) {
		return 0, false
	}
	return raw[end+2], true
}

func readBoundedFile(path string, limit int) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	return raw, err == nil && len(raw) <= limit
}

func procIdentityAt(pid int) (procIdentity, bool) {
	raw, ok := readBoundedFile("/proc/"+strconv.Itoa(pid)+"/stat", maxProcStatBytes)
	if !ok {
		return procIdentity{}, false
	}
	return parseProcIdentity(raw)
}

// installedHarness pins a trusted executable inode at worker startup. For a
// Node entrypoint, the script and interpreter inodes are both pinned.
type installedHarness struct {
	path, interpreter     string
	info, interpreterInfo os.FileInfo
}

func procOwner(root string, pid int) (uint32, bool) {
	info, err := os.Stat(filepath.Join(root, strconv.Itoa(pid)))
	if err != nil {
		return 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}

func trustedInstallPath(path string, uid uint32) bool {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err != nil || info.Mode().Perm()&0022 != 0 {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != uid && stat.Uid != 0) {
			return false
		}
		if current == path && !info.Mode().IsRegular() {
			return false
		}
		if current != path && !info.IsDir() {
			return false
		}
		if current == "/" {
			return true
		}
	}
}

func installedTarget(name string, uid uint32) (installedHarness, bool) {
	path, err := exec.LookPath(name)
	if err != nil {
		return installedHarness{}, false
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(path) || !trustedInstallPath(path, uid) {
		return installedHarness{}, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return installedHarness{}, false
	}
	target := installedHarness{path: path, info: info}
	f, err := os.Open(path)
	if err != nil {
		return installedHarness{}, false
	}
	header := make([]byte, 128)
	n, readErr := f.Read(header)
	f.Close()
	if readErr != nil && readErr != io.EOF {
		return installedHarness{}, false
	}
	if strings.HasPrefix(string(header[:n]), "#!") {
		line := strings.SplitN(string(header[:n]), "\n", 2)[0]
		fields := strings.Fields(strings.TrimPrefix(line, "#!"))
		if len(fields) == 0 || (filepath.Base(fields[0]) != "node" &&
			(filepath.Base(fields[0]) != "env" || len(fields) != 2 || fields[1] != "node")) {
			return installedHarness{}, false
		}
		interpreter, err := exec.LookPath("node")
		if err != nil {
			return installedHarness{}, false
		}
		interpreter, err = filepath.EvalSymlinks(interpreter)
		if err != nil || !trustedInstallPath(interpreter, uid) {
			return installedHarness{}, false
		}
		interpreterInfo, err := os.Stat(interpreter)
		if err != nil {
			return installedHarness{}, false
		}
		target.interpreter = interpreter
		target.interpreterInfo = interpreterInfo
	}
	return target, true
}

// pinnedTargets pins every supported harness through lookup. A harness whose
// executable is not installed has an empty list, which refuses every bind.
func pinnedTargets(lookup func(name string, uid uint32) (installedHarness, bool)) map[string][]installedHarness {
	pinned := map[string][]installedHarness{}
	for harness, names := range harnessExecutables {
		for _, name := range names {
			if target, ok := lookup(name, uint32(os.Getuid())); ok {
				pinned[harness] = append(pinned[harness], target)
			}
		}
	}
	return pinned
}

func samePinnedFile(path string, pinned os.FileInfo) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().Perm()&0022 == 0 && os.SameFile(info, pinned)
}

func harnessProcessAt(root string, pid int, target installedHarness, uid uint32) bool {
	owner, ok := procOwner(root, pid)
	if !ok || owner != uid || !samePinnedFile(target.path, target.info) {
		return false
	}
	proc := filepath.Join(root, strconv.Itoa(pid))
	exeInfo, err := os.Stat(filepath.Join(proc, "exe"))
	if err != nil {
		return false
	}
	if target.interpreter == "" {
		return os.SameFile(exeInfo, target.info)
	}
	if !samePinnedFile(target.interpreter, target.interpreterInfo) || !os.SameFile(exeInfo, target.interpreterInfo) {
		return false
	}
	raw, ok := readBoundedFile(filepath.Join(proc, "cmdline"), maxProcCmdlineBytes)
	if !ok || len(raw) == 0 || raw[len(raw)-1] != 0 {
		return false
	}
	args := strings.Split(string(raw[:len(raw)-1]), "\x00")
	if len(args) < 2 || args[1] == "" {
		return false
	}
	script := args[1]
	if !filepath.IsAbs(script) {
		script = filepath.Join(proc, "cwd", script)
	}
	scriptInfo, err := os.Stat(script)
	return err == nil && os.SameFile(scriptInfo, target.info)
}

// stableDescendant re-reads every process in the ancestry chain. A reused PID
// cannot make a stale process-table observation prove membership in this pane.
func stableDescendantWith(root, child int, read func(int) (procIdentity, bool)) bool {
	seen := map[int]procIdentity{}
	for pid := child; pid > 0 && len(seen) < 64; {
		if _, exists := seen[pid]; exists {
			return false
		}
		identity, ok := read(pid)
		if !ok {
			return false
		}
		seen[pid] = identity
		if pid == root {
			for observed, expected := range seen {
				current, ok := read(observed)
				if !ok || current != expected {
					return false
				}
			}
			return true
		}
		pid = identity.parent
	}
	return false
}

func stableDescendant(root, child int) bool {
	return stableDescendantWith(root, child, procIdentityAt)
}

func scanProcNames(ctx context.Context, root string, limit int, visit func(int)) bool {
	dir, err := os.Open(root)
	if err != nil {
		return false
	}
	defer dir.Close()
	count := 0
	for {
		if ctx.Err() != nil {
			return false
		}
		names, err := dir.Readdirnames(128)
		if err != nil && err != io.EOF {
			return false
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return false
			}
			count++
			if count > limit {
				return false
			}
			if pid, convErr := strconv.Atoi(name); convErr == nil && pid > 0 {
				visit(pid)
			}
		}
		if err == io.EOF {
			return true
		}
	}
}

// NewHarnessVerifier pins the worker's installed harness inodes at startup.
// An unknown or replaced install refuses binding until the worker restarts.
func NewHarnessVerifier() func(context.Context, int, string) bool {
	return newHarnessVerifier(pinnedTargets(installedTarget))
}

func newHarnessVerifier(targets map[string][]installedHarness) func(context.Context, int, string) bool {
	return func(ctx context.Context, root int, harness string) bool {
		allowed := targets[harness]
		if len(allowed) == 0 {
			return false
		}
		uid, ok := procOwner("/proc", root)
		if !ok || uid != uint32(os.Getuid()) {
			return false
		}
		found := false
		complete := scanProcNames(ctx, "/proc", maxProcessEntries, func(pid int) {
			if found {
				return
			}
			for _, target := range allowed {
				if harnessProcessAt("/proc", pid, target, uid) && stableDescendant(root, pid) &&
					harnessProcessAt("/proc", pid, target, uid) {
					found = true
					return
				}
			}
		})
		return complete && found && ctx.Err() == nil
	}
}

// NewHarnessKindResolver pins the worker's installed harness inodes at startup
// and names which one a bound process is. A process matching no pinned install,
// or more than one kind, has no kind, so a send to it refuses.
func NewHarnessKindResolver() func(context.Context, BoundIdentity) string {
	return newHarnessKindResolver(pinnedTargets(installedTarget))
}

func newHarnessKindResolver(targets map[string][]installedHarness) func(context.Context, BoundIdentity) string {
	return func(ctx context.Context, identity BoundIdentity) string {
		if ctx.Err() != nil || !panePIDExpr.MatchString(identity.HarnessPID) || !processStartPattern.MatchString(identity.HarnessStart) {
			return ""
		}
		pid, err := strconv.Atoi(identity.HarnessPID)
		if err != nil {
			return ""
		}
		uid := uint32(os.Getuid())
		owner, ok := procOwner("/proc", pid)
		before, observed := procIdentityAt(pid)
		if !ok || owner != uid || !observed || before.start != identity.HarnessStart {
			return ""
		}
		kind := ""
		for harness, allowed := range targets {
			for _, target := range allowed {
				if !harnessProcessAt("/proc", pid, target, uid) {
					continue
				}
				if kind != "" && kind != harness {
					return ""
				}
				kind = harness
			}
		}
		after, again := procIdentityAt(pid)
		if !again || after != before || ctx.Err() != nil {
			return ""
		}
		return kind
	}
}
