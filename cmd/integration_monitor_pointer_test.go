package cmd

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/provisionedservice"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
)

func writeIntegrationNodeFixture(t *testing.T, nodeDir string, port int) string {
	t.Helper()
	if err := os.MkdirAll(nodeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	servicesDir := filepath.Join(nodeDir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "citadel.yaml"), []byte("services: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(whatsapp.ComposePath(servicesDir), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := whatsapp.SaveEnv(servicesDir, map[string]string{
		"BRIDGE_PORT":    fmt.Sprintf("%d", port),
		"TENANT_API_KEY": "tenant-key-1",
		"TENANT_ID":      "tenant-1",
	}); err != nil {
		t.Fatal(err)
	}
	return servicesDir
}

func registerWhatsAppFixture(t *testing.T, port int) {
	t.Helper()
	setProvisionedStateDir(t)
	if err := provisionedRegistry().Register(provisionedservice.Entry{
		Name:       whatsapp.ServiceName,
		Prefix:     whatsappGatewayPrefix,
		Port:       port,
		Capability: whatsappGatewayCapability,
	}); err != nil {
		t.Fatal(err)
	}
}

func stubWhatsAppBridgeRuntime(t *testing.T, state status.IntegrationRuntimeState) *atomic.Int32 {
	t.Helper()
	prevRuntime := whatsappBridgeRuntime
	whatsappBridgeRuntime = func(context.Context, string, string) status.IntegrationRuntimeState { return state }
	var restarts atomic.Int32
	prevRestart := whatsappRestartBridge
	whatsappRestartBridge = func(context.Context, string) error {
		restarts.Add(1)
		return nil
	}
	t.Cleanup(func() {
		whatsappBridgeRuntime = prevRuntime
		whatsappRestartBridge = prevRestart
	})
	return &restarts
}

// TestIntegrationDeclarationsSkipReservedPort pins that a bad registry entry
// cannot point a probe at this node's own status/control/gateway listener.
func TestIntegrationDeclarationsSkipReservedPort(t *testing.T) {
	t.Setenv("CITADEL_CONTROL_PORT", "19094")
	nodeDir := t.TempDir()
	t.Setenv("CITADEL_NODE_DIR", nodeDir)
	writeIntegrationNodeFixture(t, nodeDir, 19094)
	registerWhatsAppFixture(t, 19094)

	if decls := integrationDeclarations(); len(decls) != 0 {
		t.Fatalf("declarations = %+v, want the reserved control port skipped", decls)
	}
}

// TestIntegrationSelfHealSkipsStoppedBridge pins that an explicit `whatsapp
// down` (or a container that already exited) is not undone by self-heal.
func TestIntegrationSelfHealSkipsStoppedBridge(t *testing.T) {
	nodeDir := t.TempDir()
	t.Setenv("CITADEL_NODE_DIR", nodeDir)
	writeIntegrationNodeFixture(t, nodeDir, 19095)
	registerWhatsAppFixture(t, 19095)
	restarts := stubWhatsAppBridgeRuntime(t, status.IntegrationRuntimeStopped)

	decls := integrationDeclarations()
	if len(decls) != 1 {
		t.Fatalf("declarations = %+v, want one", decls)
	}
	if !decls[0].Managed || decls[0].Runtime == nil || decls[0].Restart == nil {
		t.Fatalf("declaration = %+v, want a managed bridge with running/restart hooks", decls[0])
	}
	m := status.NewIntegrationMonitor(status.IntegrationMonitorConfig{
		Declarations: func() []status.IntegrationDeclaration { return decls },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 6; i++ {
		m.RunOnce(context.Background())
	}
	if n := restarts.Load(); n != 0 {
		t.Fatalf("restart calls = %d, want 0 after an explicit stop", n)
	}
	if snap := m.Snapshot(); len(snap) != 1 || snap[0].RestartCount != 0 {
		t.Fatalf("snapshot = %+v, want no restart recorded", snap)
	}
}

// TestIntegrationCollectDoesNotCheckRunningOnHeartbeatPath pins that building
// the heartbeat block never invokes the container-running check synchronously.
// The running check may touch the container runtime (docker), so it must stay
// inside the monitor pass, not the Collect path.
func TestIntegrationCollectDoesNotCheckRunningOnHeartbeatPath(t *testing.T) {
	nodeDir := t.TempDir()
	t.Setenv("CITADEL_NODE_DIR", nodeDir)
	writeIntegrationNodeFixture(t, nodeDir, 19098)
	registerWhatsAppFixture(t, 19098)

	block := make(chan struct{})
	prevRuntime := whatsappBridgeRuntime
	whatsappBridgeRuntime = func(context.Context, string, string) status.IntegrationRuntimeState {
		<-block
		return status.IntegrationRuntimeRunning
	}
	prevRestart := whatsappRestartBridge
	whatsappRestartBridge = func(context.Context, string) error { return nil }
	t.Cleanup(func() {
		whatsappBridgeRuntime = prevRuntime
		whatsappRestartBridge = prevRestart
	})

	ctx, cancel := context.WithCancel(context.Background())
	holder := newWorkIntegrationMonitor(ctx)
	healthDone := make(chan struct{})
	t.Cleanup(func() {
		close(block)
		<-healthDone
		cancel()
		holder.wait()
	})
	go func() {
		defer close(healthDone)
		holder.health()
	}()

	select {
	case <-healthDone:
	case <-time.After(5 * time.Second):
		t.Fatal("health() blocked on the container-running check")
	}
}

// TestIntegrationCollectUnderPointerLockIsReadOnly pins that the heartbeat
// Collect path is non-blocking while the node pointer lock is held. The monitor
// must resolve the services dir read-only and must not call the create-capable
// findOrCreateManifest path.
func TestIntegrationCollectUnderPointerLockIsReadOnly(t *testing.T) {
	home := t.TempDir()
	useCmdFixtureHome(t, home)

	nodeDir := t.TempDir()
	writeIntegrationNodeFixture(t, nodeDir, 19096)
	if err := os.WriteFile(filepath.Join(platform.ConfigDir(), "config.yaml"),
		[]byte("node_config_dir: "+nodeDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	registerWhatsAppFixture(t, 19096)
	stubWhatsAppBridgeRuntime(t, status.IntegrationRuntimeRunning)

	ctx, cancel := context.WithCancel(context.Background())
	holder := newWorkIntegrationMonitor(ctx)
	t.Cleanup(func() {
		cancel()
		holder.wait()
	})

	locked := make(chan struct{})
	release := make(chan struct{})
	lockErr := make(chan error, 1)
	go func() {
		lockErr <- withNodePointerLock(filepath.Join(platform.ConfigDir(), "config.yaml"), func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	var releaseOnce atomic.Bool
	releaseLock := func() {
		if releaseOnce.CompareAndSwap(false, true) {
			close(release)
		}
	}
	t.Cleanup(releaseLock)

	collector := status.NewCollector(status.CollectorConfig{
		NodeName:     "test-node",
		Integrations: holder.health,
	})
	before := snapshotHomeTree(t, home)
	// The declaration emitted while the pointer lock is held must be the full
	// one, not a degraded one (default account, no key, unmanaged).
	decls := integrationDeclarations()
	if len(decls) != 1 {
		t.Fatalf("declarations under the lock = %+v, want one", decls)
	}
	d := decls[0]
	if d.Integration != "whatsapp" || d.AccountRef != "tenant-1" {
		t.Errorf("identity under the lock = %s/%s, want whatsapp/tenant-1 (not the default account)", d.Integration, d.AccountRef)
	}
	if d.APIKey != "tenant-key-1" {
		t.Errorf("api key under the lock = %q, want the provisioned tenant key", d.APIKey)
	}
	if d.BaseURL != "http://127.0.0.1:19096" {
		t.Errorf("base url under the lock = %q, want loopback 19096", d.BaseURL)
	}
	if !d.Managed || d.Runtime == nil || d.Restart == nil {
		t.Errorf("declaration under the lock = %+v, want a managed bridge with runtime and restart hooks", d)
	}
	collected := make(chan error, 1)
	go func() {
		_, err := collector.Collect()
		collected <- err
	}()
	select {
	case err := <-collected:
		if err != nil {
			t.Fatalf("Collect() error = %v", err)
		}
	case <-time.After(60 * time.Second):
		releaseLock()
		cancel()
		holder.wait()
		t.Fatal("Collect blocked while the node pointer lock was held")
	}
	if m := holderMonitor(holder); m == nil {
		t.Fatal("the declared integration did not start the monitor")
	}
	// The block the monitor publishes while the lock is still held carries the
	// same full declaration, so a degraded one fails here too.
	var got []status.IntegrationHealth
	deadline := time.Now().Add(30 * time.Second)
	for len(got) == 0 && time.Now().Before(deadline) {
		if got = holder.health(); len(got) == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if len(got) != 1 || got[0].Integration != "whatsapp" || got[0].AccountRef != "tenant-1" {
		t.Fatalf("health under the lock = %+v, want one whatsapp/tenant-1 entry", got)
	}
	if changes := diffHomeSnapshots(before, snapshotHomeTree(t, home)); len(changes) > 0 {
		t.Fatalf("Collect changed files under HOME: %s", strings.Join(changes, ", "))
	}
	releaseLock()
	if err := <-lockErr; err != nil {
		t.Fatalf("node pointer lock error = %v", err)
	}
}

// TestIntegrationCollectWithoutManifestDoesNotCreateFiles pins the no-node
// case: Collect emits no integrations and does not bootstrap a node skeleton.
func TestIntegrationCollectWithoutManifestDoesNotCreateFiles(t *testing.T) {
	home := t.TempDir()
	useCmdFixtureHome(t, home)
	registerWhatsAppFixture(t, 19097)

	ctx, cancel := context.WithCancel(context.Background())
	holder := newWorkIntegrationMonitor(ctx)
	t.Cleanup(func() {
		cancel()
		holder.wait()
	})

	before := snapshotHomeTree(t, home)
	collector := status.NewCollector(status.CollectorConfig{
		NodeName:     "test-node",
		Integrations: holder.health,
	})
	if _, err := collector.Collect(); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if m := holderMonitor(holder); m != nil {
		t.Fatal("monitor started although no node manifest exists")
	}
	if changes := diffHomeSnapshots(before, snapshotHomeTree(t, home)); len(changes) > 0 {
		t.Fatalf("Collect without a manifest changed files under HOME: %s", strings.Join(changes, ", "))
	}
}

func holderMonitor(w *workIntegrationMonitor) *status.IntegrationMonitor {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.m
}

func snapshotHomeTree(t *testing.T, home string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		if rel == "." || isIgnoredHomePath(rel) {
			return nil
		}
		if info.IsDir() {
			out[rel] = "dir"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = fmt.Sprintf("%d/%x", info.Size(), sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot HOME: %v", err)
	}
	return out
}

func isIgnoredHomePath(rel string) bool {
	rel = filepath.ToSlash(rel)
	return strings.Contains(rel, ".citadel-cli/config.yaml.pointer-safety") ||
		rel == ".citadel-cli/logs" ||
		strings.HasPrefix(rel, ".citadel-cli/logs/")
}

func diffHomeSnapshots(before, after map[string]string) []string {
	var changes []string
	for path, old := range before {
		if isIgnoredHomePath(path) {
			continue
		}
		if current, ok := after[path]; !ok {
			changes = append(changes, path+" removed")
		} else if current != old {
			changes = append(changes, path+" changed")
		}
	}
	for path := range after {
		if isIgnoredHomePath(path) {
			continue
		}
		if _, ok := before[path]; !ok {
			changes = append(changes, path+" created")
		}
	}
	sort.Strings(changes)
	return changes
}
