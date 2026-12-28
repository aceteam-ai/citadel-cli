package network

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

func fakeMeshStatus(t *testing.T) *ipnstate.Status {
	t.Helper()
	hs := time.Date(2026, 12, 1, 11, 59, 30, 0, time.UTC)
	return &ipnstate.Status{
		BackendState: "Running",
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.1"), netip.MustParseAddr("fd7a::1")},
		Self:         &ipnstate.PeerStatus{UserID: 7},
		User: map[tailcfg.UserID]tailcfg.UserProfile{
			7: {LoginName: "owner@example.com"},
		},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): {
				HostName: "zeta", UserID: 7, Online: true,
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.3")},
				CurAddr:      "192.0.2.10:41641", Relay: "nyc",
				LastHandshake: hs, RxBytes: 100, TxBytes: 200,
			},
			key.NewNode().Public(): {
				HostName: "alpha", UserID: 7, Online: true,
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.2")},
				Relay:        "fra", RxBytes: 5, TxBytes: 6,
			},
			key.NewNode().Public(): {
				HostName: "beta", UserID: 7,
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.4")},
				PeerRelay:    "192.0.2.20:7000:5",
			},
			key.NewNode().Public(): {HostName: "idle", UserID: 7},
			key.NewNode().Public(): {HostName: "foreign", UserID: 9, CurAddr: "192.0.2.30:1"},
		},
	}
}

func TestBuildMeshStatusFixedSchema(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	marker := &MeshSessionMarker{LastCheckAt: now.Add(-10 * time.Second), LastMapUpdateAt: now.Add(-20 * time.Second)}
	r := BuildMeshStatus(fakeMeshStatus(t), marker, now)

	if r.SchemaVersion != MeshStatusSchemaVersion || r.GeneratedAt != "2026-12-01T12:00:00Z" {
		t.Fatalf("header = %d %q", r.SchemaVersion, r.GeneratedAt)
	}
	if !r.Tunnel.Up || r.Tunnel.Detail != "" || r.Tunnel.BackendState != "Running" {
		t.Errorf("tunnel = %+v", r.Tunnel)
	}
	if r.Tunnel.ControlPlane != string(MeshControlConnected) || r.Tunnel.LastMapUpdateAt != "2026-12-01T11:59:40Z" ||
		r.Tunnel.LastMapUpdateAgeSeconds == nil || *r.Tunnel.LastMapUpdateAgeSeconds != 20 {
		t.Errorf("control plane = %+v", r.Tunnel)
	}
	if !reflect.DeepEqual(r.Tunnel.IPs, []string{"100.64.0.1", "fd7a::1"}) {
		t.Errorf("ips = %v", r.Tunnel.IPs)
	}

	want := []MeshPeerStatus{
		{Name: "alpha", Owner: "owner@example.com", IPs: []string{"100.64.0.2"}, Online: true, Path: MeshPathRelay, RelayRegion: "fra", RxBytes: 5, TxBytes: 6},
		{Name: "beta", Owner: "owner@example.com", IPs: []string{"100.64.0.4"}, Path: MeshPathPeerRelay},
		{Name: "idle", Owner: "owner@example.com", IPs: []string{}, Path: MeshPathNone},
		{Name: "zeta", Owner: "owner@example.com", IPs: []string{"100.64.0.3"}, Online: true, Path: MeshPathDirect,
			Endpoint: "192.0.2.10:41641", LastHandshakeAt: "2026-12-01T11:59:30Z", RxBytes: 100, TxBytes: 200},
	}
	if !reflect.DeepEqual(r.Peers, want) {
		t.Errorf("peers:\n got %+v\nwant %+v", r.Peers, want)
	}

	// The JSON keys are the contract the desktop app reads.
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"schema_version", "generated_at", "tunnel", "peers"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing top-level key %q", k)
		}
	}
	tun := m["tunnel"].(map[string]any)
	for _, k := range []string{"up", "backend_state", "control_plane", "last_map_update_at", "last_map_update_age_seconds", "ips"} {
		if _, ok := tun[k]; !ok {
			t.Errorf("missing tunnel key %q", k)
		}
	}
	peer := m["peers"].([]any)[3].(map[string]any)
	for _, k := range []string{"name", "owner", "ips", "online", "path", "endpoint", "last_handshake_at", "rx_bytes", "tx_bytes"} {
		if _, ok := peer[k]; !ok {
			t.Errorf("missing peer key %q", k)
		}
	}
}

func TestBuildMeshStatusDownAndNil(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	r := BuildMeshStatus(&ipnstate.Status{BackendState: "NeedsLogin"}, nil, now)
	if r.Tunnel.Up || r.Tunnel.Detail != MeshTunnelDetailNotConnected || r.Tunnel.ControlPlane != string(MeshControlUnknown) {
		t.Errorf("down tunnel = %+v", r.Tunnel)
	}
	if r.Peers == nil || r.Tunnel.IPs == nil {
		t.Error("peers and ips must encode as [] not null")
	}
	r = BuildMeshStatus(nil, nil, now)
	if r.Tunnel.Up || r.Tunnel.Detail != MeshTunnelDetailUnavailable {
		t.Errorf("nil status tunnel = %+v", r.Tunnel)
	}
}

func TestNetworkServerMeshStatusUsesBackend(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s := &NetworkServer{backend: &fakeBackend{status: fakeMeshStatus(t)}}
	r, err := s.MeshStatus(context.Background(), nil, now)
	if err != nil || len(r.Peers) != 4 {
		t.Fatalf("MeshStatus = %d peers, %v", len(r.Peers), err)
	}
	s = &NetworkServer{backend: &fakeBackend{statusErr: errors.New("boom")}}
	if _, err := s.MeshStatus(context.Background(), nil, now); err == nil {
		t.Error("backend error not returned")
	}
	if _, err := (&NetworkServer{}).MeshStatus(context.Background(), nil, now); err == nil {
		t.Error("nil backend not refused")
	}
}
