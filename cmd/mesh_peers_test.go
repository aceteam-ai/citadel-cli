package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/tui/dashboard"
)

func TestMeshPeersFromNetworkCarriesProtocolAndDropsSelf(t *testing.T) {
	got := meshPeersFromNetwork([]network.PeerInfo{
		{Hostname: "me", IP: "100.64.0.1", Protocol: "wg-v1"},
		{Hostname: "a", IP: "100.64.0.2", Online: true, Protocol: "wg-v1-ts-pqh-v1", OS: "linux", DNSName: "a.example.test."},
	}, "100.64.0.1")
	if len(got) != 1 || got[0].Hostname != "a" || got[0].Protocol != "wg-v1-ts-pqh-v1" || !got[0].Online {
		t.Fatalf("got %+v", got)
	}
	// The projection must not grow beyond hostname, address, online, protocol.
	raw, _ := json.Marshal(got[0])
	if strings.Contains(string(raw), "linux") || strings.Contains(string(raw), "example.test") {
		t.Fatalf("extra fields exposed: %s", raw)
	}
}

func fakeWorkerWithPeers(t *testing.T, peers []status.MeshPeer) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mesh/peers" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(status.MeshPeersEnvelope{Source: status.MeshPeersSourceWorker, Peers: peers})
	}))
	t.Cleanup(srv.Close)
	pointProbeAtServer(t, srv)
}

func TestApplyPeerProtocolsUsesWorkerSessions(t *testing.T) {
	fakeWorkerWithPeers(t, []status.MeshPeer{
		{Hostname: "a", IP: "100.64.0.2", Online: true, Protocol: "wg-v1-ts-pqh-v1"},
		{Hostname: "b", IP: "100.64.0.3", Online: true, Protocol: "wg-v1"},
	})
	local := []network.PeerInfo{
		{Hostname: "a", IP: "100.64.0.2", Online: true, Protocol: "wg-v1"}, // CLI's own session: must not win
		{Hostname: "b", IP: "100.64.0.3", Online: true},
		{Hostname: "c", IP: "100.64.0.4", Online: true, Protocol: "wg-v1"}, // worker has no session
	}
	out, source := applyPeerProtocols(local)
	if source != peersSourceWorker {
		t.Fatalf("source = %q", source)
	}
	want := []string{"wg-v1-ts-pqh-v1", "wg-v1", ""}
	for i := range want {
		if out[i].Protocol != want[i] {
			t.Fatalf("peer %d protocol = %q, want %q", i, out[i].Protocol, want[i])
		}
	}
	if local[0].Protocol != "wg-v1" {
		t.Fatal("input slice was mutated")
	}
}

func TestApplyPeerProtocolsFallsBackToLocalWhenNoWorker(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler()) // worker predating the route
	t.Cleanup(srv.Close)
	pointProbeAtServer(t, srv)
	out, source := applyPeerProtocols([]network.PeerInfo{{Hostname: "a", IP: "100.64.0.2", Protocol: "wg-v1"}})
	if source != peersSourceLocal || out[0].Protocol != "wg-v1" {
		t.Fatalf("source=%q out=%+v", source, out)
	}
	if note := peersSourceNote(source); !strings.Contains(note, "no running worker") {
		t.Fatalf("note = %q", note)
	}
}

// TestStatusJSONShowsWorkerProtocol drives the same path gatherStatusData uses
// (probe, apply, project onto dashboard.PeerInfo) and checks the JSON an
// operator or canary script reads.
func TestStatusJSONShowsWorkerProtocol(t *testing.T) {
	fakeWorkerWithPeers(t, []status.MeshPeer{
		{Hostname: "a", IP: "100.64.0.2", Online: true, Protocol: "wg-v1-ts-pqh-v1"},
	})
	peers, source := applyPeerProtocols([]network.PeerInfo{{Hostname: "a", IP: "100.64.0.2", Online: true}})
	data := dashboard.StatusData{PeersSource: source}
	for _, p := range peers {
		data.Peers = append(data.Peers, dashboardPeerFrom(p))
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"protocol":"wg-v1-ts-pqh-v1"`, `"peersSource":"worker"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("JSON lacks %s: %s", want, raw)
		}
	}
}

// TestProbeWorkerMeshPeersRequiresWorkerSource pins the Source check: a reply
// that does not name the worker (a proxy, a different service on the port, or
// a future non-worker answer) must not be taken for the worker's sessions.
func TestProbeWorkerMeshPeersRequiresWorkerSource(t *testing.T) {
	for _, source := range []string{"", "local", "other"} {
		t.Run("source="+source, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(status.MeshPeersEnvelope{
					Source: source,
					Peers:  []status.MeshPeer{{Hostname: "a", IP: "100.64.0.2", Protocol: "wg-v1-ts-pqh-v1"}},
				})
			}))
			t.Cleanup(srv.Close)
			pointProbeAtServer(t, srv)
			if peers, ok := probeWorkerMeshPeers(); ok {
				t.Fatalf("accepted a reply with source %q: %+v", source, peers)
			}
			out, got := applyPeerProtocols([]network.PeerInfo{{Hostname: "a", IP: "100.64.0.2", Protocol: "wg-v1"}})
			if got != peersSourceLocal || out[0].Protocol != "wg-v1" {
				t.Fatalf("source=%q out=%+v", got, out)
			}
		})
	}
}

func TestPeersSourceConstantsMatchRoute(t *testing.T) {
	if peersSourceWorker != status.MeshPeersSourceWorker {
		t.Fatalf("dashboard worker source %q != route source %q", peersSourceWorker, status.MeshPeersSourceWorker)
	}
}
