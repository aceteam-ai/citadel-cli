package cmd

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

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

func collectNativeLaneInventory(ctx context.Context, nodeDir string) (laneinventory.Report, error) {
	return newNativeLaneInventory(nodeDir).Collect(ctx)
}

// newNativeLaneInventory is the native collector plus the per-lane transcript
// summary. The summary reads only the session the node itself observed for a
// lane, through the same owner-checked opener as `sessions show`.
func newNativeLaneInventory(nodeDir string) laneinventory.Collector {
	collector := laneinventory.NewNative(nodeDir)
	collector.Deps.Transcript = transcriptSummary(openNativeTranscript)
	return collector
}

// transcriptSummary adapts a transcript opener to the inventory's per-lane
// seam. It returns the index entry only: counts, times, a version tag and a
// digest the reader has already scrubbed and cut.
func transcriptSummary(open transcriptOpener) func(context.Context, string, string) (laneinventory.Transcript, error) {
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
		return laneinventory.Transcript{
			Turns: idx.Turns, TurnsExact: idx.TurnsExact, LastTurnAt: idx.LastTurnAt, Bytes: idx.Bytes,
			AdapterVersion: idx.AdapterVersion, Digest: idx.Digest,
		}, nil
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
			id := strings.ToLower(p.ThreadID)
			if (p.Harness != "claude" && p.Harness != "codex") || !laneThreadID.MatchString(id) {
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
