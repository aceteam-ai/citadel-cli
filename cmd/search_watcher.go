package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/rag"
)

// watcherRoots decides which directories the worker's search watcher keeps
// indexed (citadel-cli#2446): the node workspace unless the operator opted out
// in workspace_index.yaml, plus every authorized search root. Entries are
// cleaned, empty ones dropped, and a root nested inside another is dropped so a
// change is re-indexed once, under the outer root.
func watcherRoots(workspace string, authorized []string, includeWorkspace bool) []string {
	var cand []string
	if includeWorkspace && workspace != "" {
		cand = append(cand, workspace)
	}
	cand = append(cand, authorized...)

	var out []string
	for _, c := range cand {
		if c == "" {
			continue
		}
		c = filepath.Clean(c)
		covered := false
		for i := 0; i < len(out); i++ {
			switch {
			case pathWithin(out[i], c):
				covered = true
			case pathWithin(c, out[i]):
				out = append(out[:i], out[i+1:]...)
				i--
			}
		}
		if !covered {
			out = append(out, c)
		}
	}
	return out
}

// pathWithin reports whether target is dir or lexically beneath it.
func pathWithin(dir, target string) bool {
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// startSearchWatcher starts the node-local search watcher over watcherRoots. It
// is best-effort: a failure is logged and never stops the worker. The watcher is
// a local surface: it indexes into the node's own index.db with the node's own
// embedding service and serves nothing over the network.
func startSearchWatcher(ctx context.Context, wsDir, nodeName string) {
	includeWorkspace := !config.LoadWorkspaceIndexFrom(rootsConfigDirs()...).Disabled
	roots := watcherRoots(wsDir, loadConvergedRoots().Roots, includeWorkspace)
	if len(roots) == 0 {
		if !includeWorkspace {
			fmt.Println("   - Workspace indexing off (workspace_index.yaml)")
		}
		return
	}
	w, err := rag.NewWatcher(roots, wsDir, "")
	if err != nil {
		Log("search watcher init failed (auto-indexing disabled): %v", err)
		return
	}
	// Each watcher re-index lands an origin=watcher usage record in the same
	// ledger a dispatched FILE_INDEX / `citadel rag index` writes (aceteam#10876
	// C6). Best-effort, like the local-CLI record.
	w.SetUsageSink(func(root string, res rag.IndexResult, start time.Time) {
		recordWatcherIndexUsage(res, nodeName, start)
	})
	// Stop the watcher from re-indexing on its OWN usage.db writes when a
	// watched root contains the node dir (the default workspace lives there).
	if nodeDir, derr := platform.DefaultNodeDir(""); derr == nil {
		w.IgnorePath(filepath.Join(nodeDir, "usage.db"))
	}
	w.Start(ctx)
	scope := "workspace included"
	if !includeWorkspace {
		scope = "workspace indexing off"
	}
	fmt.Printf("   - Local search watcher active over %d root(s) (%s)\n", len(roots), scope)
}
