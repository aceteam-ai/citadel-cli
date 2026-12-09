// cmd/expose_ops_test.go
//
// Tests for the expose-custody funnel (issue #944): the node-owned epoch
// high-water rule and the concurrency mutex that protects it. See
// docs/design-expose-custody.md §5.3/§5.4.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func TestExposeOpsRefusesOwnServerPortsForEveryVisibility(t *testing.T) {
	gw := setupExposeOpsTest(t)
	setProvisionedServiceGateway(gw, 19443, true, "", 18080)
	oldStatus := workStatusPort
	workStatusPort = 18080
	t.Cleanup(func() { workStatusPort = oldStatus })
	t.Setenv("CITADEL_CONTROL_PORT", "18444")

	for _, visibility := range []string{"private", "org", "link"} {
		for _, port := range []int{18080, 18444, 19443} {
			name := fmt.Sprintf("%s-%d", visibility, port)
			_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
				Name: name, Port: port, Visibility: visibility,
			})
			if !errors.Is(err, errOwnServerTarget) {
				t.Errorf("%s port %d: error = %v, want own-server refusal", visibility, port, err)
			}
			if _, ok := gw.ExposureEpoch(name); ok {
				t.Errorf("%s port %d wired a live exposure", visibility, port)
			}
			if rec := config.FindExposure(platform.ConfigDir(), name); rec != nil {
				t.Errorf("%s port %d persisted a record: %+v", visibility, port, rec)
			}
			if got := config.ExposeEpochHighWater(platform.ConfigDir(), name); got != 0 {
				t.Errorf("%s port %d advanced epoch to %d", visibility, port, got)
			}
		}
	}
}

func TestPlatformExposeOwnTargetLeavesEpochAndRouteUnchanged(t *testing.T) {
	gw := setupExposeOpsTest(t)
	setProvisionedServiceGateway(gw, 19443, true, "", 18080)
	oldStatus := workStatusPort
	workStatusPort = 18080
	t.Cleanup(func() { workStatusPort = oldStatus })
	t.Setenv("CITADEL_CONTROL_PORT", "18444")

	for _, tc := range []struct {
		name   string
		port   int
		target string
	}{
		{"status-port", 18080, ""},
		{"control-port", 18444, ""},
		{"gateway-port", 19443, ""},
		{"forward-status", 9000, "127.0.0.1:18080"},
		{"forward-control", 9000, "127.0.0.1:18444"},
		{"forward-gateway", 9000, "127.0.0.1:19443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := config.SaveExposeEpochHighWater(platform.ConfigDir(), tc.name, 7); err != nil {
				t.Fatal(err)
			}
			if err := gw.Expose(tc.name, "127.0.0.1:5000", &gateway.ExposePolicy{
				Visibility: gateway.VisibilityOrg, TokenEpoch: 6,
			}); err != nil {
				t.Fatal(err)
			}
			_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
				Name: tc.name, Port: tc.port, Visibility: "platform",
				ForwardTarget: tc.target, Rotate: true,
			})
			if !errors.Is(err, errOwnServerTarget) {
				t.Fatalf("error = %v, want own-server refusal", err)
			}
			if got := config.ExposeEpochHighWater(platform.ConfigDir(), tc.name); got != 7 {
				t.Errorf("rejected request changed epoch from 7 to %d", got)
			}
			if epoch, ok := gw.ExposureEpoch(tc.name); !ok || epoch != 6 {
				t.Errorf("rejected request changed live route epoch: %d, %t", epoch, ok)
			}
			if platformExposures[tc.name] != nil {
				t.Error("rejected request started a platform listener")
			}
			if rec := config.FindExposure(platform.ConfigDir(), tc.name); rec != nil {
				t.Errorf("rejected request persisted a record: %+v", rec)
			}
		})
	}
}

func TestPlatformRotateRefusalPreservesEpochAndRoute(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"allowlist", "allowlist"},
		{"collision", "already bound"},
		{"bind", "bind failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := setupExposeOpsTest(t)
			platformTestSeams(t, nil)
			ops := liveExposeOps{}
			const name = "service"
			const oldEpoch = 7
			if err := config.SaveExposeEpochHighWater(platform.ConfigDir(), name, oldEpoch); err != nil {
				t.Fatal(err)
			}
			oldRecord := config.ExposureRecord{Name: name, Port: 5000, Visibility: "org", TokenEpoch: oldEpoch}
			if err := config.SaveExposure(platform.ConfigDir(), oldRecord); err != nil {
				t.Fatal(err)
			}
			if err := gw.Expose(name, "127.0.0.1:5000", &gateway.ExposePolicy{
				Visibility: gateway.VisibilityOrg, TokenEpoch: oldEpoch,
			}); err != nil {
				t.Fatal(err)
			}
			originalListen := platformListenVPN
			switch tc.name {
			case "allowlist":
				if err := os.WriteFile(filepath.Join(platformConfigDir(), "platform-exposure.json"), []byte(`{"allowed_logins":`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "collision":
				if _, err := ops.Expose(context.Background(), worker.ExposeRequest{Name: "occupant", Port: 9010, Visibility: "platform"}); err != nil {
					t.Fatal(err)
				}
			case "bind":
				platformListenVPN = func(_, _ string) (net.Listener, string, error) {
					return nil, "", errors.New("permission denied")
				}
			}
			listenerCount := len(platformExposures)
			request := worker.ExposeRequest{Name: name, Port: 9010, Visibility: "platform", Rotate: true}
			if _, err := ops.Expose(context.Background(), request); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal error = %v, want %q", err, tc.want)
			}
			if got := config.ExposeEpochHighWater(platform.ConfigDir(), name); got != oldEpoch {
				t.Errorf("refusal advanced epoch to %d", got)
			}
			if rec := config.FindExposure(platform.ConfigDir(), name); rec == nil || rec.TokenEpoch != oldEpoch || rec.Port != 5000 || rec.Visibility != "org" {
				t.Errorf("refusal changed saved route: %+v", rec)
			}
			if epoch, ok := gw.ExposureEpoch(name); !ok || epoch != oldEpoch {
				t.Errorf("refusal changed live route epoch: %d, %t", epoch, ok)
			}
			if len(platformExposures) != listenerCount || platformExposures[name] != nil {
				t.Error("refusal changed platform relay state")
			}
			switch tc.name {
			case "allowlist":
				if err := os.Remove(filepath.Join(platformConfigDir(), "platform-exposure.json")); err != nil {
					t.Fatal(err)
				}
			case "collision":
				stopPlatformExposure("occupant")
			case "bind":
				platformListenVPN = originalListen
			}
			res, err := ops.Expose(context.Background(), request)
			if err != nil || res.Epoch != oldEpoch+1 {
				t.Fatalf("successful rotation = %+v, error = %v", res, err)
			}
			if got := config.ExposeEpochHighWater(platform.ConfigDir(), name); got != oldEpoch+1 {
				t.Errorf("successful rotation settled epoch %d, want %d", got, oldEpoch+1)
			}
			if rec := config.FindExposure(platform.ConfigDir(), name); rec == nil || rec.TokenEpoch != oldEpoch+1 || rec.Visibility != "platform" {
				t.Errorf("successful rotation saved route = %+v", rec)
			}
			if _, ok := gw.ExposureEpoch(name); ok || platformExposures[name] == nil {
				t.Error("successful rotation did not replace the gateway route with a platform relay")
			}
		})
	}
}

// seedDirExposureState seeds a durable AND live directory-source exposure at
// oldEpoch, so a refused re-expose can be compared against a known prior state.
func seedDirExposureState(t *testing.T, gw *gateway.Server, name, root string, oldEpoch int) {
	t.Helper()
	if err := config.SaveExposeEpochHighWater(platform.ConfigDir(), name, oldEpoch); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveExposure(platform.ConfigDir(), config.ExposureRecord{
		Name: name, Path: root, Visibility: "org", TokenEpoch: oldEpoch,
	}); err != nil {
		t.Fatal(err)
	}
	if err := gw.ExposeDir(name, root, &gateway.ExposePolicy{
		Visibility: gateway.VisibilityOrg, TokenEpoch: oldEpoch,
	}); err != nil {
		t.Fatal(err)
	}
}

// seedProxyExposureState seeds a durable AND live port-source exposure at
// oldEpoch.
func seedProxyExposureState(t *testing.T, gw *gateway.Server, name string, oldEpoch int) {
	t.Helper()
	if err := config.SaveExposeEpochHighWater(platform.ConfigDir(), name, oldEpoch); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveExposure(platform.ConfigDir(), config.ExposureRecord{
		Name: name, Port: 5000, Visibility: "org", TokenEpoch: oldEpoch,
	}); err != nil {
		t.Fatal(err)
	}
	if err := gw.Expose(name, "127.0.0.1:5000", &gateway.ExposePolicy{
		Visibility: gateway.VisibilityOrg, TokenEpoch: oldEpoch,
	}); err != nil {
		t.Fatal(err)
	}
}

// assertExposeRefusalPreserved pins the issue #2125 invariant: a refused
// non-platform exposure leaves the durable high-water mark, the saved exposure
// and the live route at their prior values.
func assertExposeRefusalPreserved(t *testing.T, gw *gateway.Server, want config.ExposureRecord) {
	t.Helper()
	dir := platform.ConfigDir()
	if got := config.ExposeEpochHighWater(dir, want.Name); got != want.TokenEpoch {
		t.Errorf("refusal changed epoch high-water: got %d, want %d", got, want.TokenEpoch)
	}
	got := config.FindExposure(dir, want.Name)
	if got == nil {
		t.Fatalf("refusal removed the saved exposure for %q", want.Name)
	}
	if got.TokenEpoch != want.TokenEpoch || got.Port != want.Port || got.Path != want.Path || got.Visibility != want.Visibility {
		t.Errorf("refusal changed saved exposure: got %+v, want %+v", *got, want)
	}
	if epoch, ok := gw.ExposureEpoch(want.Name); !ok || epoch != want.TokenEpoch {
		t.Errorf("refusal changed live route: epoch = %d (live=%t), want %d", epoch, ok, want.TokenEpoch)
	}
}

// TestNonPlatformRotateRefusedInvalidPathPreservesEpochAndRoute covers the
// jobs.ValidatePath refusal: a directory path that escapes the workspace must
// not advance the epoch ledger before it is known to be programmable.
func TestNonPlatformRotateRefusedInvalidPathPreservesEpochAndRoute(t *testing.T) {
	gw := setupExposeOpsTest(t)
	workspace := t.TempDir()
	prevWorkspace := workWorkspaceDir
	workWorkspaceDir = workspace
	t.Cleanup(func() { workWorkspaceDir = prevWorkspace })

	const name = "files"
	const oldEpoch = 7
	seededRoot := filepath.Join(workspace, "seeded")
	if err := os.MkdirAll(seededRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	seedDirExposureState(t, gw, name, seededRoot, oldEpoch)

	outside := t.TempDir()
	_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Path: outside, Visibility: "org", Rotate: true,
	})
	if err == nil || !strings.Contains(err.Error(), "outside workspace") {
		t.Fatalf("refusal error = %v, want a workspace-escape refusal", err)
	}
	assertExposeRefusalPreserved(t, gw, config.ExposureRecord{
		Name: name, Path: seededRoot, Visibility: "org", TokenEpoch: oldEpoch,
	})

	// The same request against a valid path still rotates and persists the
	// effective epoch, so the refusal above did not permanently wedge the name.
	freshRoot := filepath.Join(workspace, "fresh")
	if err := os.MkdirAll(freshRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Path: freshRoot, Visibility: "org", Rotate: true,
	})
	if err != nil || res.Epoch != oldEpoch+1 {
		t.Fatalf("successful rotation = %+v, error = %v", res, err)
	}
	if got := config.ExposeEpochHighWater(platform.ConfigDir(), name); got != oldEpoch+1 {
		t.Errorf("high-water after successful rotation = %d, want %d", got, oldEpoch+1)
	}
	if rec := config.FindExposure(platform.ConfigDir(), name); rec == nil || rec.TokenEpoch != oldEpoch+1 || rec.Path != filepath.Clean(freshRoot) {
		t.Errorf("saved exposure after successful rotation = %+v", rec)
	}
	if epoch, ok := gw.ExposureEpoch(name); !ok || epoch != oldEpoch+1 {
		t.Errorf("live epoch after successful rotation = %d (live=%t), want %d", epoch, ok, oldEpoch+1)
	}
}

// TestNonPlatformRotateRefusedDirectoryExposeErrorPreservesEpochAndRoute
// covers an ExposeDir refusal: the path passes ValidatePath (it exists inside
// the workspace) but is not an existing directory, so the gateway rejects it.
func TestNonPlatformRotateRefusedDirectoryExposeErrorPreservesEpochAndRoute(t *testing.T) {
	gw := setupExposeOpsTest(t)
	workspace := t.TempDir()
	prevWorkspace := workWorkspaceDir
	workWorkspaceDir = workspace
	t.Cleanup(func() { workWorkspaceDir = prevWorkspace })

	const name = "files"
	const oldEpoch = 7
	seededRoot := filepath.Join(workspace, "seeded")
	if err := os.MkdirAll(seededRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	seedDirExposureState(t, gw, name, seededRoot, oldEpoch)

	filePath := filepath.Join(workspace, "notes.txt")
	if err := os.WriteFile(filePath, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Path: filePath, Visibility: "org", Rotate: true,
	})
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("refusal error = %v, want a not-a-directory refusal", err)
	}
	assertExposeRefusalPreserved(t, gw, config.ExposureRecord{
		Name: name, Path: seededRoot, Visibility: "org", TokenEpoch: oldEpoch,
	})

	freshRoot := filepath.Join(workspace, "fresh")
	if err := os.MkdirAll(freshRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Path: freshRoot, Visibility: "org", Rotate: true,
	})
	if err != nil || res.Epoch != oldEpoch+1 {
		t.Fatalf("successful rotation = %+v, error = %v", res, err)
	}
	if got := config.ExposeEpochHighWater(platform.ConfigDir(), name); got != oldEpoch+1 {
		t.Errorf("high-water after successful rotation = %d, want %d", got, oldEpoch+1)
	}
	if rec := config.FindExposure(platform.ConfigDir(), name); rec == nil || rec.TokenEpoch != oldEpoch+1 || rec.Path != filepath.Clean(freshRoot) {
		t.Errorf("saved exposure after successful rotation = %+v", rec)
	}
	if epoch, ok := gw.ExposureEpoch(name); !ok || epoch != oldEpoch+1 {
		t.Errorf("live epoch after successful rotation = %d (live=%t), want %d", epoch, ok, oldEpoch+1)
	}
}

// TestNonPlatformRotateRefusedDirectoryToPortPreservesEpochAndRoute covers the
// production refusal: a name exposed as a directory cannot be re-exposed as a
// port. The gateway's cross-source guard rejects the port Expose, so the
// durable epoch, saved record and live route must all stay on the directory
// exposure.
func TestNonPlatformRotateRefusedDirectoryToPortPreservesEpochAndRoute(t *testing.T) {
	gw := setupExposeOpsTest(t)
	workspace := t.TempDir()
	prevWorkspace := workWorkspaceDir
	workWorkspaceDir = workspace
	t.Cleanup(func() { workWorkspaceDir = prevWorkspace })

	const name = "files"
	const oldEpoch = 7
	seededRoot := filepath.Join(workspace, "seeded")
	if err := os.MkdirAll(seededRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	seedDirExposureState(t, gw, name, seededRoot, oldEpoch)

	_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Port: 9010, Visibility: "org", Rotate: true,
	})
	if err == nil || !strings.Contains(err.Error(), "already registered as a directory source") {
		t.Fatalf("refusal error = %v, want a directory-to-port refusal", err)
	}
	assertExposeRefusalPreserved(t, gw, config.ExposureRecord{
		Name: name, Path: seededRoot, Visibility: "org", TokenEpoch: oldEpoch,
	})

	// A directory rotation still succeeds at the next epoch, so the refusal did
	// not permanently wedge the name.
	freshRoot := filepath.Join(workspace, "fresh")
	if err := os.MkdirAll(freshRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Path: freshRoot, Visibility: "org", Rotate: true,
	})
	if err != nil || res.Epoch != oldEpoch+1 {
		t.Fatalf("successful rotation = %+v, error = %v", res, err)
	}
	if got := config.ExposeEpochHighWater(platform.ConfigDir(), name); got != oldEpoch+1 {
		t.Errorf("high-water after successful rotation = %d, want %d", got, oldEpoch+1)
	}
	if rec := config.FindExposure(platform.ConfigDir(), name); rec == nil || rec.TokenEpoch != oldEpoch+1 || rec.Path != filepath.Clean(freshRoot) {
		t.Errorf("saved exposure after successful rotation = %+v", rec)
	}
	if epoch, ok := gw.ExposureEpoch(name); !ok || epoch != oldEpoch+1 {
		t.Errorf("live epoch after successful rotation = %d (live=%t), want %d", epoch, ok, oldEpoch+1)
	}
}

// TestNonPlatformRotateRefusedGatewayExposeErrorPreservesEpochAndRoute covers
// a refusal from the gateway itself (here an invalid visibility). The
// EXPOSE_SET job parser rejects an invalid visibility before dispatch, but the
// local /agent/expose control path still reaches liveExposeOps.Expose with it,
// so the gateway refusal must also leave the epoch ledger and live route
// unchanged.
func TestNonPlatformRotateRefusedGatewayExposeErrorPreservesEpochAndRoute(t *testing.T) {
	gw := setupExposeOpsTest(t)

	const name = "stream"
	const oldEpoch = 7
	seedProxyExposureState(t, gw, name, oldEpoch)

	_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Port: 9010, Visibility: "bogus", Rotate: true,
	})
	if err == nil || !strings.Contains(err.Error(), "valid visibility") {
		t.Fatalf("refusal error = %v, want a visibility refusal from the gateway", err)
	}
	assertExposeRefusalPreserved(t, gw, config.ExposureRecord{
		Name: name, Port: 5000, Visibility: "org", TokenEpoch: oldEpoch,
	})

	res, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: name, Port: 9010, Visibility: "org", Rotate: true,
	})
	if err != nil || res.Epoch != oldEpoch+1 {
		t.Fatalf("successful rotation = %+v, error = %v", res, err)
	}
	if got := config.ExposeEpochHighWater(platform.ConfigDir(), name); got != oldEpoch+1 {
		t.Errorf("high-water after successful rotation = %d, want %d", got, oldEpoch+1)
	}
	if rec := config.FindExposure(platform.ConfigDir(), name); rec == nil || rec.TokenEpoch != oldEpoch+1 || rec.Port != 9010 {
		t.Errorf("saved exposure after successful rotation = %+v", rec)
	}
	if epoch, ok := gw.ExposureEpoch(name); !ok || epoch != oldEpoch+1 {
		t.Errorf("live epoch after successful rotation = %d (live=%t), want %d", epoch, ok, oldEpoch+1)
	}
}

func TestRestoreExposuresSkipsOwnServerPorts(t *testing.T) {
	gw := setupExposeOpsTest(t)
	setProvisionedServiceGateway(gw, 19443, true, "", 18080)
	oldStatus := workStatusPort
	workStatusPort = 18080
	t.Cleanup(func() { workStatusPort = oldStatus })
	t.Setenv("CITADEL_CONTROL_PORT", "18444")

	for _, rec := range []config.ExposureRecord{
		{Name: "private-status", Port: 18080, Visibility: "private", TokenEpoch: 1},
		{Name: "org-control", Port: 18444, Visibility: "org", TokenEpoch: 1},
		{Name: "link-gateway", Port: 19443, Visibility: "link", TokenEpoch: 1},
		{Name: "valid-service", Port: 5000, Visibility: "org", TokenEpoch: 1},
	} {
		if err := config.SaveExposure(platform.ConfigDir(), rec); err != nil {
			t.Fatal(err)
		}
	}
	restoreExposures(gw)
	for _, name := range []string{"private-status", "org-control", "link-gateway"} {
		if _, ok := gw.ExposureEpoch(name); ok {
			t.Errorf("%s restored a loop to an own server", name)
		}
	}
	if _, ok := gw.ExposureEpoch("valid-service"); !ok {
		t.Error("unrelated service was not restored")
	}
}

// setupExposeOpsTest isolates platform.ConfigDir() to a temp dir (mirrors
// cmd/module_ops_test.go's writeLockfile convention) and wires a fresh
// in-process gateway.Server so liveExposeOps has something to program,
// restoring both to their prior state when the test ends.
func setupExposeOpsTest(t *testing.T) *gateway.Server {
	t.Helper()
	dir := t.TempDir()
	useCmdFixtureHome(t, dir)
	originalMeshIP := exposeMeshIP
	exposeMeshIP = func() string { return "" }

	gw := gateway.NewServer(gateway.Config{})
	setProvisionedServiceGateway(gw, 8443, true, "", 8080)
	t.Cleanup(func() {
		exposeMeshIP = originalMeshIP
		setProvisionedServiceGateway(nil, 0, false, "", 0)
	})
	return gw
}

func TestResolveEffectiveEpoch(t *testing.T) {
	cases := []struct {
		name     string
		base     int
		reqEpoch int
		rotate   bool
		want     int
	}{
		{"fresh name, default request", 1, 1, false, 1},
		{"plain re-expose preserves current epoch", 5, 1, false, 5},
		{"legacy fast-forward is honored", 2, 7, false, 7},
		{"stale caller value never regresses below base", 5, 3, false, 5},
		{"rotate strictly increases past base", 5, 1, true, 6},
		{"rotate also fast-forwards a caller value first", 2, 7, true, 8},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := resolveEffectiveEpoch(c.base, c.reqEpoch, c.rotate)
			if got != c.want {
				t.Errorf("resolveEffectiveEpoch(%d, %d, %v) = %d, want %d", c.base, c.reqEpoch, c.rotate, got, c.want)
			}
		})
	}
}

// TestExposeOps_FirstExposeStartsAtEpoch1 pins the baseline: a name never
// seen before settles at epoch 1 with no rotate.
func TestExposeOps_FirstExposeStartsAtEpoch1(t *testing.T) {
	setupExposeOpsTest(t)
	res, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: "frigate", Port: 5000, Visibility: "org",
	})
	if err != nil {
		t.Fatalf("Expose: %v", err)
	}
	if res.Epoch != 1 {
		t.Errorf("first expose epoch = %d, want 1", res.Epoch)
	}
}

// TestExposeOps_PlainReExposePreservesEpoch is the blind-caller safety
// property (design doc §5.3): a stateless caller that always sends the wire
// default (epoch=1, no rotate) against a name already living at a higher
// epoch must NOT revoke outstanding links.
func TestExposeOps_PlainReExposePreservesEpoch(t *testing.T) {
	setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()

	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org"}); err != nil {
		t.Fatalf("initial expose: %v", err)
	}
	// Rotate to move the name to a known higher epoch.
	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org", Rotate: true}); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if rotated := config.FindExposure(platform.ConfigDir(), "frigate"); rotated == nil {
		t.Fatal("find after rotate: no record")
	}

	// A blind re-expose with the wire default must preserve whatever epoch is
	// currently live, not reset it to 1.
	res, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org", Epoch: 1})
	if err != nil {
		t.Fatalf("blind re-expose: %v", err)
	}
	if res.Epoch != 2 {
		t.Errorf("blind re-expose epoch = %d, want preserved at 2", res.Epoch)
	}
}

// TestExposeOps_RotateIncrementsEpoch pins the explicit revoke-all verb.
func TestExposeOps_RotateIncrementsEpoch(t *testing.T) {
	setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()

	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org"}); err != nil {
		t.Fatalf("initial expose: %v", err)
	}
	res, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org", Rotate: true})
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if res.Epoch != 2 {
		t.Errorf("rotate epoch = %d, want 2", res.Epoch)
	}
}

// TestExposeOps_UnexposeThenReExposeDoesNotResurrectRevokedEpoch is the
// design's core acceptance test (§5.2's landmine, §5.3's fix): expose@1 ->
// rotate@2 (revoking leaked epoch-1 tokens) -> UNEXPOSE (deletes the durable
// record) -> re-expose with the blind default. The re-exposed epoch must be
// STRICTLY GREATER than any epoch this name ever lived at (2), so neither a
// token signed at epoch 1 NOR one signed at epoch 2 can ever verify again.
func TestExposeOps_UnexposeThenReExposeDoesNotResurrectRevokedEpoch(t *testing.T) {
	setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()

	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "link"}); err != nil {
		t.Fatalf("initial expose: %v", err)
	}
	rotateRes, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "link", Rotate: true})
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if rotateRes.Epoch != 2 {
		t.Fatalf("rotate epoch = %d, want 2", rotateRes.Epoch)
	}

	unexposeRes, err := ops.Unexpose(ctx, "frigate")
	if err != nil {
		t.Fatalf("unexpose: %v", err)
	}
	if !unexposeRes.WasExposed {
		t.Fatal("unexpose reported was_exposed=false for a live exposure")
	}
	// The durable record is gone -- the naive "reject a lower epoch" guard
	// would have nothing left to compare against here.
	if rec := config.FindExposure(platform.ConfigDir(), "frigate"); rec != nil {
		t.Fatalf("durable record still exists after unexpose: %+v", rec)
	}

	// A blind caller re-expose (the exact MCP default shape, §1.5) must not
	// resurrect epoch 1 OR epoch 2.
	reExposeRes, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "link", Epoch: 1})
	if err != nil {
		t.Fatalf("re-expose: %v", err)
	}
	if reExposeRes.Epoch <= 2 {
		t.Fatalf("re-expose epoch = %d, want > 2 (must never resurrect a revoked epoch)", reExposeRes.Epoch)
	}

	// The decisive check: a token minted under the OLD (pre-unexpose) epoch
	// must never again satisfy an exact-match check against the new live
	// epoch, for either revoked epoch.
	if reExposeRes.Epoch == 1 || reExposeRes.Epoch == 2 {
		t.Fatalf("re-expose settled on a previously-live epoch %d -- a revoked token can verify again", reExposeRes.Epoch)
	}
}

// TestExposeOps_StaleRecordDoesNotShadowHighWater pins the #945 review's core
// finding: the high-water store must be a FLOOR, not merely an absent-record
// fallback. It models the disk-fault vector directly — a durable record left
// at a LOWER epoch than the high-water mark (what a best-effort SaveExposure
// failure after a successful rotate leaves behind) — and asserts a blind
// re-expose is floored UP to high-water rather than programmed back down to the
// stale record's epoch. Against the pre-fix `else if` (record shadows
// high-water), base would have been the stale 1 and the revoked epoch-1 token
// would verify again.
func TestExposeOps_StaleRecordDoesNotShadowHighWater(t *testing.T) {
	gw := setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()
	dir := platform.ConfigDir()

	// expose@1: durable record at epoch 1, high-water at 1.
	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "link"}); err != nil {
		t.Fatalf("initial expose: %v", err)
	}
	// Simulate a rotate whose high-water write SUCCEEDED (advancing to 2, and
	// minting/leaking an epoch-2 token) but whose record-write FAILED — the
	// exact best-effort-write divergence the review flagged. The on-disk record
	// is still epoch 1; high-water is 2.
	if err := config.SaveExposeEpochHighWater(dir, "frigate", 2); err != nil {
		t.Fatalf("advance high-water: %v", err)
	}
	if rec := config.FindExposure(dir, "frigate"); rec == nil || rec.TokenEpoch != 1 {
		t.Fatalf("precondition: want stale record at epoch 1, got %+v", rec)
	}

	// A blind re-expose (the MCP wire default) must floor to high-water and land
	// STRICTLY above every already-minted epoch — never back at the stale 1.
	res, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "link", Epoch: 1})
	if err != nil {
		t.Fatalf("blind re-expose: %v", err)
	}
	if res.Epoch < 2 {
		t.Fatalf("re-expose epoch = %d, want >= 2 (stale record must not shadow high-water)", res.Epoch)
	}
	if epoch, ok := gw.ExposureEpoch("frigate"); !ok || epoch < 2 {
		t.Fatalf("live gateway epoch = %d (ok=%v), want >= 2", epoch, ok)
	}
}

// TestExposeOps_RestoreExposuresFloorsStaleRecordToHighWater is the
// restart-amplification half of the same #945 finding — the worse vector,
// because it needs no re-expose at all. A stale, lower-epoch record on disk
// plus a higher high-water mark, then a routine restart (auto-update,
// self-heal, reboot) runs restoreExposures: the live policy it programs must be
// floored to high-water, not taken verbatim from the stale record (which would
// resurrect the rotated-away token on its own).
func TestExposeOps_RestoreExposuresFloorsStaleRecordToHighWater(t *testing.T) {
	gw := setupExposeOpsTest(t)
	dir := platform.ConfigDir()

	// A stale durable record at epoch 1, but high-water already at 2.
	if err := config.SaveExposure(dir, config.ExposureRecord{
		Name: "frigate", Port: 5000, Visibility: "link", TokenEpoch: 1,
	}); err != nil {
		t.Fatalf("save stale record: %v", err)
	}
	if err := config.SaveExposeEpochHighWater(dir, "frigate", 2); err != nil {
		t.Fatalf("advance high-water: %v", err)
	}

	restoreExposures(gw)

	epoch, ok := gw.ExposureEpoch("frigate")
	if !ok {
		t.Fatal("restore did not program the exposure")
	}
	if epoch < 2 {
		t.Fatalf("restored epoch = %d, want floored to high-water >= 2 (stale record must not resurrect a revoked token)", epoch)
	}
}

// TestExposeOps_RestoreExposures_PathEscapingCurrentWorkspaceIsSkipped pins
// issue #949 item 1: a persisted directory-source exposure's Path is the
// resolved root Expose() validated against the workspace AT WRITE TIME, but
// the workspace boundary itself is not durable -- an operator can narrow
// CITADEL_WORKSPACE/--workspace between then and a later restart. A record
// whose Path no longer resolves inside the CURRENT workspace must be skipped
// on restore rather than re-wired verbatim, even though the gateway's own
// resolveConfinedRoot would happily accept it (it only requires an absolute,
// existing directory -- it has no notion of "the workspace" at all). A
// still-valid record restores normally alongside it.
func TestExposeOps_RestoreExposures_PathEscapingCurrentWorkspaceIsSkipped(t *testing.T) {
	gw := setupExposeOpsTest(t)
	dir := platform.ConfigDir()

	workspace := t.TempDir()
	prevWorkspace := workWorkspaceDir
	workWorkspaceDir = workspace
	t.Cleanup(func() { workWorkspaceDir = prevWorkspace })

	// A valid record: its Path sits inside the CURRENT workspace.
	validPath := filepath.Join(workspace, "shared")
	if err := os.MkdirAll(validPath, 0o755); err != nil {
		t.Fatalf("mkdir valid path: %v", err)
	}
	if err := config.SaveExposure(dir, config.ExposureRecord{
		Name: "valid-share", Path: validPath, Visibility: "org",
	}); err != nil {
		t.Fatalf("save valid record: %v", err)
	}

	// An escaping record: Path is a real, existing directory, but OUTSIDE the
	// current workspace -- as if the workspace was narrowed after this share
	// was originally created and persisted.
	escapingPath := t.TempDir()
	if err := config.SaveExposure(dir, config.ExposureRecord{
		Name: "escaping-share", Path: escapingPath, Visibility: "org",
	}); err != nil {
		t.Fatalf("save escaping record: %v", err)
	}

	// A deleted record: Path pointed inside the workspace at write time, but
	// the directory itself no longer exists (moved/removed since). Covered
	// here alongside the new workspace-escape check to pin that the existing
	// "gateway rejects it" skip path (ExposeDir's own resolveConfinedRoot)
	// still fires for this case, unchanged.
	deletedPath := filepath.Join(workspace, "gone")
	if err := os.MkdirAll(deletedPath, 0o755); err != nil {
		t.Fatalf("mkdir deleted path (pre-removal): %v", err)
	}
	if err := config.SaveExposure(dir, config.ExposureRecord{
		Name: "deleted-share", Path: deletedPath, Visibility: "org",
	}); err != nil {
		t.Fatalf("save deleted record: %v", err)
	}
	if err := os.RemoveAll(deletedPath); err != nil {
		t.Fatalf("remove deleted path: %v", err)
	}

	restoreExposures(gw)

	if _, ok := gw.ExposureEpoch("valid-share"); !ok {
		t.Error("valid-share was not restored, want it wired")
	}
	if _, ok := gw.ExposureEpoch("escaping-share"); ok {
		t.Error("escaping-share was restored despite resolving outside the current workspace, want it skipped")
	}
	if _, ok := gw.ExposureEpoch("deleted-share"); ok {
		t.Error("deleted-share was restored despite its directory no longer existing, want it skipped")
	}
}

// TestExposeOps_HighWaterNeverRegresses is a narrower unit check on the store
// itself: SaveExposeEpochHighWater must ignore a write that would move the
// mark backwards.
func TestExposeOps_HighWaterNeverRegresses(t *testing.T) {
	dir := t.TempDir()
	if err := config.SaveExposeEpochHighWater(dir, "frigate", 5); err != nil {
		t.Fatalf("save 5: %v", err)
	}
	if err := config.SaveExposeEpochHighWater(dir, "frigate", 3); err != nil {
		t.Fatalf("save 3: %v", err)
	}
	if got := config.ExposeEpochHighWater(dir, "frigate"); got != 5 {
		t.Errorf("high-water regressed: got %d, want 5", got)
	}
}

// TestExposeOps_List returns the durable exposure set, including the epoch,
// creator, visibility, and created-at fields EXPOSE_LIST's contract promises
// (design doc §3.2).
func TestExposeOps_List(t *testing.T) {
	setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()

	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org"}); err != nil {
		t.Fatalf("expose: %v", err)
	}
	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "dash", Port: 6000, Visibility: "link"}); err != nil {
		t.Fatalf("expose: %v", err)
	}

	res, err := ops.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(res.Exposures) != 2 {
		t.Fatalf("got %d exposures, want 2", len(res.Exposures))
	}
	byName := map[string]worker.ExposureInfo{}
	for _, e := range res.Exposures {
		byName[e.Name] = e
	}
	frigate, ok := byName["frigate"]
	if !ok {
		t.Fatal("frigate missing from list")
	}
	if frigate.Port != 5000 || frigate.Visibility != "org" || frigate.Epoch != 1 {
		t.Errorf("frigate row wrong: %+v", frigate)
	}
	if frigate.CreatedAt == "" {
		t.Error("frigate row missing created_at")
	}
	if !frigate.Live {
		t.Error("frigate should be reported live (gateway currently has it programmed)")
	}
	// URL must be built the same way Expose's own ExposeResult.URL is (both go
	// through exposeMeshURL) — pinned here by cross-checking List's URL against
	// a fresh Expose call for the same name, rather than a hardcoded string, so
	// this doesn't silently drift if exposeMeshURL's format ever changes.
	wantURL := exposeMeshURL("frigate")
	if frigate.URL != wantURL {
		t.Errorf("frigate url = %q, want %q (from exposeMeshURL)", frigate.URL, wantURL)
	}
}

// TestExposeOps_UnexposeTearsDownAndPersists proves Unexpose both drops the
// live gateway route AND deletes the durable record, and that revoking an
// exposure that was never live is still a success (idempotent).
func TestExposeOps_UnexposeTearsDownAndPersists(t *testing.T) {
	setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()

	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org"}); err != nil {
		t.Fatalf("expose: %v", err)
	}

	res, err := ops.Unexpose(ctx, "frigate")
	if err != nil {
		t.Fatalf("unexpose: %v", err)
	}
	if !res.WasExposed {
		t.Error("was_exposed should be true for a live exposure")
	}
	if rec := config.FindExposure(platform.ConfigDir(), "frigate"); rec != nil {
		t.Errorf("durable record still present after unexpose: %+v", rec)
	}
	ref := getProvisionedServiceGateway()
	if ref.gw.HasExposure("frigate") {
		t.Error("gateway still reports the exposure live after unexpose")
	}

	// Idempotent: revoking again is still a success, just was_exposed=false,
	// and this time there is no durable record left either.
	res2, err := ops.Unexpose(ctx, "frigate")
	if err != nil {
		t.Fatalf("second unexpose: %v", err)
	}
	if res2.WasExposed {
		t.Error("second unexpose should report was_exposed=false")
	}
	if res2.DurableRecordRemoved {
		t.Error("second unexpose should report DurableRecordRemoved=false (nothing left to remove)")
	}
}

// TestExposeOps_UnexposeStaleDurableRecordWithNoLiveRoute pins citadel #967:
// a durable exposure record can outlive its live route (restored for a port
// that no longer listens, or written by an older build). Simulated here by
// writing a record straight to the durable store WITHOUT ever calling
// Expose (so the gateway has no live route for it). Unexpose must still
// report DurableRecordRemoved=true — something was genuinely cleaned up —
// even though WasExposed is false.
func TestExposeOps_UnexposeStaleDurableRecordWithNoLiveRoute(t *testing.T) {
	setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()

	if err := config.SaveExposure(platform.ConfigDir(), config.ExposureRecord{
		Name: "frigate", Port: 5000, Visibility: "org",
	}); err != nil {
		t.Fatalf("seed stale durable record: %v", err)
	}
	ref := getProvisionedServiceGateway()
	if ref.gw.HasExposure("frigate") {
		t.Fatal("test setup: gateway must NOT have a live route for this case")
	}

	res, err := ops.Unexpose(ctx, "frigate")
	if err != nil {
		t.Fatalf("unexpose: %v", err)
	}
	if res.WasExposed {
		t.Error("was_exposed should be false: no live route ever existed")
	}
	if !res.DurableRecordRemoved {
		t.Error("DurableRecordRemoved should be true: the stale record was cleaned up")
	}
	if rec := config.FindExposure(platform.ConfigDir(), "frigate"); rec != nil {
		t.Errorf("durable record still present after unexpose: %+v", rec)
	}

	// A genuinely absent name (no live route, no durable record at all) must
	// report DurableRecordRemoved=false, the negative control for the above.
	res2, err := ops.Unexpose(ctx, "never-existed")
	if err != nil {
		t.Fatalf("unexpose of a name that never existed: %v", err)
	}
	if res2.WasExposed || res2.DurableRecordRemoved {
		t.Errorf("unexpose of an absent name should report both false, got %+v", res2)
	}
}

// TestExposeOps_ConcurrencyMutexSerializesRMW is the §5.4 acceptance test:
// many concurrent Expose(rotate=true) calls against the SAME name, from
// goroutines standing in for the worker lane and the HTTP control path
// racing each other, must never lose an increment. Without the mutex this
// test is flaky (two goroutines can read the same base and both settle on
// the same effective epoch); with it, N rotates from a base of 1 always land
// on exactly 1+N.
func TestExposeOps_ConcurrencyMutexSerializesRMW(t *testing.T) {
	setupExposeOpsTest(t)
	ops := liveExposeOps{}
	ctx := context.Background()

	if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org"}); err != nil {
		t.Fatalf("initial expose: %v", err)
	}

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ops.Expose(ctx, worker.ExposeRequest{Name: "frigate", Port: 5000, Visibility: "org", Rotate: true}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Expose failed: %v", err)
	}

	rec := config.FindExposure(platform.ConfigDir(), "frigate")
	if rec == nil {
		t.Fatal("no record after concurrent rotates")
	}
	want := 1 + n
	if rec.TokenEpoch != want {
		t.Errorf("final epoch = %d, want %d (a lost update means the mutex did not serialize the read-modify-write)", rec.TokenEpoch, want)
	}
	if hw := config.ExposeEpochHighWater(platform.ConfigDir(), "frigate"); hw != want {
		t.Errorf("high-water = %d, want %d", hw, want)
	}
}
