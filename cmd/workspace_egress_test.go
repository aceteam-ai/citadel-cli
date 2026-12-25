package cmd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
	"github.com/aceteam-ai/citadel-cli/internal/workspaceproxy"
	"gopkg.in/yaml.v3"
)

// workspaceEgressFixture drives the real module operations and the real guard.
// Only the engine is replaced: "up" runs the helper named by the installed
// compose file in this process, on a loopback port.
type workspaceEgressFixture struct {
	ops       *liveModuleOps
	egress    *workspaceEgress
	stop      context.CancelFunc // ends the owning worker
	container context.CancelFunc
	proxy     string // the running helper's address, "" when none runs
	noHelper  bool   // up succeeds but the helper never starts
	upErr     error
	downs     int
	compose   string
	dialed    []string
}

func newWorkspaceEgressFixture(t *testing.T) *workspaceEgressFixture {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("public workspace egress is Linux only")
	}
	t.Setenv(catalog.RuntimeOverrideEnv, "docker")
	writeManifestWithServices(t, nil)
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "nvidia-smi"), []byte("#!/bin/sh\nprintf '24576\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(t.TempDir(), "compose.yml")
	if err := os.WriteFile(source, workspaceCatalogFixture(workspaceTestImage), 0600); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	f := &workspaceEgressFixture{}
	// Unix socket paths are short, so the run directory is not under t.TempDir.
	runDir, err := os.MkdirTemp("", "ws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runDir) })
	f.egress = newWorkspaceEgress()
	f.egress.runDir = func() string { return filepath.Join(runDir, "run") }
	f.egress.canaryWait = 5 * time.Second
	f.egress.startGuard = func(parent string) (*workspaceproxy.NodeGuard, error) {
		return workspaceproxy.StartNodeGuardWithOptions(parent, browserurl.EgressGuardOptions{
			Interfaces: func() ([]netip.Prefix, error) {
				return []netip.Prefix{netip.MustParsePrefix("198.51.100.7/24")}, nil
			},
			Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
				answers := []netip.Addr{netip.MustParseAddr("203.0.113.10")}
				if host == "mixed.test" {
					answers = append(answers, netip.MustParseAddr("10.0.0.1"))
				}
				return answers, nil
			},
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				f.dialed = append(f.dialed, address)
				return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
			},
		})
	}
	previous := nodeWorkspaceEgress
	nodeWorkspaceEgress = f.egress
	t.Cleanup(func() {
		f.down()
		f.egress.close()
		nodeWorkspaceEgress = previous
	})
	f.enable(t)

	f.ops = &liveModuleOps{
		log: func(string, ...any) {},
		// Never ask this machine's engine for a volume.
		probeWorkspaceVolume: func(context.Context, catalog.ContainerRuntime, map[string]string) error { return nil },
		resolveWorkspace: func() (*catalog.ResolvedCatalogService, error) {
			return &catalog.ResolvedCatalogService{
				SourceName: catalog.DefaultSourceName, ComposePath: source,
				Manifest: &catalog.ServiceManifest{Name: workspaceModuleName},
			}, nil
		},
		startFn: func(_, composePath string) error {
			f.compose = composePath
			finish, err := f.egress.begin(composePath, catalog.ContainerRuntime{EngineBin: "docker"}, func() error {
				f.down()
				return nil
			})
			if err != nil {
				return err
			}
			return finish(f.up(composePath))
		},
		composeDown: func(string, bool) error { f.down(); return nil },
		composeServiceRunning: func(_, service string) bool {
			if service == workspaceProxyService {
				return f.proxy != ""
			}
			return f.container != nil
		},
	}
	return f
}

func (f *workspaceEgressFixture) enable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.stop = cancel
	f.egress.enable(ctx)
}

func (f *workspaceEgressFixture) up(composePath string) error {
	if f.upErr != nil {
		return f.upErr
	}
	if f.container != nil {
		f.container()
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.container, f.proxy = cancel, ""
	data, err := os.ReadFile(composePath)
	if err != nil {
		return err
	}
	var doc struct {
		Services map[string]struct {
			Entrypoint []string `yaml:"entrypoint"`
			Volumes    []struct{ Source, Target string }
		} `yaml:"services"`
	}
	// The workload's volumes are strings; only the helper's are decoded here.
	_ = yaml.Unmarshal(data, &doc)
	helper, ok := doc.Services[workspaceProxyService]
	if !ok || f.noHelper {
		return nil
	}
	socket := filepath.Join(helper.Volumes[0].Source, filepath.Base(helper.Entrypoint[2]))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	f.proxy = listener.Addr().String()
	go func() { _ = workspaceproxy.ServeBridgeWithCanary(ctx, socket, listener, helper.Entrypoint[3]) }()
	return nil
}

func (f *workspaceEgressFixture) down() {
	f.downs++
	if f.container != nil {
		f.container()
	}
	f.container, f.proxy = nil, ""
}

// get returns the proxy's status for one request from the workspace, or 0
// when there is no route.
func (f *workspaceEgressFixture) get(t *testing.T, host string) int {
	t.Helper()
	proxy, err := url.Parse("http://" + f.proxy)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxy)}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Get("http://" + host + "/")
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (f *workspaceEgressFixture) health(t *testing.T) reconcile.ModuleHealth {
	t.Helper()
	modules, err := f.ops.listCatalogInstalled(context.Background())
	if err != nil || len(modules) != 1 {
		t.Fatalf("installed modules = %+v, %v", modules, err)
	}
	return modules[0].Health
}

func (f *workspaceEgressFixture) sockets(t *testing.T) int {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(f.egress.runDir(), "workspace-*"))
	if err != nil {
		t.Fatal(err)
	}
	return len(found)
}

var publicWorkspace = reconcile.ModuleAssignment{
	Source: workspaceModuleName, Config: map[string]string{"WORKSPACE_EGRESS": "public"},
}

func TestWorkspacePublicEgressLifecycle(t *testing.T) {
	f := newWorkspaceEgressFixture(t)
	ctx := context.Background()
	if err := f.ops.Install(ctx, publicWorkspace); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{
		"10.0.0.1", "172.16.0.1", "192.168.1.1", // RFC1918
		"169.254.169.254", "[fe80::1]", // link-local
		"100.64.0.1",                   // mesh
		"198.51.100.7", "198.51.100.9", // own and on-link
		"127.0.0.1", "localhost", "mixed.test",
	} {
		if got := f.get(t, host); got != http.StatusForbidden {
			t.Errorf("%s: status %d, want refusal", host, got)
		}
	}
	if len(f.dialed) != 0 {
		t.Fatalf("a refused destination was dialed: %v", f.dialed)
	}
	if got := f.get(t, "public.test"); got != http.StatusNoContent || len(f.dialed) != 1 || f.dialed[0] != "203.0.113.10:80" {
		t.Fatalf("public dial: status %d, dialed %v", got, f.dialed)
	}
	if got := f.health(t); got != reconcile.HealthRunning {
		t.Fatalf("health = %s", got)
	}

	if err := f.ops.Stop(ctx, workspaceModuleName); err != nil {
		t.Fatal(err)
	}
	if f.egress.live() || f.sockets(t) != 0 {
		t.Fatal("stop left the egress guard open")
	}
	if err := f.ops.Start(ctx, workspaceModuleName); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, "public.test"); got != http.StatusNoContent || f.sockets(t) != 1 {
		t.Fatalf("restart: status %d, %d sockets", got, f.sockets(t))
	}

	// The owner tightens the policy: the update must leave no route at all.
	none := reconcile.ModuleAssignment{Source: workspaceModuleName, Config: map[string]string{"WORKSPACE_EGRESS": "none"}}
	if err := f.ops.Install(ctx, none); err != nil {
		t.Fatal(err)
	}
	if f.proxy != "" || f.egress.live() || f.sockets(t) != 0 {
		t.Fatal("no-network workspace kept an egress path")
	}
	if got := f.health(t); got != reconcile.HealthRunning {
		t.Fatalf("no-network health = %s", got)
	}
	if err := f.ops.Install(ctx, publicWorkspace); err != nil {
		t.Fatal(err)
	}
	if err := f.ops.Uninstall(ctx, workspaceModuleName); err != nil {
		t.Fatal(err)
	}
	if f.egress.live() || f.sockets(t) != 0 {
		t.Fatal("uninstall left the egress guard open")
	}
}

func TestWorkspaceEgressClosesWithWorkerAndRecovers(t *testing.T) {
	f := newWorkspaceEgressFixture(t)
	if err := f.ops.Install(context.Background(), publicWorkspace); err != nil {
		t.Fatal(err)
	}
	// An open tunnel must not outlive the worker.
	tunnel, err := net.Dial("tcp", f.proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	_ = tunnel.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := tunnel.Write([]byte("CONNECT public.test:443 HTTP/1.1\r\nHost: public.test:443\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 256)
	if n, err := tunnel.Read(buf); err != nil || !strings.Contains(string(buf[:n]), " 200 ") {
		t.Fatalf("tunnel not established: %q, %v", buf[:n], err)
	}
	f.stop()
	if _, err := tunnel.Read(buf); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("tunnel survived worker exit: %v", err)
	}
	if got := f.get(t, "public.test"); got != 0 {
		t.Fatalf("workspace still has a route: status %d", got)
	}
	if err := f.ops.Start(context.Background(), workspaceModuleName); err == nil {
		t.Fatal("a process that does not own the guard started a public workspace")
	}

	// The next worker sees running containers without a guard, and restarts.
	f.enable(t)
	if got := f.health(t); got != reconcile.HealthError {
		t.Fatalf("health without a guard = %s", got)
	}
	if err := f.ops.Start(context.Background(), workspaceModuleName); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, "public.test"); got != http.StatusNoContent {
		t.Fatalf("status after worker restart = %d", got)
	}
}

func TestWorkspaceEgressFailedStartLeavesNothingOpen(t *testing.T) {
	for name, breakIt := range map[string]func(*workspaceEgressFixture){
		"compose up fails": func(f *workspaceEgressFixture) { f.upErr = errors.New("boom") },
		"no canary":        func(f *workspaceEgressFixture) { f.noHelper = true; f.egress.canaryWait = 100 * time.Millisecond },
	} {
		t.Run(name, func(t *testing.T) {
			f := newWorkspaceEgressFixture(t)
			breakIt(f)
			if err := f.ops.Install(context.Background(), publicWorkspace); err == nil {
				t.Fatal("failed start reported success")
			}
			if f.downs != 1 || f.container != nil || f.egress.live() || f.sockets(t) != 0 {
				t.Fatalf("failed start left state: downs=%d live=%v sockets=%d", f.downs, f.egress.live(), f.sockets(t))
			}
		})
	}
}

func TestWorkspaceRunDirSweepsCrashedGuard(t *testing.T) {
	f := newWorkspaceEgressFixture(t)
	stale := filepath.Join(f.egress.runDir(), "workspace-stale")
	if err := os.MkdirAll(stale, 0755); err != nil {
		t.Fatal(err)
	}
	if err := f.ops.Install(context.Background(), publicWorkspace); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale guard directory survived: %v", err)
	}
	info, err := os.Stat(f.egress.runDir())
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("run directory is not owner-only: %v, %v", info, err)
	}
}
