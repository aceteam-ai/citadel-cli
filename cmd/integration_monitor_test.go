package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/provisionedservice"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
)

// TestIntegrationDeclarationsReReadRegistryAndEnv pins the no-restart contract:
// declarations are rebuilt from the provisioned-service registry and the bridge
// env on every call, so a changed port or a rotated tenant key is visible on the
// next probe pass.
func TestIntegrationDeclarationsReReadRegistryAndEnv(t *testing.T) {
	setProvisionedStateDir(t)
	nodeDir := t.TempDir()
	t.Setenv("CITADEL_NODE_DIR", nodeDir)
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
		"BRIDGE_PORT":    "19091",
		"TENANT_API_KEY": "tenant-key-1",
		"TENANT_ID":      "tenant-1",
	}); err != nil {
		t.Fatal(err)
	}
	reg := provisionedRegistry()
	if err := reg.Register(provisionedservice.Entry{
		Name:       whatsapp.ServiceName,
		Prefix:     whatsappGatewayPrefix,
		Port:       19091,
		Capability: whatsappGatewayCapability,
	}); err != nil {
		t.Fatal(err)
	}

	decls := integrationDeclarations()
	if len(decls) != 1 {
		t.Fatalf("declarations = %+v, want one", decls)
	}
	d := decls[0]
	if d.Integration != "whatsapp" || d.AccountRef != "tenant-1" {
		t.Errorf("identity = %s/%s, want whatsapp/tenant-1", d.Integration, d.AccountRef)
	}
	if d.BaseURL != "http://127.0.0.1:19091" || d.APIKey != "tenant-key-1" {
		t.Errorf("target = %s key %q, want loopback 19091 with tenant-key-1", d.BaseURL, d.APIKey)
	}
	if !d.Managed || d.Restart == nil {
		t.Errorf("managed/restart = %v/%v, want a Citadel-managed bridge", d.Managed, d.Restart == nil)
	}

	// A rotated tenant key is visible without restarting the worker.
	if err := whatsapp.SaveEnv(servicesDir, map[string]string{
		"BRIDGE_PORT":    "19091",
		"TENANT_API_KEY": "tenant-key-2",
		"TENANT_ID":      "tenant-1",
	}); err != nil {
		t.Fatal(err)
	}
	decls = integrationDeclarations()
	if len(decls) != 1 || decls[0].APIKey != "tenant-key-2" {
		t.Fatalf("declarations after key rotation = %+v, want tenant-key-2", decls)
	}

	// A re-provisioned port is visible too.
	if err := reg.Register(provisionedservice.Entry{
		Name:       whatsapp.ServiceName,
		Prefix:     whatsappGatewayPrefix,
		Port:       19092,
		Capability: whatsappGatewayCapability,
	}); err != nil {
		t.Fatal(err)
	}
	decls = integrationDeclarations()
	if len(decls) != 1 || decls[0].BaseURL != "http://127.0.0.1:19092" {
		t.Fatalf("declarations after port change = %+v, want loopback 19092", decls)
	}

	// Removing the registry entry leaves nothing declared, so the monitor has no
	// block to report. The declarations path is read-only and never re-registers
	// a deployed bridge behind our back.
	if err := os.Remove(whatsapp.ComposePath(servicesDir)); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(whatsapp.ServiceName); err != nil {
		t.Fatal(err)
	}
	if decls := integrationDeclarations(); len(decls) != 0 {
		t.Fatalf("declarations after removal = %+v, want none", decls)
	}

	// With nothing declared, the provider returns no block and never builds a
	// monitor (and therefore never starts its goroutine).
	holder := newWorkIntegrationMonitor(context.Background())
	if got := holder.health(); got != nil {
		t.Fatalf("health with no declarations = %+v, want nil", got)
	}
	if holder.m != nil {
		t.Fatal("monitor was built with no declarations")
	}
}

// TestRestartWhatsAppBridgeOnlyRestartsService pins the self-heal safety
// property: the bridge is restarted in place, never torn down. `down` would
// remove the Postgres sidecar that holds the linked-session auth state.
func TestRestartWhatsAppBridgeOnlyRestartsService(t *testing.T) {
	var got []string
	prev := runBridgeCompose
	runBridgeCompose = func(_ context.Context, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return nil, nil
	}
	t.Cleanup(func() { runBridgeCompose = prev })

	if err := restartWhatsAppBridge(context.Background(), t.TempDir()); err != nil {
		t.Fatalf("restartWhatsAppBridge() error = %v", err)
	}
	joined := strings.Join(got, " ")
	if !strings.Contains(joined, "restart "+whatsapp.BridgeService) {
		t.Fatalf("compose args = %q, want restart %s", joined, whatsapp.BridgeService)
	}
	for _, forbidden := range []string{" down", " up", "--remove-orphans", " -v"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("compose args = %q contains %q; self-heal must not tear down state", joined, forbidden)
		}
	}
}

// TestIntegrationAccountRefFiltersTenantID pins that a control character or ANSI
// escape in TENANT_ID is filtered before the value reaches the heartbeat or any
// log line.
func TestIntegrationAccountRefFiltersTenantID(t *testing.T) {
	nodeDir := t.TempDir()
	t.Setenv("CITADEL_NODE_DIR", nodeDir)
	servicesDir := writeIntegrationNodeFixture(t, nodeDir, 19099)
	registerWhatsAppFixture(t, 19099)
	if err := whatsapp.SaveEnv(servicesDir, map[string]string{
		"BRIDGE_PORT":    "19099",
		"TENANT_API_KEY": "tenant-key-1",
		"TENANT_ID":      "tenant\x1b[31mred\x07-1",
	}); err != nil {
		t.Fatal(err)
	}

	decls := integrationDeclarations()
	if len(decls) != 1 {
		t.Fatalf("declarations = %+v, want one", decls)
	}
	if got := decls[0].AccountRef; got != "tenant31mred-1" {
		t.Errorf("account_ref = %q, want unsafe bytes filtered", got)
	}
	for _, bad := range []string{"\x1b", "\x07", "["} {
		if strings.Contains(decls[0].AccountRef, bad) {
			t.Errorf("account_ref %q still contains %q", decls[0].AccountRef, bad)
		}
	}
}

// TestContainerRunningTimesOutOnHungDocker pins that the inspect call is bounded
// so a hung Docker daemon cannot freeze the monitor.
func TestContainerRunningTimesOutOnHungDocker(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "docker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")

	prev := containerInspectTimeout
	containerInspectTimeout = 100 * time.Millisecond
	t.Cleanup(func() { containerInspectTimeout = prev })

	start := time.Now()
	if containerRunning("hung-container") {
		t.Fatal("containerRunning() = true for a hung inspect, want false")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("containerRunning took %s, want the inspect bounded by the timeout", elapsed)
	}
}

func stubBridgeObservation(t *testing.T, fn func(context.Context, string) (bridgeContainerObservation, error)) {
	t.Helper()
	prev := observeBridgeContainer
	observeBridgeContainer = fn
	t.Cleanup(func() { observeBridgeContainer = prev })
}

func writeBridgeManifest(t *testing.T, servicesDir, body string) {
	t.Helper()
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(servicesDir), "citadel.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBridgeRuntimeStateSeparatesOperatorStopFromCrash pins the split the
// self-heal depends on: the durable desired_status marker or an explicit down
// (no container left) is an operator stop that stays down, an exited container
// with no marker is a crash that is restarted, and a runtime-check error is
// unknown rather than a stop.
func TestBridgeRuntimeStateSeparatesOperatorStopFromCrash(t *testing.T) {
	const stoppedManifest = "services:\n  - name: whatsapp-bridge\n    desired_status: stopped\n"
	const runningManifest = "services:\n  - name: whatsapp-bridge\n"
	tests := []struct {
		name     string
		manifest string
		obs      bridgeContainerObservation
		err      error
		want     status.IntegrationRuntimeState
	}{
		{"marker wins over an exited container", stoppedManifest, bridgeContainerObservation{Exists: true, State: "exited"}, nil, status.IntegrationRuntimeStopped},
		{"explicit down removed the container", runningManifest, bridgeContainerObservation{}, nil, status.IntegrationRuntimeStopped},
		{"exited with no marker is a crash", runningManifest, bridgeContainerObservation{Exists: true, State: "exited"}, nil, status.IntegrationRuntimeCrashed},
		{"dead with no manifest entry is a crash", "services: []\n", bridgeContainerObservation{Exists: true, State: "dead"}, nil, status.IntegrationRuntimeCrashed},
		{"created with no marker is a failed start", runningManifest, bridgeContainerObservation{Exists: true, State: "created"}, nil, status.IntegrationRuntimeCrashed},
		{"created with the marker stays stopped", stoppedManifest, bridgeContainerObservation{Exists: true, State: "created"}, nil, status.IntegrationRuntimeStopped},
		{"paused is an operator action", runningManifest, bridgeContainerObservation{Exists: true, State: "paused"}, nil, status.IntegrationRuntimeStopped},
		{"running", runningManifest, bridgeContainerObservation{Exists: true, State: "running"}, nil, status.IntegrationRuntimeRunning},
		{"runtime error is unknown, not a stop", runningManifest, bridgeContainerObservation{}, errors.New("docker unavailable"), status.IntegrationRuntimeUnknown},
		{"unrecognised state is unknown", runningManifest, bridgeContainerObservation{Exists: true, State: "weird"}, nil, status.IntegrationRuntimeUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			servicesDir := filepath.Join(t.TempDir(), "services")
			writeBridgeManifest(t, servicesDir, tc.manifest)
			stubBridgeObservation(t, func(context.Context, string) (bridgeContainerObservation, error) {
				return tc.obs, tc.err
			})
			if got := bridgeRuntimeState(context.Background(), "proj", servicesDir); got != tc.want {
				t.Fatalf("bridgeRuntimeState() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBridgeRuntimeStateUsesCallerContext pins that the runtime check runs under
// the context the monitor pass hands it, so shutdown cancels the compose and
// inspect calls instead of waiting them out.
func TestBridgeRuntimeStateUsesCallerContext(t *testing.T) {
	servicesDir := filepath.Join(t.TempDir(), "services")
	writeBridgeManifest(t, servicesDir, "services: []\n")
	var seen context.Context
	stubBridgeObservation(t, func(ctx context.Context, _ string) (bridgeContainerObservation, error) {
		seen = ctx
		return bridgeContainerObservation{Exists: true, State: "running"}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	bridgeRuntimeState(ctx, "proj", servicesDir)
	if seen == nil {
		t.Fatal("the runtime check was not consulted")
	}
	cancel()
	if seen.Err() == nil {
		t.Fatal("the observation context is not derived from the caller's context")
	}
}

// TestBridgeContainerRunningCancelsWithCaller pins that bridgeContainerRunning
// derives its deadline from the caller: a cancelled caller returns at once
// instead of waiting out a hung container runtime.
func TestBridgeContainerRunningCancelsWithCaller(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "docker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if bridgeContainerRunning(ctx, "proj") {
		t.Fatal("bridgeContainerRunning() = true for a hung runtime, want false")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("bridgeContainerRunning took %s after the caller was cancelled, want it to return promptly", elapsed)
	}
}

// fakeBridgeDocker installs a docker script that logs every argv line to the
// returned file. `compose ... ps` prints composeOut; `inspect` prints the
// content of <dir>/inspect-<last arg>, or exits 1 when there is none.
func fakeBridgeDocker(t *testing.T, composeOut string, inspect map[string]string) (argvLog string) {
	t.Helper()
	dir := t.TempDir()
	argvLog = filepath.Join(dir, "argv.log")
	if err := os.WriteFile(filepath.Join(dir, "ps.out"), []byte(composeOut), 0o644); err != nil {
		t.Fatal(err)
	}
	for id, out := range inspect {
		if err := os.WriteFile(filepath.Join(dir, "inspect-"+id), []byte(out+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> '" + argvLog + "'\n" +
		"for a; do last=$a; done\n" +
		"case \"$1\" in\n" +
		"compose) cat '" + dir + "/ps.out';;\n" +
		"inspect) cat \"" + dir + "/inspect-$last\" 2>/dev/null || exit 1;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")
	return argvLog
}

func readArgvLog(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

const (
	bridgeIDA = "aaaaaaaaaaaa1111"
	bridgeIDB = "bbbbbbbbbbbb2222"
)

// TestObserveBridgeContainerListsStoppedContainers pins the `-a` flag on the
// bridge ps call. Without it a crashed (exited) bridge is not listed, so every
// crash would read as an explicit down.
func TestObserveBridgeContainerListsStoppedContainers(t *testing.T) {
	log := fakeBridgeDocker(t, bridgeIDA+"\n", map[string]string{bridgeIDA: "exited|"})
	obs, err := observeBridgeContainerState(context.Background(), "proj")
	if err != nil {
		t.Fatal(err)
	}
	lines := readArgvLog(t, log)
	want := "compose -p proj ps -a -q " + whatsapp.BridgeService
	if lines[0] != want {
		t.Fatalf("ps argv = %q, want %q", lines[0], want)
	}
	if !obs.Exists || obs.State != "exited" {
		t.Fatalf("observation = %+v, want an exited container", obs)
	}
}

// TestObserveBridgeContainerChoosesRunningOverLeftover pins that a leftover
// exited container beside the running bridge does not read as a crash, in
// either listing order, and that a one-off container is never the bridge.
func TestObserveBridgeContainerChoosesRunningOverLeftover(t *testing.T) {
	tests := []struct {
		name    string
		ps      string
		inspect map[string]string
		want    bridgeContainerObservation
	}{
		{"leftover first", bridgeIDB + "\n" + bridgeIDA + "\n",
			map[string]string{bridgeIDA: "running|False", bridgeIDB: "exited|True"},
			bridgeContainerObservation{Exists: true, State: "running"}},
		{"running first", bridgeIDA + "\n" + bridgeIDB + "\n",
			map[string]string{bridgeIDA: "running|", bridgeIDB: "exited|True"},
			bridgeContainerObservation{Exists: true, State: "running"}},
		{"unlabelled leftover exited, running replica wins", bridgeIDB + "\n" + bridgeIDA + "\n",
			map[string]string{bridgeIDA: "running|", bridgeIDB: "exited|"},
			bridgeContainerObservation{Exists: true, State: "running"}},
		{"only a one-off exists", bridgeIDB + "\n",
			map[string]string{bridgeIDB: "exited|True"},
			bridgeContainerObservation{}},
		{"real exited bridge beside a running one-off", bridgeIDA + "\n" + bridgeIDB + "\n",
			map[string]string{bridgeIDA: "exited|False", bridgeIDB: "running|True"},
			bridgeContainerObservation{Exists: true, State: "exited"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeBridgeDocker(t, tc.ps, tc.inspect)
			got, err := observeBridgeContainerState(context.Background(), "proj")
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("observation = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestObserveBridgeContainerRefusesNonHexID pins the guard on the id handed to
// inspect: an id that could be read as a flag never reaches the engine.
func TestObserveBridgeContainerRefusesNonHexID(t *testing.T) {
	for _, id := range []string{"--format=x", "-aaaaaaaaaaaa", "ABCDEF123456", "aaaaaaaaaaa", "aaaaaaaaaaaa; ls", strings.Repeat("a", 65)} {
		t.Run(id, func(t *testing.T) {
			log := fakeBridgeDocker(t, id+"\n", nil)
			if _, err := observeBridgeContainerState(context.Background(), "proj"); err == nil {
				t.Fatal("want an error for a non-hex container id")
			}
			for _, line := range readArgvLog(t, log) {
				if strings.HasPrefix(line, "inspect") {
					t.Fatalf("inspect was run with a bad id: %q", line)
				}
			}
		})
	}
}

func TestValidContainerID(t *testing.T) {
	for id, want := range map[string]bool{
		"0123456789ab":          true,
		strings.Repeat("f", 64): true,
		"":                      false,
		"-0123456789a":          false,
		"0123456789ag":          false,
		"0123456789a":           false,
		strings.Repeat("a", 65): false,
		"my-bridge-container":   false,
	} {
		if got := validContainerID(id); got != want {
			t.Errorf("validContainerID(%q) = %v, want %v", id, got, want)
		}
	}
}

// inspectLines returns the argv lines of the log that ran `inspect`.
func inspectLines(t *testing.T, log string) []string {
	t.Helper()
	var out []string
	for _, line := range readArgvLog(t, log) {
		if strings.HasPrefix(line, "inspect") {
			out = append(out, line)
		}
	}
	return out
}

var badContainerIDs = []string{"--format=x", "-aaaaaaaaaaaa", "ABCDEF123456", "aaaaaaaaaaa", "aaaaaaaaaaaa; ls", strings.Repeat("a", 65)}

// TestBridgeContainerRunningRefusesBadID pins the guard on the id
// bridgeContainerRunning hands to inspect, and the `--` before a good one.
func TestBridgeContainerRunningRefusesBadID(t *testing.T) {
	for _, id := range badContainerIDs {
		t.Run(id, func(t *testing.T) {
			log := fakeBridgeDocker(t, id+"\n", map[string]string{id: "running"})
			if bridgeContainerRunning(context.Background(), "proj") {
				t.Fatal("bridgeContainerRunning() = true for a bad container id")
			}
			if got := inspectLines(t, log); len(got) != 0 {
				t.Fatalf("inspect was run with a bad id: %q", got)
			}
		})
	}
	log := fakeBridgeDocker(t, bridgeIDA+"\n", map[string]string{bridgeIDA: "running"})
	if !bridgeContainerRunning(context.Background(), "proj") {
		t.Fatal("bridgeContainerRunning() = false for a running container with a good id")
	}
	want := "inspect --format {{.State.Status}} -- " + bridgeIDA
	if got := inspectLines(t, log); len(got) != 1 || got[0] != want {
		t.Fatalf("inspect argv = %q, want [%q]", got, want)
	}
}

// TestBridgeImageIDRefusesBadID pins the guard on the id bridgeImageIDForProject
// hands to inspect, and the `--` before a good one.
func TestBridgeImageIDRefusesBadID(t *testing.T) {
	for _, id := range badContainerIDs {
		t.Run(id, func(t *testing.T) {
			log := fakeBridgeDocker(t, id+"\n", map[string]string{id: "sha256:img"})
			if got := bridgeImageIDForProject("proj"); got != "" {
				t.Fatalf("bridgeImageIDForProject() = %q for a bad container id, want empty", got)
			}
			if got := inspectLines(t, log); len(got) != 0 {
				t.Fatalf("inspect was run with a bad id: %q", got)
			}
		})
	}
	log := fakeBridgeDocker(t, bridgeIDA+"\n", map[string]string{bridgeIDA: "sha256:img"})
	if got := bridgeImageIDForProject("proj"); got != "sha256:img" {
		t.Fatalf("bridgeImageIDForProject() = %q, want sha256:img", got)
	}
	want := "inspect --format {{.Image}} -- " + bridgeIDA
	if got := inspectLines(t, log); len(got) != 1 || got[0] != want {
		t.Fatalf("inspect argv = %q, want [%q]", got, want)
	}
}

// TestObserveBridgeContainerSeparatesOptionsFromID pins the `--` before the id
// in the monitor's inspect call.
func TestObserveBridgeContainerSeparatesOptionsFromID(t *testing.T) {
	log := fakeBridgeDocker(t, bridgeIDA+"\n", map[string]string{bridgeIDA: "running|"})
	if _, err := observeBridgeContainerState(context.Background(), "proj"); err != nil {
		t.Fatal(err)
	}
	got := inspectLines(t, log)
	if len(got) != 1 || !strings.HasSuffix(got[0], " -- "+bridgeIDA) {
		t.Fatalf("inspect argv = %q, want it to end with \" -- %s\"", got, bridgeIDA)
	}
}

// TestObserveBridgeContainerCapsInspectedIDs pins the bound on how many listed
// containers are inspected: the cap itself is inspected, one more is refused
// before any inspect runs.
func TestObserveBridgeContainerCapsInspectedIDs(t *testing.T) {
	ids := func(n int) (string, map[string]string) {
		var ps strings.Builder
		inspect := map[string]string{}
		for i := 1; i <= n; i++ {
			id := fmt.Sprintf("%012x", i)
			ps.WriteString(id + "\n")
			inspect[id] = "exited|"
		}
		return ps.String(), inspect
	}

	ps, inspect := ids(maxInspectedBridgeContainers)
	log := fakeBridgeDocker(t, ps, inspect)
	if _, err := observeBridgeContainerState(context.Background(), "proj"); err != nil {
		t.Fatalf("at the cap: %v", err)
	}
	if got := len(inspectLines(t, log)); got != maxInspectedBridgeContainers {
		t.Fatalf("inspected %d containers, want %d", got, maxInspectedBridgeContainers)
	}

	ps, inspect = ids(maxInspectedBridgeContainers + 1)
	log = fakeBridgeDocker(t, ps, inspect)
	if _, err := observeBridgeContainerState(context.Background(), "proj"); err == nil {
		t.Fatal("want an error when more containers are listed than the cap")
	}
	if got := inspectLines(t, log); len(got) != 0 {
		t.Fatalf("inspect ran %d times past the cap: %q", len(got), got)
	}
}

// TestComposeServiceContainerRunningValidatesID pins that the `ps -q` line from
// the module health seam goes through validContainerID before inspect.
func TestComposeServiceContainerRunningValidatesID(t *testing.T) {
	for _, id := range badContainerIDs {
		t.Run(id, func(t *testing.T) {
			log := fakeBridgeDocker(t, id+"\n", map[string]string{id: "running"})
			if composeServiceContainerRunning("proj", "svc") {
				t.Fatal("composeServiceContainerRunning() = true for a bad container id")
			}
			if got := inspectLines(t, log); len(got) != 0 {
				t.Fatalf("inspect was run with a bad id: %q", got)
			}
		})
	}
	fakeBridgeDocker(t, bridgeIDA+"\n", map[string]string{bridgeIDA: "running"})
	if !composeServiceContainerRunning("proj", "svc") {
		t.Fatal("composeServiceContainerRunning() = false for a running container with a good id")
	}
}
