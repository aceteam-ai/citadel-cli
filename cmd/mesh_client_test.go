package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/meshclient"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

// The stale claim that no node gateway proxies chat over the mesh must not come
// back in any user-facing string of the mesh commands.
func TestMeshChatHelpAndErrorsNoLongerClaimTheGatewayDoesNotProxyChat(t *testing.T) {
	text := strings.ToLower(meshCmd.Long + meshChatCmd.Long + meshChatCmd.Example + meshChatCmd.Short +
		meshChatGatewayHint("host", 8443, syscall.ECONNREFUSED) + meshChatGatewayHint("host", 8443, errors.New("x")))
	for _, stale := range []string{
		"no node gateway",
		"does not yet proxy",
		"no mesh-reachable chat endpoint",
		"issues/581",
		"currently fails with connection-refused",
	} {
		if strings.Contains(text, stale) {
			t.Errorf("stale text %q is back in mesh help/errors", stale)
		}
	}
	for _, want := range []string{"gateway", "--gateway-port", "--local"} {
		if !strings.Contains(text, want) {
			t.Errorf("mesh chat help should mention %q", want)
		}
	}
}

func TestMeshChatTargetsTheGatewayPortNotTheEnginePort(t *testing.T) {
	f := meshChatCmd.Flags().Lookup("gateway-port")
	if f == nil || f.DefValue != strconv.Itoa(defaultMeshGatewayPort) {
		t.Fatalf("mesh chat needs a --gateway-port defaulting to the gateway's port, got %+v", f)
	}
	if meshChatCmd.Flags().Lookup("local") == nil || meshChatCmd.Flags().Lookup("socket") == nil {
		t.Error("mesh chat needs --local and --socket")
	}
}

func TestMeshChatGatewayHintSeparatesNoGatewayFromUnverifiedPeer(t *testing.T) {
	noGW := meshChatGatewayHint("gpu-a", 8443, errors.New("serviceborrow: bootstrap peer 100.64.0.2 gateway cert: meshtransfer: dial status endpoint 100.64.0.2:8443: connection refused"))
	if !strings.Contains(noGW, "does not appear to run the node gateway on port 8443") || !strings.Contains(noGW, "citadel work --gateway") {
		t.Errorf("no-gateway hint: %s", noGW)
	}
	unverified := meshChatGatewayHint("gpu-a", 8443, errors.New("meshtransfer: peer 100.64.0.2 is not a same-owner mesh peer"))
	if strings.Contains(unverified, "does not appear to run") || !strings.Contains(unverified, "verified peer") {
		t.Errorf("identity failure must not be blamed on the gateway: %s", unverified)
	}
}

func TestPlanMeshChatSocketIsDenyByDefault(t *testing.T) {
	dir := trustedCfgDir(t)
	if p := planMeshChatSocket(dir, true); p.Enabled || p.Reason != "" {
		t.Errorf("no config must mean disabled and unremarkable: %+v", p)
	}
	if err := config.SaveMeshChat(dir, &config.MeshChat{}); err != nil {
		t.Fatal(err)
	}
	if p := planMeshChatSocket(dir, true); p.Enabled {
		t.Errorf("an empty allowlist must not enable the socket: %+v", p)
	}
	if err := config.SaveMeshChat(dir, &config.MeshChat{ClientSocketUIDs: []uint32{1001}, ClientSocketPath: "/run/c/s.sock", PeerGatewayPort: 9443}); err != nil {
		t.Fatal(err)
	}
	p := planMeshChatSocket(dir, true)
	if !p.Enabled || p.Path != "/run/c/s.sock" || p.Port != 9443 || len(p.UIDs) != 1 || p.UIDs[0] != 1001 {
		t.Errorf("configured plan wrong: %+v", p)
	}
	if p := planMeshChatSocket(dir, false); p.Enabled || !strings.Contains(p.Reason, "Linux") {
		t.Errorf("unsupported OS must refuse with a reason: %+v", p)
	}
	if got := planMeshChatSocket(trustedCfgDir(t), true).Path; !strings.HasSuffix(got, filepath.Join("mesh-chat", "client.sock")) {
		t.Errorf("default path %q", got)
	}
}

func TestPlanMeshChatSocketRefusesAnAllowlistOthersCanEdit(t *testing.T) {
	dir := trustedCfgDir(t)
	p := filepath.Join(dir, "mesh-chat.yaml")
	if err := os.WriteFile(p, []byte("client_socket_uids: [4242]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o666); err != nil {
		t.Fatal(err)
	}
	plan := planMeshChatSocket(dir, true)
	if plan.Enabled || plan.Reason == "" || len(plan.UIDs) != 0 {
		t.Errorf("a world-writable allowlist must not enable the socket: %+v", plan)
	}
}

func TestResolveMeshClientSocketPrefersFlagThenEnv(t *testing.T) {
	t.Setenv(meshClientSocketEnv, "/from/env.sock")
	if got, _ := resolveMeshClientSocket("/from/flag.sock"); got != "/from/flag.sock" {
		t.Errorf("flag must win: %q", got)
	}
	if got, _ := resolveMeshClientSocket(""); got != "/from/env.sock" {
		t.Errorf("env next: %q", got)
	}
}

func TestMeshChatSocketHintExplainsEachFailure(t *testing.T) {
	if h := meshChatSocketHint("/x.sock", syscall.ENOENT); !strings.Contains(h, "No mesh chat client socket") {
		t.Errorf("missing socket: %s", h)
	}
	if h := meshChatSocketHint("/x.sock", io.EOF); !strings.Contains(h, "client_socket_uids") {
		t.Errorf("refused: %s", h)
	}
}

type recordingGateway struct{ conn *serviceborrow.PeerConn }

func (g recordingGateway) Connect(context.Context, string) (*serviceborrow.PeerConn, error) {
	return g.conn, nil
}

// End to end through the real socket: the local process sends only a node name
// and a model, the node forwards to the verified peer.
func TestMeshChatLocalThroughTheClientSocket(t *testing.T) {
	if !meshclient.Supported {
		t.Skip("client socket is Linux only")
	}
	var peerSaw http.Header
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerSaw = r.Header.Clone()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hello from the peer"}}]}`)
	}))
	defer peer.Close()

	cfgDir, err := os.MkdirTemp("", "mcc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(cfgDir)
	if err := config.SaveMeshChat(cfgDir, &config.MeshChat{ClientSocketUIDs: []uint32{uint32(os.Getuid())}}); err != nil {
		t.Fatal(err)
	}
	resolve := func(_ context.Context, target string) (mesh.Peer, error) {
		if target != "gpu-a" {
			return mesh.Peer{}, mesh.ErrTargetNotFound
		}
		return mesh.Peer{Hostname: "gpu-a", IP: "100.64.0.2", Online: true}, nil
	}
	handler := meshclient.NewHandler(resolve, recordingGateway{&serviceborrow.PeerConn{HTTP: peer.Client(), BaseURL: peer.URL}})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startMeshChatClientSocket(ctx, cfgDir, handler, func(string, ...any) {})
	if done == nil {
		t.Fatal("socket not started")
	}
	sock := filepath.Join(cfgDir, "mesh-chat", "client.sock")
	deadline := time.Now().Add(3 * time.Second)
	var resp *http.Response
	for time.Now().Before(deadline) {
		reqCtx, c := context.WithTimeout(ctx, 2*time.Second)
		resp, err = doMeshChatLocal(reqCtx, sock, "gpu-a", "llama3", "hi")
		c()
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("local request failed: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "hello from the peer") {
		t.Fatalf("got %d %s", resp.StatusCode, b)
	}
	if peerSaw.Get("Authorization") != "" || peerSaw.Get(meshclient.TargetHeader) != "" {
		t.Errorf("credentials or the target header reached the peer: %v", peerSaw)
	}

	resp, err = doMeshChatLocal(ctx, sock, "nobody", "llama3", "hi")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown target: %d", resp.StatusCode)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("socket did not stop with the worker context")
	}
}

func TestStartMeshChatClientSocketDoesNothingWithoutAnAllowlist(t *testing.T) {
	dir := trustedCfgDir(t)
	if done := startMeshChatClientSocket(context.Background(), dir, http.NotFoundHandler(), func(string, ...any) {}); done != nil {
		t.Fatal("started a socket with no allowlist")
	}
	if _, err := os.Stat(filepath.Join(dir, "mesh-chat")); !os.IsNotExist(err) {
		t.Errorf("created the socket directory with no allowlist: %v", err)
	}
}

// trustedCfgDir is a temp config dir only this user can write, whatever the umask.
func trustedCfgDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o755); err != nil {
		t.Fatal(err)
	}
	return d
}
