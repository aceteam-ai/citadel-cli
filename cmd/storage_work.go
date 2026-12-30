package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/artifact"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/heartbeat"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/resmon"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// The storage profile has a separate worker entry point. It never invokes the
// ordinary work startup, so no mesh, service, listener or GPU setup runs.
var (
	storageStateDirFlag  string
	activeStorageProfile atomic.Bool
)

// The platform binary-read route dispatches FILE_READ_BYTES. Storage nodes
// serve it as a whole-file handler bounded to 8 MiB so an appliance never
// loads or encodes an unbounded file, while larger files use the range route.
const storageBinaryReadMaxBytes int64 = 8 << 20

func storageProfileActive() bool { return activeStorageProfile.Load() }

// A persistent data-volume directory is required. It contains the enrolled
// config.yaml and all worker state; an implicit home-directory fallback would
// silently create a second identity.
func validateStorageStateDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return "", errors.New("--storage-state-dir must be a clean absolute path")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("storage state directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("storage state directory must be an existing directory, not a symlink")
	}
	if info.Mode().Perm()&0022 != 0 {
		return "", errors.New("storage state directory must not be group or world writable")
	}
	return dir, nil
}

func installStorageProfile(dir string) error {
	dir, err := validateStorageStateDir(dir)
	if err != nil {
		return err
	}
	if err := platform.ScopeProcessDirectories(dir, dir); err != nil {
		return err
	}
	if err := network.ScopeProcessStateDirectories(dir, dir); err != nil {
		return err
	}
	debug.SetMemoryLimit(64 << 20)
	noAutoUpdate = true
	if err := os.Setenv("CITADEL_NO_AUTO_UPDATE", "1"); err != nil {
		return err
	}
	activeStorageProfile.Store(true)
	return nil
}

var storageWorkFlags = map[string]bool{
	"workspace": true, "poll-ms": true, "max-retries": true,
}

func storageRefusedWorkFlags(fs, inherited *pflag.FlagSet) []string {
	var refused []string
	fs.Visit(func(f *pflag.Flag) {
		if inherited != nil && inherited.Lookup(f.Name) != nil {
			return
		}
		if !storageWorkFlags[f.Name] {
			refused = append(refused, "--"+f.Name)
		}
	})
	sort.Strings(refused)
	return refused
}

type storageFileGate struct {
	inner    worker.JobHandler
	dir      string
	typeName string
}

func storageFilesAllowed(dir string) bool {
	p, err := config.LoadPermissionsStrict(dir)
	return err == nil && p.Files
}

func (h storageFileGate) allowed() bool { return storageFilesAllowed(h.dir) }
func (h storageFileGate) CanHandle(t string) bool {
	return t == h.typeName && h.allowed() && h.inner.CanHandle(t)
}

// Lifecycle routing is static even when the live Files permission is revoked.
// In particular, OBJECT_PULL needs its cooperative cancellation watch while
// an already admitted transfer is running.
func (h storageFileGate) DeclaredCapabilities(t string) (jobs.JobCapabilities, bool) {
	if t != h.typeName {
		return jobs.JobCapabilities{}, false
	}
	d, ok := h.inner.(interface {
		DeclaredCapabilities(string) (jobs.JobCapabilities, bool)
	})
	if !ok {
		return jobs.JobCapabilities{}, false
	}
	return d.DeclaredCapabilities(t)
}
func (h storageFileGate) Execute(ctx context.Context, job *worker.Job, stream worker.StreamWriter) (*worker.JobResult, error) {
	if !h.allowed() {
		return &worker.JobResult{Status: worker.JobStatusFailure, Error: errors.New("files permission disabled")}, errors.New("files permission disabled")
	}
	return h.inner.Execute(ctx, job, stream)
}

type storageDiskSnapshot struct{ workspace string }

func (h storageDiskSnapshot) Execute(_ jobs.JobContext, _ *nexus.Job) ([]byte, error) {
	u, err := disk.Usage(h.workspace)
	if err != nil || u == nil {
		return nil, errors.New("workspace disk usage unavailable")
	}
	return json.Marshal(resmon.Snapshot{
		HasGPU: false, Consumers: []resmon.Consumer{},
		Host:        resmon.HostResources{DiskTotalBytes: u.Total, DiskAvailableBytes: u.Free, DiskPath: h.workspace},
		CollectedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func storageObjectPullHandler(workspace, permissionsDir string) *jobs.ObjectPullHandler {
	pull := jobs.NewObjectPullHandler(workspace)
	// The wrapper checks admission and Execute start. The handler must also
	// recheck Files immediately before publishing an in-flight transfer.
	pull.Enabled = func() bool { return storageFilesAllowed(permissionsDir) }
	return pull
}

func storageJobHandlers(workspace, permissionsDir string) ([]worker.JobHandler, error) {
	if !artifact.Supported() {
		return nil, errors.New("storage profile requires conditional file ranges")
	}
	if !filepath.IsAbs(workspace) {
		return nil, errors.New("--workspace must be an absolute directory")
	}
	info, err := os.Lstat(workspace)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("--workspace must be an existing non-symlink directory")
	}
	pull := storageObjectPullHandler(workspace, permissionsDir)
	if !pull.Configured() {
		return nil, errors.New("workspace does not support safe object staging")
	}
	// Same live permission as OBJECT_PULL: rechecked right before publication.
	chunk := jobs.NewFileWriteChunkHandler(workspace)
	chunk.Enabled = func() bool { return storageFilesAllowed(permissionsDir) }
	fileHandler := func(t string, h jobs.JobHandler) worker.JobHandler {
		return storageFileGate{inner: worker.NewLegacyHandlerAdapter(t, h), dir: permissionsDir, typeName: t}
	}
	readBytes := jobs.NewFileReadBytesHandler(workspace)
	readBytes.MaxBytes = storageBinaryReadMaxBytes
	return []worker.JobHandler{
		fileHandler(worker.JobTypeFileList, jobs.NewFileListHandler(workspace)),
		fileHandler(worker.JobTypeFileReadBytes, readBytes),
		fileHandler(worker.JobTypeFileReadRangeV2, jobs.NewFileReadBytesRangeV2Handler(workspace)),
		fileHandler(worker.JobTypeObjectPull, pull),
		fileHandler(worker.JobTypeFileWriteChunk, chunk),
		worker.NewLegacyHandlerAdapter(worker.JobTypeResourceSnapshot, storageDiskSnapshot{workspace: workspace}),
	}, nil
}

func runStorageWork(cmd *cobra.Command) error {
	if refused := storageRefusedWorkFlags(cmd.Flags(), cmd.InheritedFlags()); len(refused) != 0 {
		return fmt.Errorf("%s unavailable in storage profile", strings.Join(refused, ", "))
	}
	workspace := workWorkspaceDir
	if workspace == "" {
		workspace = os.Getenv("CITADEL_WORKSPACE")
	}
	stateDir := network.GetNodeConfigDir()
	handlers, err := storageJobHandlers(workspace, stateDir)
	if err != nil {
		return err
	}
	dc := readDeviceConfigFromDirs([]string{stateDir})
	if dc == nil || dc.DeviceAPIToken == "" || dc.OrgID == "" || dc.FabricNodeID == "" {
		return errors.New("storage state is not enrolled for API delivery")
	}
	u, err := url.Parse(dc.APIBaseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("storage API origin must be HTTPS")
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lock, err := worklock.Acquire(network.GetStateDir(), Version, Log)
	if err != nil {
		return err
	}
	defer lock.Release()
	queue := nodeQueueName(dc.OrgID, dc.FabricNodeID)
	state := worker.NewWorkerState()
	source := worker.NewAPISource(worker.APISourceConfig{
		BaseURL: dc.APIBaseURL, Token: dc.DeviceAPIToken,
		PinnedQueue: queue, QueueNames: []string{queue},
		ConsumerGroup: resolveWorkConsumerGroup(workGroup),
		BlockMs:       workPollMs, MaxAttempts: workMaxRetries,
		PlatformObserver: state.ObservePlatform, WebSocketProxy: http.ProxyFromEnvironment,
	})
	if err := connectWithBackoff(ctx, source); err != nil {
		return fmt.Errorf("connect storage API: %w", err)
	}
	defer source.Close()
	client := source.Client()
	client.SetNodeMeta(dc.FabricNodeID, dc.FabricNodeID)
	enableWebSocketWithRetry(ctx, wsConnector{client: client}, workerWSLog)
	state.SetIdentity("citadel-storage", source.Name(), source.ConsumerGroup(), dc.FabricNodeID, dc.OrgID)
	state.SetQueues(source.QueueNames())
	state.SetPerNodeQueue(queue)
	runner := worker.NewRunner(source, handlers, worker.RunnerConfig{
		NodeID: dc.FabricNodeID, AgentVersion: Version, MaxConcurrency: 1, State: state,
	})
	runner.WithStreamWriterFactory(worker.CreateAPIStreamWriterFactory(ctx, source))
	storagePermissions := func() *config.Permissions {
		p, err := config.LoadPermissionsStrict(stateDir)
		if err != nil {
			return &config.Permissions{}
		}
		return &config.Permissions{Files: p.Files, PasscodeHash: p.PasscodeHash}
	}
	collector := status.NewCollector(status.CollectorConfig{
		NodeName: dc.FabricNodeID, JobTypes: runner.SupportedJobTypes,
		PermissionsProvider: storagePermissions, StorageWorkspace: workspace,
	})
	publisher, err := heartbeat.NewAPIPublisher(heartbeat.APIPublisherConfig{
		Client: client, NodeID: dc.FabricNodeID, OrgID: dc.OrgID,
		AgentVersion: Version, MarkerDir: stateDir,
	}, collector)
	if err != nil {
		return err
	}
	publisher.SetPermissionsProvider(func() *heartbeat.PermissionState {
		return permissionsToHeartbeat(storagePermissions())
	})
	go func() {
		if err := publisher.Start(ctx); err != nil && !errors.Is(err, context.Canceled) {
			Log("storage heartbeat stopped: %v", err)
		}
	}()
	return runner.Run(ctx)
}

func init() {
	rootCmd.PersistentFlags().StringVar(&storageStateDirFlag, "storage-state-dir", "", "Existing data-volume directory holding storage profile state")
}
