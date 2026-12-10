package cmd

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
)

// fakeNetmap serves a peer list that is empty until ready is reached, the way
// a fresh mesh connection reports no peers until its first netmap arrives.
type fakeNetmap struct {
	mu     sync.Mutex
	calls  int
	ready  int // calls before the first list appears
	first  []network.PeerInfo
	later  []network.PeerInfo // served from the call after first, if set
	err    error
	served int
}

func (f *fakeNetmap) peers(ctx context.Context) ([]network.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.calls <= f.ready {
		return nil, nil
	}
	f.served++
	if f.later != nil && f.served > 1 {
		return f.later, nil
	}
	return f.first, nil
}

func useFakeNetmap(t *testing.T, f *fakeNetmap, wait time.Duration) {
	t.Helper()
	oldFn, oldWait, oldPoll, oldRetry := peersFn, peerListWait, peerListPoll, peerRetryWait
	peersFn, peerListWait, peerListPoll, peerRetryWait = f.peers, wait, time.Millisecond, time.Millisecond
	t.Cleanup(func() { peersFn, peerListWait, peerListPoll, peerRetryWait = oldFn, oldWait, oldPoll, oldRetry })
}

var (
	nodeA      = network.PeerInfo{Hostname: "node-a", DNSName: "node-a-1.mesh.example.", IP: "100.64.0.5", Online: true}
	nodeB      = network.PeerInfo{Hostname: "node-b", DNSName: "node-b.mesh.example.", IP: "100.64.0.6", Online: true}
	nodeAStale = network.PeerInfo{Hostname: "node-a", DNSName: "node-a.mesh.example.", IP: "100.64.0.7", Online: false}
)

func TestResolvePeerWaitsForFirstPeerList(t *testing.T) {
	f := &fakeNetmap{ready: 5, first: []network.PeerInfo{nodeB, nodeA}}
	useFakeNetmap(t, f, 5*time.Second)
	ip, host, err := resolvePeer("node-b")
	if err != nil || ip != "100.64.0.6" || host != "node-b" {
		t.Fatalf("a peer list that arrives after start must resolve: %q %q %v (calls %d)", ip, host, err, f.calls)
	}
}

func TestResolvePeerRetriesOnceOnMiss(t *testing.T) {
	// The first list is partial; the named peer appears on the next read.
	f := &fakeNetmap{first: []network.PeerInfo{nodeB}, later: []network.PeerInfo{nodeB, nodeA}}
	useFakeNetmap(t, f, 5*time.Second)
	if ip, _, err := resolvePeer("node-a-1"); err != nil || ip != "100.64.0.5" {
		t.Fatalf("a miss on a partial list must be retried once: %q %v", ip, err)
	}
}

func TestResolvePeerHostnameAlias(t *testing.T) {
	// A peer's own status shows its OS hostname while peers list it under its
	// mesh name. The hostname is only a suggestion, never a resolution.
	nodeAOS := network.PeerInfo{Hostname: "node-a-1", DNSName: "node-a.mesh.example.", IP: "100.64.0.5", Online: true}
	nodeBOS := network.PeerInfo{Hostname: "node-b-1", DNSName: "node-b.mesh.example.", IP: "100.64.0.6", Online: true}
	f := &fakeNetmap{first: []network.PeerInfo{nodeAOS, nodeBOS}}
	useFakeNetmap(t, f, time.Second)
	ip, _, err := resolvePeer("node-a-1")
	if err == nil || !strings.Contains(err.Error(), "did you mean 'node-a'") {
		t.Fatalf("an OS hostname must suggest the mesh name: %q %v", ip, err)
	}
	if ip != "" {
		t.Fatalf("an OS hostname must not resolve to an IP: %q", ip)
	}
	if !errors.Is(err, errPeerNotFound) {
		t.Fatalf("an OS hostname miss must stay a not-found error: %v", err)
	}

	// Several peers reporting the same hostname get a suggestion list, not a
	// pick.
	f = &fakeNetmap{first: []network.PeerInfo{nodeAOS, {Hostname: "node-a-1", DNSName: "node-b.mesh.example.", IP: "100.64.0.6", Online: true}}}
	useFakeNetmap(t, f, time.Second)
	ip, _, err = resolvePeer("node-a-1")
	if err == nil || ip != "" || !strings.Contains(err.Error(), "did you mean 'node-a' or 'node-b'") {
		t.Fatalf("a shared hostname must list the mesh names it could mean: %q %v", ip, err)
	}
}

func TestResolvePeerHostnameNeverAliasesMeshOwner(t *testing.T) {
	gpu := network.PeerInfo{Hostname: "gpu-1", DNSName: "gpu.mesh.example.", IP: "100.64.0.20", Online: true}
	gpu1 := network.PeerInfo{Hostname: "gpu-1", DNSName: "gpu-1.mesh.example.", IP: "100.64.0.21", Online: true}

	// Only the mesh name "gpu" is listed: its reported hostname "gpu-1" must
	// not resolve through the mesh-name prefix to gpu's own IP.
	f := &fakeNetmap{first: []network.PeerInfo{gpu}}
	useFakeNetmap(t, f, time.Second)
	ip, _, err := resolvePeer("gpu-1")
	if err == nil || ip != "" {
		t.Fatalf("a hostname must not resolve through the mesh-name prefix: %q %v", ip, err)
	}
	if !strings.Contains(err.Error(), "did you mean 'gpu'") {
		t.Fatalf("a hostname miss must suggest the mesh name: %v", err)
	}

	// When the peer appears on the retry, the name resolves to its own IP
	// rather than the IP of the peer whose mesh name it starts with.
	f = &fakeNetmap{first: []network.PeerInfo{gpu}, later: []network.PeerInfo{gpu, gpu1}}
	useFakeNetmap(t, f, time.Second)
	if ip, name, err := resolvePeer("gpu-1"); err != nil || ip != "100.64.0.21" || name != "gpu-1" {
		t.Fatalf("a refreshed list must resolve the peer to its own IP: %q %q %v", ip, name, err)
	}
}

func TestResolvePeerEmptyListIsNotReady(t *testing.T) {
	f := &fakeNetmap{ready: 1 << 30}
	useFakeNetmap(t, f, 50*time.Millisecond)
	_, _, err := resolvePeer("node-a")
	if !errors.Is(err, errMeshNotReady) || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("an empty list after the wait must say the mesh is not ready: %v", err)
	}
	if f.calls < 2 {
		t.Fatalf("the list was not polled during the wait: %d calls", f.calls)
	}
	var out bytes.Buffer
	writePeerSuggestions(&out, nil, "")
	if strings.Contains(out.String(), "No other peers are currently online") || !strings.Contains(out.String(), "not ready") {
		t.Fatalf("an empty list must not be reported as no peers online: %q", out.String())
	}
}

func TestResolvePeerListErrorIsImmediate(t *testing.T) {
	f := &fakeNetmap{err: errors.New("not connected to network")}
	useFakeNetmap(t, f, 5*time.Second)
	start := time.Now()
	_, _, err := resolvePeer("node-a")
	if err == nil || !strings.Contains(err.Error(), "failed to get peers") || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("a failed peer list must be reported: %v", err)
	}
	if f.calls != 1 {
		t.Fatalf("a failed peer list must not be polled or retried: %d calls", f.calls)
	}
	if time.Since(start) > time.Second {
		t.Fatal("a failed peer list must not wait out the netmap timeout")
	}
}

func TestResolvePeerNames(t *testing.T) {
	f := &fakeNetmap{first: []network.PeerInfo{nodeA, nodeB}}
	useFakeNetmap(t, f, time.Second)
	for _, tc := range []struct{ in, ip, name string }{
		{"node-a-1", "100.64.0.5", "node-a-1"},               // its mesh name
		{"NODE-A-1", "100.64.0.5", "node-a-1"},               // case-insensitive
		{"node-a-1.mesh.example", "100.64.0.5", "node-a-1"},  // the full mesh name
		{"node-a-1.mesh.example.", "100.64.0.5", "node-a-1"}, // with the trailing dot
		{"node-b", "100.64.0.6", "node-b"},
	} {
		if ip, name, err := resolvePeer(tc.in); err != nil || ip != tc.ip || name != tc.name {
			t.Errorf("%s: got %q %q %v, want %s %s", tc.in, ip, name, err, tc.ip, tc.name)
		}
	}

	// The hostname a peer reports is only a suggestion, never a resolution.
	f = &fakeNetmap{first: []network.PeerInfo{nodeA, nodeB, {Hostname: "workstation", DNSName: "node-c.mesh.example.", IP: "100.64.0.9", Online: true}}}
	useFakeNetmap(t, f, time.Second)
	if ip, _, err := resolvePeer("workstation"); err == nil || !strings.Contains(err.Error(), "did you mean 'node-c'") {
		t.Errorf("a reported hostname must suggest the mesh name, not resolve: %q %v", ip, err)
	}

	// Another org member reports the real peer's mesh name as its hostname
	// while the real peer is offline: the real peer is still the one chosen.
	spoof := network.PeerInfo{Hostname: "node-b", DNSName: "other.mesh.example.", IP: "100.64.0.66", Online: true}
	offline := nodeB
	offline.Online = false
	f = &fakeNetmap{first: []network.PeerInfo{spoof, offline}}
	useFakeNetmap(t, f, time.Second)
	if ip, _, err := resolvePeer("node-b"); err != nil || ip != "100.64.0.6" {
		t.Errorf("a reported hostname must never win over the mesh name: %q %v", ip, err)
	}
	// With the real peer gone, the claim alone resolves to nothing.
	f = &fakeNetmap{first: []network.PeerInfo{spoof}}
	useFakeNetmap(t, f, time.Second)
	if ip, _, err := resolvePeer("node-b"); err == nil || ip != "" {
		t.Errorf("a reported hostname alone must not resolve: %q %v", ip, err)
	}
	// A peer with no mesh name is reachable only by IP.
	f = &fakeNetmap{first: []network.PeerInfo{{Hostname: "lone", IP: "100.64.0.8", Online: true}}}
	useFakeNetmap(t, f, time.Second)
	if ip, _, err := resolvePeer("lone"); err == nil || ip != "" {
		t.Errorf("a peer with no mesh name must not resolve by hostname: %q %v", ip, err)
	}

	// A prefix that fits two peers is ambiguous even if only one is online.
	f = &fakeNetmap{first: []network.PeerInfo{nodeA, offline}}
	useFakeNetmap(t, f, time.Second)
	if _, _, err := resolvePeer("node"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("an ambiguous prefix must not pick a peer: %v", err)
	}

	// A longer name than any peer's suggests the peer it starts with.
	if _, _, err := resolvePeer("node-b-7"); err == nil || !strings.Contains(err.Error(), "did you mean 'node-b'") {
		t.Errorf("a near miss must suggest the peer: %v", err)
	}
}

func TestWritePeerSuggestionsShowsMeshNames(t *testing.T) {
	var out bytes.Buffer
	writePeerSuggestions(&out, []network.PeerInfo{nodeA, nodeB, {Hostname: "me", IP: "100.64.0.1", Online: true}}, "100.64.0.1")
	got := out.String()
	if !strings.Contains(got, "node-a-1 (100.64.0.5), reports hostname node-a") || !strings.Contains(got, "node-b (100.64.0.6)\n") || strings.Contains(got, "100.64.0.1") {
		t.Fatalf("suggestions: %q", got)
	}
	out.Reset()
	writePeerSuggestions(&out, []network.PeerInfo{nodeAStale}, "")
	if !strings.Contains(out.String(), "No other peers are currently online") {
		t.Fatalf("a listed but offline mesh is not 'not ready': %q", out.String())
	}
}

func TestSocksDialNeverRewrites(t *testing.T) {
	// A peer reports another's name, and one reports "localhost": neither
	// claim may redirect a connection. Every address is dialed as given.
	f := &fakeNetmap{ready: 3, first: []network.PeerInfo{
		nodeA, nodeB,
		{Hostname: "localhost", DNSName: "other.mesh.example.", IP: "100.64.0.66", Online: true},
		{Hostname: "printer", DNSName: "other2.mesh.example.", IP: "100.64.0.67", Online: true},
	}}
	useFakeNetmap(t, f, 5*time.Second)
	var dialed []string
	dial := firstPeerListDialer(func(ctx context.Context, netw, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errors.New("not dialing in a test")
	})
	addrs := []string{"localhost:3000", "node-a:7861", "printer:631", "node-a-1:7861", "example.com:443", "100.64.0.9:22"}
	for _, addr := range addrs {
		_, _ = dial(context.Background(), "tcp", addr)
	}
	if strings.Join(dialed, " ") != strings.Join(addrs, " ") {
		t.Fatalf("socks dial targets = %v, want %v", dialed, addrs)
	}
	if f.served == 0 {
		t.Fatal("the first bare name did not wait for the peer list")
	}
}

func TestSocksDialWaitsForPeersOnlyOnce(t *testing.T) {
	// A mesh with no other peers: the first bare name waits out the netmap
	// timeout; later ones, and localhost always, dial at once.
	f := &fakeNetmap{ready: 1 << 30}
	useFakeNetmap(t, f, 50*time.Millisecond)
	dial := firstPeerListDialer(func(ctx context.Context, netw, addr string) (net.Conn, error) {
		return nil, errors.New("not dialing in a test")
	})
	start := time.Now()
	_, _ = dial(context.Background(), "tcp", "localhost:3000")
	if f.calls != 0 || time.Since(start) > 40*time.Millisecond {
		t.Fatalf("localhost waited for the peer list: %d reads in %s", f.calls, time.Since(start))
	}
	_, _ = dial(context.Background(), "tcp", "node-b:80")
	before := f.calls
	start = time.Now()
	for i := 0; i < 5; i++ {
		_, _ = dial(context.Background(), "tcp", "node-b:80")
	}
	if before == 0 || f.calls != before || time.Since(start) > 40*time.Millisecond {
		t.Fatalf("later dials waited again: %d reads before, %d after, in %s", before, f.calls, time.Since(start))
	}
}
