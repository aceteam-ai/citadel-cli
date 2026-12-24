package resmon

import (
	"context"
	"os"
	"sort"
	"strconv"
)

// TopRSS returns the n largest resident-memory processes on the node that are
// NOT citadel-managed and not in exclude, classified by owner exactly like the
// GPU consumers in a Snapshot (container:<name> or host:<comm>). It exists for
// `citadel ps --system` (citadel-cli#1127): a process that holds no VRAM (an
// agent CLI, a build) can still be what is pressuring a node's RAM, and the
// compute-apps list alone never surfaces it.
//
// VRAMBytes is always 0 and CPUPercent is -1 (unknown), matching Consumer's
// v1 contract. Reclaimable is never set: there is no idle signal for these
// processes. It never errors; on a host with no /proc it returns nil. Callers
// pass the GPU consumer pids in exclude so a process is never listed twice.
//
// It is deliberately NOT part of Collect: the /resources and heartbeat paths
// keep their existing cost, and only an operator command pays for the scan.
func TopRSS(ctx context.Context, managedNames []string, exclude map[int]bool, n int) []Consumer {
	set := make(map[string]struct{}, len(managedNames))
	for _, name := range managedNames {
		if name != "" {
			set[name] = struct{}{}
		}
	}
	return topRSSWith(ctx, realProbe{}, listProcPIDs(), set, exclude, n)
}

// topRSSWith is the testable core over an injected probe and pid list. It ranks
// every pid by RSS first (a cheap statm read each), then classifies only as many
// of the largest as it needs, so the container-runtime `ps` runs at most once
// and only when a candidate exists.
func topRSSWith(ctx context.Context, p probe, pids []int, managedNames map[string]struct{}, exclude map[int]bool, n int) []Consumer {
	if n <= 0 {
		return nil
	}
	type cand struct {
		pid int
		rss uint64
	}
	cands := make([]cand, 0, len(pids))
	for _, pid := range pids {
		if pid <= 0 || exclude[pid] {
			continue
		}
		rss := p.RSS(pid)
		if rss == 0 {
			continue // kernel threads, exited processes, unreadable entries
		}
		cands = append(cands, cand{pid: pid, rss: rss})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].rss != cands[j].rss {
			return cands[i].rss > cands[j].rss
		}
		return cands[i].pid < cands[j].pid
	})

	var idToName map[string]string
	out := make([]Consumer, 0, n)
	for _, c := range cands {
		if len(out) == n {
			break
		}
		if idToName == nil {
			idToName = p.Containers(ctx)
			if idToName == nil {
				idToName = map[string]string{}
			}
		}
		owner, kind := classifyOwner(p.Cgroup(c.pid), idToName, p.Comm(c.pid), managedNames)
		if kind == OwnerCitadelManaged {
			continue // already reported from the status collector
		}
		out = append(out, Consumer{
			PID:        c.pid,
			Owner:      owner,
			Kind:       kind,
			RSSBytes:   c.rss,
			CPUPercent: -1,
			GPUUtil:    -1,
		})
	}
	return out
}

// listProcPIDs returns every numeric entry under /proc, or nil when /proc is
// unavailable (non-Linux).
func listProcPIDs() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	pids := make([]int, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if pid, err := strconv.Atoi(e.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}
