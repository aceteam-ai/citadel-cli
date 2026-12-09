package cmd

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func platformTestSeams(t *testing.T, who func(context.Context, string) (*network.PeerIdentity, error)) *net.Listener {
	t.Helper()
	dir := t.TempDir()
	origListen, origWho, origDir, origMode := platformListenVPN, platformWhoIsPeer, platformConfigDir, platformMode
	origAddrs, origDial, origMesh := platformInterfaceAddrs, platformDialTimeout, platformMeshAddrs
	var listener net.Listener
	platformListenVPN = func(_, _ string) (net.Listener, string, error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		listener = ln
		return ln, "100.64.0.9", err
	}
	platformWhoIsPeer = who
	platformConfigDir = func() string { return dir }
	platformMode = func() network.BackendMode { return network.ModeUserspace }
	platformInterfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	platformMeshAddrs = func(context.Context) ([]netip.Addr, bool, error) { return nil, false, nil }
	t.Cleanup(func() {
		for name := range platformExposures {
			stopPlatformExposure(name)
		}
		platformListenVPN, platformWhoIsPeer, platformConfigDir, platformMode = origListen, origWho, origDir, origMode
		platformInterfaceAddrs, platformDialTimeout = origAddrs, origDial
		platformMeshAddrs = origMesh
	})
	return &listener
}

func TestPlatformExposureIdentityAndLifecycle(t *testing.T) {
	gw := setupExposeOpsTest(t)
	var identityMu sync.RWMutex
	var identity *network.PeerIdentity
	var whoErr error
	setPeer := func(id *network.PeerIdentity, err error) {
		identityMu.Lock()
		identity, whoErr = id, err
		identityMu.Unlock()
	}
	listener := platformTestSeams(t, func(context.Context, string) (*network.PeerIdentity, error) {
		identityMu.RLock()
		defer identityMu.RUnlock()
		return identity, whoErr
	})
	fakeListen := platformListenVPN
	platformListenVPN = func(network, port string) (net.Listener, string, error) {
		if port != "80" {
			t.Errorf("VPN listener port = %q, want same requested port", port)
		}
		return fakeListen(network, port)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	defer target.Close()
	addr := strings.TrimPrefix(target.URL, "http://")
	ops := liveExposeOps{}
	const port = 80
	res, err := ops.Expose(context.Background(), worker.ExposeRequest{Name: "web", Port: port, Visibility: "platform", ForwardTarget: addr})
	if err != nil {
		t.Fatal(err)
	}
	if res.URL != "http://100.64.0.9:80/" {
		t.Fatalf("URL = %q", res.URL)
	}
	if gw.ExposureNames() != nil && len(gw.ExposureNames()) != 0 {
		t.Fatal("platform listener unexpectedly installed a gateway route")
	}
	request := func() (string, error) {
		client := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		req, _ := http.NewRequest("GET", "http://"+(*listener).Addr().String()+"/asset", nil)
		req.Host = "example.test"
		req.Close = true
		response, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		return string(body), err
	}
	setPeer(&network.PeerIdentity{NodeName: "peer", OwnerID: "userid:7", SameOwner: true}, nil)
	if body, err := request(); err != nil || body != "example.test" {
		t.Fatalf("same owner: %q, %v", body, err)
	}
	_, gatewayPortText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	gatewayPort, err := strconv.Atoi(gatewayPortText)
	if err != nil {
		t.Fatal(err)
	}
	// The relay checks its target again for each connection. If it copied to
	// this reachable listener, the request would return example.test.
	previousGateway := getProvisionedServiceGateway()
	setProvisionedServiceGateway(gw, gatewayPort, true, "", 8080)
	if body, err := request(); err == nil {
		t.Fatalf("gateway-port relay returned %q", body)
	}
	setProvisionedServiceGateway(previousGateway.gw, previousGateway.port, previousGateway.useTLS, previousGateway.certPath, previousGateway.statusPort)
	setPeer(&network.PeerIdentity{NodeName: "peer", SameOwner: true}, nil)
	if body, err := request(); err == nil {
		t.Fatalf("same-owner claim without a stable owner ID admitted %q", body)
	}
	if err := os.WriteFile(filepath.Join(platformConfigDir(), "platform-exposure.json"), []byte(`{invalid`), 0o600); err != nil {
		t.Fatal(err)
	}
	if body, err := request(); err == nil {
		t.Fatalf("malformed node allowlist admitted %q", body)
	}
	if err := os.Remove(filepath.Join(platformConfigDir(), "platform-exposure.json")); err != nil {
		t.Fatal(err)
	}
	setPeer(&network.PeerIdentity{NodeName: "peer", LoginName: "other", SameOwner: false}, nil)
	if body, err := request(); err == nil {
		t.Fatalf("different owner got %q", body)
	}
	setPeer(nil, nil)
	if body, err := request(); err == nil {
		t.Fatalf("unknown peer got %q", body)
	}
	setPeer(nil, errors.New("unverified"))
	if body, err := request(); err == nil {
		t.Fatalf("resolver error got %q", body)
	}
	setPeer(nil, nil)
	if err := os.WriteFile(filepath.Join(platformConfigDir(), "platform-exposure.json"), []byte(`{"allowed_logins":["infra"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setPeer(&network.PeerIdentity{NodeName: "peer", LoginName: "infra"}, nil)
	if body, err := request(); err != nil || body != "example.test" {
		t.Fatalf("allowlisted peer: %q, %v", body, err)
	}
	list, err := ops.List(context.Background())
	if err != nil || len(list.Exposures) != 1 || !list.Exposures[0].Live || list.Exposures[0].ForwardTarget != addr || list.Exposures[0].URL != res.URL {
		t.Fatalf("list: %+v, %v", list, err)
	}
	if _, err := ops.Expose(context.Background(), worker.ExposeRequest{Name: "other", Port: port, Visibility: "platform"}); err == nil {
		t.Fatal("same port was accepted twice")
	}
	stopPlatformExposure("web")
	restoreExposures(gw)
	list, err = ops.List(context.Background())
	if err != nil || !list.Exposures[0].Live {
		t.Fatalf("restore/list: %+v, %v", list, err)
	}
	removed, err := ops.Unexpose(context.Background(), "web")
	if err != nil || !removed.WasExposed || !removed.DurableRecordRemoved {
		t.Fatalf("unexpose: %+v, %v", removed, err)
	}
	if len(platformExposures) != 0 {
		t.Fatal("listener survived unexpose")
	}
}

func TestPlatformExposureBindModeAndTargetValidation(t *testing.T) {
	setupExposeOpsTest(t)
	platformTestSeams(t, func(context.Context, string) (*network.PeerIdentity, error) { return nil, nil })
	if target, err := platformTarget(80, ""); err != nil || target != "127.0.0.1:80" {
		t.Fatalf("default target = %q, %v", target, err)
	}
	if _, err := platformTarget(80, "example.com:80"); err == nil {
		t.Fatal("DNS target accepted")
	}
	if _, err := platformTarget(80, "8.8.8.8:80"); err == nil {
		t.Fatal("public target accepted")
	}
	if target, err := platformTarget(80, "10.0.0.8:8080"); err != nil || target != "10.0.0.8:8080" {
		t.Fatalf("private target = %q, %v", target, err)
	}
	if err := os.WriteFile(filepath.Join(platformConfigDir(), "platform-exposure.json"), []byte(`{"allowed_logins":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{Name: "web", Port: 80, Visibility: "platform"}); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("malformed allowlist startup error = %v", err)
	}
	if len(platformExposures) != 0 {
		t.Fatal("listener started with a malformed allowlist")
	}
	if err := os.Remove(filepath.Join(platformConfigDir(), "platform-exposure.json")); err != nil {
		t.Fatal(err)
	}
	platformListenVPN = func(_, _ string) (net.Listener, string, error) { return nil, "", errors.New("permission denied") }
	platformMode = func() network.BackendMode { return network.ModeTUN }
	_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{Name: "web", Port: 80, Visibility: "platform"})
	if err == nil || !strings.Contains(err.Error(), "tun mode") || !strings.Contains(err.Error(), "CAP_NET_BIND_SERVICE") {
		t.Fatalf("bind error = %v", err)
	}
}

// A platform exposure may not forward mesh traffic to the node's own status,
// control, or gateway port, by default target or by forward_target.
func TestPlatformTargetRefusesOwnServerPorts(t *testing.T) {
	gw := setupExposeOpsTest(t)
	platformTestSeams(t, func(context.Context, string) (*network.PeerIdentity, error) { return nil, nil })
	setProvisionedServiceGateway(gw, 19443, true, "", 18080)
	oldPort := workStatusPort
	defer func() { workStatusPort = oldPort }()
	workStatusPort = 18080
	t.Setenv("CITADEL_CONTROL_PORT", "18444")

	for _, c := range []struct {
		port     int
		override string
	}{
		{18080, ""},
		{18444, ""},
		{19443, ""},
		{9000, "127.0.0.1:18080"},
		{9000, "127.0.0.1:18444"},
		{9000, "127.0.0.1:19443"},
		{9000, "[::1]:18080"},
		{9000, "127.8.9.10:18080"},
		{9000, "[::ffff:0.0.0.0]:18080"},
		{9000, "[::%lo]:18080"},
	} {
		if _, err := platformTarget(c.port, c.override); err == nil {
			t.Errorf("platformTarget(%d, %q) must be refused", c.port, c.override)
		}
	}
	// An unrelated loopback port and a different private host on an own port
	// stay allowed.
	if _, err := platformTarget(9000, "127.0.0.1:9001"); err != nil {
		t.Errorf("unrelated loopback port refused: %v", err)
	}
	if _, err := platformTarget(9000, "10.0.0.8:18080"); err != nil {
		t.Errorf("private address refused: %v", err)
	}
	if _, err := platformTarget(8443, ""); err != nil {
		t.Errorf("nonactive gateway port refused: %v", err)
	}
}

func TestPlatformExposureRefusesLocalOwnPorts(t *testing.T) {
	gw := setupExposeOpsTest(t)
	listener := platformTestSeams(t, func(context.Context, string) (*network.PeerIdentity, error) {
		return &network.PeerIdentity{OwnerID: "userid:7", SameOwner: true}, nil
	})
	var meshSeam, dialSeam atomic.Value
	setMeshAddrs := func(fn func(context.Context) ([]netip.Addr, bool, error)) { meshSeam.Store(fn) }
	setDial := func(fn func(string, string, time.Duration) (net.Conn, error)) { dialSeam.Store(fn) }
	setMeshAddrs(func(context.Context) ([]netip.Addr, bool, error) {
		return []netip.Addr{netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9")}, true, nil
	})
	setDial(net.DialTimeout)
	platformMeshAddrs = func(ctx context.Context) ([]netip.Addr, bool, error) {
		return meshSeam.Load().(func(context.Context) ([]netip.Addr, bool, error))(ctx)
	}
	platformDialTimeout = func(network, address string, timeout time.Duration) (net.Conn, error) {
		return dialSeam.Load().(func(string, string, time.Duration) (net.Conn, error))(network, address, timeout)
	}
	setProvisionedServiceGateway(gw, 19443, true, "", 18080)
	t.Setenv("CITADEL_CONTROL_PORT", "18444")
	platformMode = func() network.BackendMode { return network.ModeUserspace }
	platformInterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("10.23.0.5"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("fe80::9"), Mask: net.CIDRMask(64, 128)},
			&net.IPAddr{IP: net.ParseIP("172.16.5.2")},
		}, nil
	}
	for _, target := range []string{
		"10.23.0.5:18080", "100.64.0.9:19443", "[fd00::9]:18444",
		"[::ffff:10.23.0.5]:18080", "0.0.0.0:18080", "[::]:19443",
		"[fe80::9%eth0]:18080", "172.16.5.2:18080", "127.3.4.5:18080",
	} {
		if _, err := platformTarget(9000, target); !errors.Is(err, errOwnServerTarget) {
			t.Errorf("target %q: error = %v, want own-server refusal", target, err)
		}
	}
	if target, err := platformTarget(9000, "10.23.0.6:18080"); err != nil || target != "10.23.0.6:18080" {
		t.Errorf("other private host: target = %q, error = %v", target, err)
	}
	platformInterfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("interfaces unavailable") }
	if _, err := platformTarget(9000, "10.23.0.6:18080"); err == nil {
		t.Error("own-port target admitted without an interface list")
	}
	platformInterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("10.23.0.5"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	setMeshAddrs(func(context.Context) ([]netip.Addr, bool, error) { return nil, true, errors.New("mesh unavailable") })
	if _, err := platformTarget(9000, "10.23.0.6:18080"); err == nil {
		t.Error("own-port target admitted without mesh addresses")
	}
	setMeshAddrs(func(context.Context) ([]netip.Addr, bool, error) { return nil, true, nil })
	if _, err := platformTarget(9000, "10.23.0.6:18080"); err == nil {
		t.Error("own-port target admitted with an empty active mesh address list")
	}
	setMeshAddrs(func(context.Context) ([]netip.Addr, bool, error) {
		return []netip.Addr{netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9")}, true, nil
	})

	for _, tc := range []struct{ name, target string }{
		{"private-status", "10.23.0.5:18080"},
		{"private-gateway", "10.23.0.5:19443"},
		{"private-control", "10.23.0.5:18444"},
		{"mesh-v6-status", "[fd00::9]:18080"},
		{"mesh-v4-gateway", "100.64.0.9:19443"},
	} {
		_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
			Name: tc.name, Port: 9000, Visibility: "platform", ForwardTarget: tc.target,
		})
		if !errors.Is(err, errOwnServerTarget) {
			t.Errorf("create %s: error = %v", tc.name, err)
		}
		if got := config.ExposeEpochHighWater(platform.ConfigDir(), tc.name); got != 0 {
			t.Errorf("create %s advanced epoch to %d", tc.name, got)
		}
		if platformExposures[tc.name] != nil || config.FindExposure(platform.ConfigDir(), tc.name) != nil {
			t.Errorf("create %s installed an own-port exposure", tc.name)
		}
	}
	if err := config.SaveExposure(platform.ConfigDir(), config.ExposureRecord{
		Name: "restored-local", Port: 9001, Visibility: "platform", ForwardTarget: "[fd00::9]:18080", TokenEpoch: 1,
	}); err != nil {
		t.Fatal(err)
	}
	restoreExposures(gw)
	if platformExposures["restored-local"] != nil {
		t.Error("persisted local-interface target started a relay")
	}

	// A private target that later becomes this userspace node's mesh IPv6 is
	// checked again for each connection, although no OS interface carries it.
	_, err := (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: "relay", Port: 9002, Visibility: "platform", ForwardTarget: "[fd00::a]:18080",
	})
	if err != nil {
		t.Fatal(err)
	}
	setMeshAddrs(func(context.Context) ([]netip.Addr, bool, error) {
		return []netip.Addr{netip.MustParseAddr("fd00::a")}, true, nil
	})
	var dials atomic.Int32
	setDial(func(_, _ string, _ time.Duration) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("unexpected upstream dial")
	})
	conn, err := net.DialTimeout("tcp", (*listener).Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var one [1]byte
	if _, err := conn.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Errorf("relay connection error = %v, want close without forwarding", err)
	}
	if got := dials.Load(); got != 0 {
		t.Errorf("relay dialed local own listener %d times", got)
	}
	// A blocked address read must not stall creation or leave an accepted
	// relay connection open. The same fixture allowed a distinct private host
	// above while its mesh addresses were available.
	setMeshAddrs(func(ctx context.Context) ([]netip.Addr, bool, error) {
		<-ctx.Done()
		return nil, true, ctx.Err()
	})
	started := time.Now()
	_, err = (liveExposeOps{}).Expose(context.Background(), worker.ExposeRequest{
		Name: "blocked", Port: 9003, Visibility: "platform", ForwardTarget: "10.23.0.6:18080",
	})
	if err == nil || time.Since(started) > 3*time.Second {
		t.Errorf("blocked mesh lookup on creation: error = %v, elapsed = %s", err, time.Since(started))
	}
	if platformExposures["blocked"] != nil || config.ExposeEpochHighWater(platform.ConfigDir(), "blocked") != 0 {
		t.Error("blocked mesh lookup created an exposure or advanced its epoch")
	}
	started = time.Now()
	blockedConn, err := net.DialTimeout("tcp", (*listener).Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer blockedConn.Close()
	_ = blockedConn.SetReadDeadline(started.Add(3 * time.Second))
	if _, err := blockedConn.Read(one[:]); !errors.Is(err, io.EOF) {
		t.Errorf("blocked mesh lookup left relay connection open: %v", err)
	}
	if time.Since(started) > 3*time.Second || dials.Load() != 0 {
		t.Errorf("blocked relay forwarded or exceeded deadline: elapsed = %s, dials = %d", time.Since(started), dials.Load())
	}
}

func TestOwnServerPortBeforeGatewayReferenceIsPublished(t *testing.T) {
	setupExposeOpsTest(t)
	setProvisionedServiceGateway(nil, 0, false, "", 0)
	oldCommand, oldWorkPort, oldServePort := ownServerCommand, workGatewayPort, servePort
	oldWorkStatus, oldServeStatus, oldWorkGateway := workStatusPort, serveStatusPort, workGateway
	workGatewayPort, servePort = 19443, 20443
	workStatusPort, serveStatusPort, workGateway = 18080, 19080, true
	t.Cleanup(func() {
		ownServerCommand, workGatewayPort, servePort = oldCommand, oldWorkPort, oldServePort
		workStatusPort, serveStatusPort, workGateway = oldWorkStatus, oldServeStatus, oldWorkGateway
	})
	for _, tc := range []struct {
		command string
		own     []int
		other   []int
	}{
		{"work", []int{19443, 18080}, []int{20443, 19080, 8443}},
		{"serve", []int{20443, 19080}, []int{19443, 18080, 8443}},
	} {
		ownServerCommand = tc.command
		for _, port := range tc.own {
			if !ownServerPort(port) {
				t.Errorf("%s startup port %d was not recognized", tc.command, port)
			}
		}
		for _, port := range tc.other {
			if ownServerPort(port) {
				t.Errorf("%s treated other command port %d as active", tc.command, port)
			}
		}
	}
}
