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
	if _, _, err := resolvePeer("node-a"); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("a failed peer list must be reported: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("a failed peer list must not wait out the netmap timeout")
	}
}

func TestResolvePeerNames(t *testing.T) {
	f := &fakeNetmap{first: []network.PeerInfo{nodeA, nodeB}}
	useFakeNetmap(t, f, time.Second)
	for _, tc := range []struct{ in, ip string }{
		{"node-a", "100.64.0.5"},                 // its hostname
		{"node-a-1", "100.64.0.5"},               // its mesh name, an alias
		{"NODE-A-1", "100.64.0.5"},               // case-insensitive
		{"node-a-1.mesh.example", "100.64.0.5"},  // the full mesh name
		{"node-a-1.mesh.example.", "100.64.0.5"}, // with the trailing dot
		{"node-b", "100.64.0.6"},
	} {
		if ip, _, err := resolvePeer(tc.in); err != nil || ip != tc.ip {
			t.Errorf("%s: got %q %v, want %s", tc.in, ip, err, tc.ip)
		}
	}

	// A name that is a stale peer's mesh name and a live peer's hostname fits
	// both, so the one online is meant; with both online it is ambiguous.
	f = &fakeNetmap{first: []network.PeerInfo{nodeA, nodeAStale}}
	useFakeNetmap(t, f, time.Second)
	if ip, _, err := resolvePeer("node-a"); err != nil || ip != "100.64.0.5" {
		t.Errorf("a name two peers answer to must resolve to the one online: %q %v", ip, err)
	}
	live := nodeAStale
	live.Online = true
	f = &fakeNetmap{first: []network.PeerInfo{nodeA, live}}
	useFakeNetmap(t, f, time.Second)
	if _, _, err := resolvePeer("node-a"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("a name two online peers answer to must be ambiguous: %v", err)
	}

	// Two peers share a hostname and neither is named that on the mesh: only
	// one is online, so that one is meant.
	stale := nodeAStale
	stale.DNSName = "node-a-2.mesh.example."
	f = &fakeNetmap{first: []network.PeerInfo{nodeA, stale}}
	useFakeNetmap(t, f, time.Second)
	if ip, _, err := resolvePeer("node-a"); err != nil || ip != "100.64.0.5" {
		t.Errorf("a shared hostname must resolve to the one online peer: %q %v", ip, err)
	}

	// Both online: ambiguous, and the error names the mesh names to use.
	stale.Online = true
	f = &fakeNetmap{first: []network.PeerInfo{nodeA, stale}}
	useFakeNetmap(t, f, time.Second)
	if _, _, err := resolvePeer("node-a"); err == nil || !strings.Contains(err.Error(), "node-a-1") || !strings.Contains(err.Error(), "node-a-2") {
		t.Errorf("an ambiguous hostname must list the mesh names: %v", err)
	}

	// A prefix that fits two peers is ambiguous rather than a coin flip.
	f = &fakeNetmap{first: []network.PeerInfo{nodeA, nodeB}}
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
	if !strings.Contains(got, "node-a (100.64.0.5), mesh name node-a-1") || !strings.Contains(got, "node-b (100.64.0.6)\n") || strings.Contains(got, "me (") {
		t.Fatalf("suggestions: %q", got)
	}
	out.Reset()
	writePeerSuggestions(&out, []network.PeerInfo{nodeAStale}, "")
	if !strings.Contains(out.String(), "No other peers are currently online") {
		t.Fatalf("a listed but offline mesh is not 'not ready': %q", out.String())
	}
}

func TestSocksDialResolvesBareMeshNames(t *testing.T) {
	f := &fakeNetmap{ready: 3, first: []network.PeerInfo{nodeA, nodeB}}
	useFakeNetmap(t, f, 5*time.Second)
	var dialed []string
	dial := meshNameDialer(func(ctx context.Context, netw, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errors.New("not dialing in a test")
	})
	ctx := context.Background()
	for _, addr := range []string{"node-a-1:7861", "node-a:7861", "unknown:80", "example.com:443", "100.64.0.9:22"} {
		_, _ = dial(ctx, "tcp", addr)
	}
	want := []string{"100.64.0.5:7861", "100.64.0.5:7861", "unknown:80", "example.com:443", "100.64.0.9:22"}
	if strings.Join(dialed, " ") != strings.Join(want, " ") {
		t.Fatalf("socks dial targets = %v, want %v", dialed, want)
	}
}

func TestSocksDialWaitsForPeersOnlyOnce(t *testing.T) {
	// A mesh with no other peers: the first bare name waits out the netmap
	// timeout, later ones read the list once and dial as given.
	f := &fakeNetmap{ready: 1 << 30}
	useFakeNetmap(t, f, 50*time.Millisecond)
	dial := meshNameDialer(func(ctx context.Context, netw, addr string) (net.Conn, error) {
		return nil, errors.New("not dialing in a test")
	})
	_, _ = dial(context.Background(), "tcp", "localhost:3000")
	before := f.calls
	start := time.Now()
	for i := 0; i < 5; i++ {
		_, _ = dial(context.Background(), "tcp", "localhost:3000")
	}
	if f.calls-before != 5 || time.Since(start) > 40*time.Millisecond {
		t.Fatalf("later dials waited again: %d reads in %s", f.calls-before, time.Since(start))
	}
}
