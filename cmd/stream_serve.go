package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	streamserve "github.com/aceteam-ai/citadel-cli/internal/stream/serve"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	"github.com/spf13/cobra"
)

const (
	// streamSoftMemoryLimit is the Go runtime's GC target for the host.
	streamSoftMemoryLimit = 256 << 20
	// streamHardMemoryLimit is the ceiling: above it the host exits non-zero
	// and the worker restarts it with backoff. Per-rule key caps bound state
	// well below this; the ceiling catches anything they do not.
	streamHardMemoryLimit = 512 << 20
	streamMemoryExitCode  = 3
	streamMemoryCheck     = time.Second
)

// streamDirFor is where the stream host keeps its definitions, packs,
// stream.db, dead letters and status socket: the machine-convergent node
// config dir, so the worker and an operator's `citadel stream status` agree.
func streamDirFor(nodeDir string) string { return filepath.Join(nodeDir, "stream") }

// streamsAllowedIn is the live gate both the supervisor and the host read.
// An unreadable permissions file and the co-browse-only posture both deny.
func streamsAllowedIn(nodeDir string) bool {
	p, err := config.LoadPermissionsStrict(nodeDir)
	return err == nil && p.Streams && !config.SetupPostureActive(nodeDir)
}

// streamIdentity is this node's own enrollment, never a definition's claim.
func streamIdentity() streamserve.Identity {
	dc := getDeviceConfigFromFile()
	if dc == nil {
		return streamserve.Identity{}
	}
	return streamserve.Identity{OrganizationID: dc.OrgID, NodeID: dc.FabricNodeID}
}

func newStreamServeCommand() *cobra.Command {
	var supervised bool
	command := &cobra.Command{
		Use:   "serve",
		Short: "Run the stream host in the foreground (the worker normally starts it)",
		Long: `Run every stream definition in the node-local store until interrupted.

Requires the Streams permission ('citadel permission streams enable') and an
allowlisted path for every file source. Alerts are written to a durable
outbox in the node config directory; nothing is sent off the node. The worker
starts and supervises this process when Streams is on and a definition is
present, and stops it when Streams is turned off.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			nodeDir := network.GetNodeConfigDir()
			return runStreamServe(cmd.Context(), nodeDir, streamIdentity(), supervised)
		},
	}
	command.Flags().BoolVar(&supervised, "supervised", false, "Exit when the starting worker exits")
	_ = command.Flags().MarkHidden("supervised")
	return command
}

// watchStreamParent ends ctx when the worker that started this host is gone
// (the host is reparented), so no host outlives its supervisor.
func watchStreamParent(ctx context.Context, cancel context.CancelFunc) {
	parent := os.Getppid()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if os.Getppid() != parent {
				log.Printf("[stream] supervising worker exited; stopping")
				cancel()
				return
			}
		}
	}
}

func runStreamServe(ctx context.Context, nodeDir string, id streamserve.Identity, supervised bool) error {
	if runtime.GOOS == "windows" {
		return streamserve.ErrUnsupportedPlatform
	}
	allowed := func() bool { return streamsAllowedIn(nodeDir) }
	if !allowed() {
		return errors.New("the Streams permission is off; run 'citadel permission streams enable' first")
	}
	settings, err := config.LoadStreamSettingsStrict(nodeDir)
	if err != nil {
		return err
	}
	dir := streamDirFor(nodeDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create stream directory: %w", err)
	}
	lock, err := worklock.AcquireFile(filepath.Join(dir, "serve.lock"), Version, func(string, ...any) {})
	if err != nil {
		return fmt.Errorf("another stream host is running: %w", err)
	}
	defer lock.Release()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if supervised {
		go watchStreamParent(ctx, stop)
	}
	go enforceStreamMemoryCeiling(ctx, streamHardMemoryLimit, func() {
		log.Printf("[stream] memory ceiling of %d MiB exceeded; exiting", streamHardMemoryLimit>>20)
		os.Exit(streamMemoryExitCode)
	})
	err = streamserve.Run(ctx, streamserve.Config{Dir: dir, Identity: id, Settings: settings, ReloadSettings: func() (*config.StreamSettings, error) {
		return config.LoadStreamSettingsStrict(nodeDir)
	}, Allowed: allowed, Logf: log.Printf})
	if errors.Is(err, streamserve.ErrStreamsDisabled) {
		log.Printf("[stream] Streams permission is off; stream host stopped")
		return nil
	}
	return err
}

// enforceStreamMemoryCeiling sets the GC target and exits through onExceed
// when the memory the process holds from the OS passes limit.
func enforceStreamMemoryCeiling(ctx context.Context, limit uint64, onExceed func()) {
	debug.SetMemoryLimit(streamSoftMemoryLimit)
	ticker := time.NewTicker(streamMemoryCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if streamMemoryInUse() > limit {
				onExceed()
				return
			}
		}
	}
}

func streamMemoryInUse() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Sys - m.HeapReleased
}

func newStreamStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "status",
		Short:        "Show the running stream host's status as JSON",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := streamserve.RequestStatus(streamDirFor(network.GetNodeConfigDir()))
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(s)
		},
	}
}
