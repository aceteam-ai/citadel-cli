package cmd

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/spf13/cobra"
)

func newLaneInventoryCommand(selected *string, collect func(context.Context, string) (laneinventory.Report, error)) *cobra.Command {
	return &cobra.Command{
		Use: "inventory", Short: "Read bounded lane metadata for this user (no argv or environment; a scrubbed digest of each lane's last turn)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := selectedDeclaredNodeDir(cmd, *selected)
			if err != nil {
				return err
			}
			report, err := collect(cmd.Context(), dir)
			if err != nil {
				return laneinventory.ErrUnavailable
			}
			raw, err := laneinventory.Encode(report)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(raw))
			return err
		},
	}
}

// newJobLaneInventory is the collector the LANE_INVENTORY job uses. The job
// needs no Shell permission, but the digest is conversation text, so it is
// published only while the live Shell permission is on at collect time. An
// unwired permission counts as off.
func newJobLaneInventory(opts nodeJobHandlerOpts) laneinventory.Collector {
	open := opts.TranscriptOpen
	if open == nil {
		open = openNativeTranscript
	}
	shellOn := func() bool { return opts.ShellEnabled != nil && opts.ShellEnabled() }
	return newNativeLaneInventory(opts.PermissionsDir, open, shellOn)
}

func collectNativeLaneInventory(ctx context.Context, nodeDir string) (laneinventory.Report, error) {
	return newNativeLaneInventory(nodeDir, openNativeTranscript, nil).Collect(ctx)
}

// newNativeLaneInventory is the native collector plus the per-lane transcript
// summary. The summary reads only the session the node itself observed for a
// lane, through the same owner-checked opener as `sessions show`.
//
// digestAllowed is read at collect time. Nil means allowed, for the operator's
// own command. The unattended LANE_INVENTORY job passes the live Shell
// permission, so a node with Shell off never publishes conversation text.
func newNativeLaneInventory(nodeDir string, open transcriptOpener, digestAllowed func() bool) laneinventory.Collector {
	collector := laneinventory.NewNative(nodeDir)
	collector.Deps.Transcript = transcriptSummary(open, digestAllowed)
	return collector
}

// transcriptSummary adapts a transcript opener to the inventory's per-lane
// seam. It returns the index entry only: counts, times, a version tag and a
// digest the reader has already scrubbed and cut.
//
// The counts, times and version tag are not conversation text. The digest is,
// so it is returned only while digestAllowed holds when the summary is taken.
func transcriptSummary(open transcriptOpener, digestAllowed func() bool) func(context.Context, string, string) (laneinventory.Transcript, error) {
	return func(ctx context.Context, harness, id string) (laneinventory.Transcript, error) {
		reader, closeFile, err := open(harness, id)
		if err != nil {
			return laneinventory.Transcript{}, err
		}
		defer closeFile()
		idx, err := reader.Summary(ctx)
		if err != nil {
			return laneinventory.Transcript{}, err
		}
		out := laneinventory.Transcript{
			Turns: idx.Turns, TurnsExact: idx.TurnsExact, LastTurnAt: idx.LastTurnAt, Bytes: idx.Bytes,
			AdapterVersion: idx.AdapterVersion,
		}
		if digestAllowed == nil || digestAllowed() {
			out.Digest = idx.Digest
		}
		return out, nil
	}
}

// newTranscriptResolver finds the harness session the node observes for the
// pane a lane job names. The pane is matched by its tmux pane process and
// server, which the binding fence has just verified, so the payload never
// names a session.
func newTranscriptResolver(collect func(context.Context) (laneinventory.Report, error)) func(context.Context, string, string, string) (string, string, error) {
	return func(ctx context.Context, panePID, serverPID, harnessPID string) (string, string, error) {
		pid, err := strconv.ParseInt(panePID, 10, 32)
		if err != nil || pid <= 0 {
			return "", "", worker.ErrSessionUnbound
		}
		server, err := strconv.ParseInt(serverPID, 10, 32)
		if err != nil || server <= 0 {
			return "", "", worker.ErrSessionUnbound
		}
		harness, err := strconv.ParseInt(harnessPID, 10, 32)
		if err != nil || harness <= 0 {
			return "", "", worker.ErrSessionUnbound
		}
		report, err := collect(ctx)
		if err != nil {
			return "", "", err
		}
		for _, p := range report.Panes {
			if int64(p.PanePID) != pid || int64(p.ServerPID) != server {
				continue
			}
			// The thread was observed from one harness in this pane. A job
			// bound to another process must not read it.
			if !slices.Contains(p.HarnessPIDs, int32(harness)) {
				return "", "", worker.ErrSessionUnbound
			}
			id := boundThread(p, int32(harness))
			if !laneinventory.TranscriptHarness(p.Harness) || laneinventory.NormalizeThreadID(p.Harness, id) == "" {
				return "", "", worker.ErrSessionUnbound
			}
			return p.Harness, id, nil
		}
		return "", "", worker.ErrSessionUnbound
	}
}

// Search needs only pane identity and the verified thread descriptor. Git
// inspection and capacity probes add latency but cannot help locate a hit.
func collectNativeSessionPlacement(ctx context.Context, nodeDir string) (laneinventory.Report, error) {
	collector := laneinventory.NewNative(nodeDir)
	collector.Deps.Git = nil
	collector.Deps.Capacity = func(context.Context) (laneinventory.Capacity, error) {
		return laneinventory.Capacity{}, nil
	}
	return collector.Collect(ctx)
}

// boundThread picks the session of the exact harness process a job is bound
// to. A process the inventory saw holding a session of its own gets that one,
// so a harness started inside another's terminal is never served the outer
// session. A process that names none (a launcher child of the harness) gets
// the pane's session only when every session observed in the pane is that one;
// two different sessions make it ambiguous and the result is empty.
func boundThread(p laneinventory.Pane, harness int32) string {
	// Ids are folded the way their harness folds them: UUIDs to lower case,
	// an opencode id not at all.
	norm := func(id string) string { return laneinventory.NormalizeThreadID(p.Harness, id) }
	if own := p.PIDThreads[harness]; own != "" {
		return norm(own)
	}
	seen := map[string]bool{}
	if p.ThreadID != "" {
		seen[norm(p.ThreadID)] = true
	}
	for _, id := range p.PIDThreads {
		seen[norm(id)] = true
	}
	if len(seen) != 1 {
		return ""
	}
	for id := range seen {
		return id
	}
	return ""
}
