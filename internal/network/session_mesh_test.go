package network

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// fakeMeshSource stands in for the worker's tsnet: one self node, one peer,
// and dials to the peer's mesh address land on a local echo listener.
type fakeMeshSource struct {
	peerAddr string // mesh ip:port the client dials
	target   string // local listener it maps to
	dialed   []string
}

func (f *fakeMeshSource) BackendStatus(context.Context) (*ipnstate.Status, error) {
	peerKey := key.NewNode().Public()
	return &ipnstate.Status{
		BackendState: "Running",
		Self: &ipnstate.PeerStatus{
			HostName:     "worker-node",
			DNSName:      "worker-node.mesh.example.",
			TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.2")},
		},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			peerKey: {
				ID:           tailcfg.StableNodeID("peer-1"),
				HostName:     "gpu-node-1",
				DNSName:      "gpu-node-1.mesh.example.",
				Online:       true,
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.7")},
			},
		},
	}, nil
}

func (f *fakeMeshSource) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	f.dialed = append(f.dialed, addr)
	if addr != f.peerAddr {
		return nil, io.EOF
	}
	var d net.Dialer
	return d.DialContext(ctx, network, f.target)
}

func startEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

func startFakeWorkerSession(t *testing.T, dir string, src SessionMeshSource) {
	t.Helper()
	ln, err := ListenSessionControl(dir)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	RegisterSessionMeshRoutes(mux, src)
	mux.HandleFunc("GET /citadel/session/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"worker"}`))
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close(); CloseSessionControl(ln, dir) })
}

type fileSnap struct {
	data    []byte
	modTime time.Time
	mode    os.FileMode
}

func snapshotDir(t *testing.T, dir string) map[string]fileSnap {
	t.Helper()
	out := map[string]fileSnap{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		s := fileSnap{modTime: fi.ModTime(), mode: fi.Mode()}
		if fi.Mode().IsRegular() {
			if s.data, err = os.ReadFile(p); err != nil {
				return err
			}
		}
		out[p] = s
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func assertDirUnchanged(t *testing.T, before, after map[string]fileSnap) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("state dir entries changed: %d before, %d after", len(before), len(after))
	}
	for p, b := range before {
		a, ok := after[p]
		if !ok {
			t.Fatalf("%s disappeared", p)
		}
		if !bytes.Equal(a.data, b.data) || !a.modTime.Equal(b.modTime) || a.mode != b.mode {
			t.Fatalf("%s changed", p)
		}
	}
}

func seedWorkerState(t *testing.T, dir string) {
	t.Helper()
	for name, body := range map[string]string{
		"tailscaled.state":    `{"_machinekey":"worker-owned"}`,
		"tailscaled.log.conf": "worker log config",
		"tailscaled.log1.txt": "worker log",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func preferAttachForTest(t *testing.T) {
	t.Helper()
	prev := preferWorkerSession.Load()
	preferWorkerSession.Store(true)
	t.Cleanup(func() { preferWorkerSession.Store(prev) })
}

// A second process (proxy, socks, connect) beside a running worker rides the
// worker's session and leaves the worker's state dir byte-identical.
func TestWorkerSessionClientLeavesStateDirUntouched(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixed global named pipe cannot be isolated in parallel tests")
	}
	dir := t.TempDir()
	seedWorkerState(t, dir)
	src := &fakeMeshSource{peerAddr: "100.64.0.7:11434", target: startEcho(t)}
	startFakeWorkerSession(t, dir, src)
	preferAttachForTest(t)

	before := snapshotDir(t, dir)

	srv := NewServer(ServerConfig{StateDir: dir, Hostname: "second-process"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Connect(ctx, ""); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if srv.Mode() != ModeWorkerSession {
		t.Fatalf("mode = %q, want %q", srv.Mode(), ModeWorkerSession)
	}
	if ip, err := srv.GetIPv4(); err != nil || ip != "100.64.0.2" {
		t.Fatalf("GetIPv4 = %q, %v; want the worker's address", ip, err)
	}
	peers, err := srv.GetPeers(ctx)
	if err != nil || len(peers) != 1 {
		t.Fatalf("GetPeers = %v, %v", peers, err)
	}

	for _, target := range []string{"100.64.0.7:11434", "gpu-node-1:11434", "gpu-node-1.mesh.example:11434"} {
		conn, err := srv.Dial(ctx, "tcp", target)
		if err != nil {
			t.Fatalf("Dial %s: %v", target, err)
		}
		msg := []byte("hello through the worker " + target)
		if _, err := conn.Write(msg); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, msg) {
			t.Fatalf("echo via %s = %q, %v", target, got, err)
		}
		conn.Close()
	}
	for _, d := range src.dialed {
		if d != "100.64.0.7:11434" {
			t.Fatalf("worker was asked to dial %q; names must resolve client-side", d)
		}
	}

	if _, err := srv.Listen("tcp", ":80"); err == nil {
		t.Fatal("Listen succeeded without a mesh identity")
	}
	if err := srv.Disconnect(); err != nil {
		t.Fatal(err)
	}
	assertDirUnchanged(t, before, snapshotDir(t, dir))
}

// The worker dials only mesh ip:port on a client's behalf.
func TestWorkerSessionDialRejectsNonMeshTargets(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:22", "192.168.1.5:80", "example.com:443", "100.64.0.7:0", "100.64.0.7"} {
		if err := validateSessionDialAddr(addr); err == nil {
			t.Errorf("validateSessionDialAddr(%q) accepted", addr)
		}
	}
	for _, addr := range []string{"100.64.0.7:80", "[fd7a:115c:a1e0::7]:80"} {
		if err := validateSessionDialAddr(addr); err != nil {
			t.Errorf("validateSessionDialAddr(%q) = %v", addr, err)
		}
	}
}

// With the worker lock held and no reachable session endpoint, an attaching
// client refuses before any tsnet starts, so nothing in the dir is written.
func TestWorkerSessionClientRefusesWhileWorkerLockHeld(t *testing.T) {
	dir := t.TempDir()
	seedWorkerState(t, dir)
	preferAttachForTest(t)
	prev := workerLockHeld
	workerLockHeld = func(string) (bool, int) { return true, 4242 }
	t.Cleanup(func() { workerLockHeld = prev })

	before := snapshotDir(t, dir)
	srv := NewServer(ServerConfig{StateDir: dir})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := srv.Connect(ctx, "")
	if err == nil || !strings.Contains(err.Error(), "pid 4242") {
		t.Fatalf("Connect = %v; want a refusal naming the worker", err)
	}
	assertDirUnchanged(t, before, snapshotDir(t, dir))
}

// Callers that did not opt in keep the old selection exactly.
func TestSelectClientBackendWithoutPreferenceIsUnchanged(t *testing.T) {
	dir := t.TempDir()
	prev := workerLockHeld
	workerLockHeld = func(string) (bool, int) { return true, 1 }
	t.Cleanup(func() { workerLockHeld = prev })
	mode, err := selectClientBackend(dir, false)
	if err != nil || mode != ModeUserspace {
		t.Fatalf("selectClientBackend(no preference) = %q, %v", mode, err)
	}
	workerLockHeld = func(string) (bool, int) { return false, 0 }
	mode, err = selectClientBackend(dir, true)
	if err != nil || mode != ModeUserspace {
		t.Fatalf("selectClientBackend(no worker) = %q, %v", mode, err)
	}
}
