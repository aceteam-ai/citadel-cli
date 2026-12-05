//go:build linux

package laneop

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

func procIdentityAt(pid int) (procIdentity, bool) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return procIdentity{}, false
	}
	return parseProcIdentity(raw)
}

func matchesHarness(exe string, args []string, harness string) bool {
	base := strings.TrimSuffix(filepath.Base(exe), " (deleted)")
	switch harness {
	case "codex":
		return base == "codex" || strings.HasPrefix(base, "codex-")
	case "claude-code":
		if base == "claude" || base == "claude-code" {
			return true
		}
		if base != "node" || len(args) < 2 {
			return false
		}
		script := filepath.ToSlash(args[1])
		return strings.Contains(script, "/claude-code/") || filepath.Base(script) == "claude"
	default:
		return false
	}
}

func harnessProcess(pid int, harness string) bool {
	path, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return false
	}
	if harness == "codex" {
		return matchesHarness(path, nil, harness)
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return false
	}
	return matchesHarness(path, strings.Split(string(raw), "\x00"), harness)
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

func harnessInPaneTree(ctx context.Context, root int, harness string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil || len(entries) > 20000 {
		return false
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return false
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || !harnessProcess(pid, harness) {
			continue
		}
		if stableDescendant(root, pid) {
			return true
		}
	}
	return false
}
