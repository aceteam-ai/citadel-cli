package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
)

func meshStatusTestDeps(hasState, connected bool, statusErr error) meshStatusDeps {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	return meshStatusDeps{
		hasState:  func() bool { return hasState },
		reconnect: func(context.Context) (bool, error) { return connected, errors.New("secret.example.internal refused") },
		status: func(_ context.Context, m *network.MeshSessionMarker, n time.Time) (network.MeshStatusReport, error) {
			if statusErr != nil {
				return network.MeshStatusReport{}, statusErr
			}
			r := network.NewMeshStatusReport(m, n)
			r.Tunnel.Up = true
			r.Tunnel.IPs = []string{"100.64.0.1"}
			r.Peers = []network.MeshPeerStatus{{Name: "peer-a", IPs: []string{"100.64.0.2"}, Online: true,
				Path: network.MeshPathDirect, Endpoint: "192.0.2.1:41641", RxBytes: 3, TxBytes: 4}}
			return r, nil
		},
		marker: func() *network.MeshSessionMarker { return nil },
		now:    func() time.Time { return now },
	}
}

func TestCollectMeshStatusDownDetails(t *testing.T) {
	cases := []struct {
		name      string
		hasState  bool
		connected bool
		statusErr error
		detail    string
	}{
		{"no state", false, false, nil, network.MeshTunnelDetailNotLoggedIn},
		{"no reconnect", true, false, nil, network.MeshTunnelDetailNotConnected},
		{"status error", true, true, errors.New("secret.example.internal"), network.MeshTunnelDetailUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := collectMeshStatus(context.Background(), meshStatusTestDeps(tc.hasState, tc.connected, tc.statusErr))
			if r.Tunnel.Up || r.Tunnel.Detail != tc.detail {
				t.Errorf("tunnel = %+v, want detail %q", r.Tunnel, tc.detail)
			}
			var buf bytes.Buffer
			if err := writeMeshStatus(&buf, r, true); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(buf.String(), "secret.example.internal") {
				t.Errorf("error text leaked: %s", buf.String())
			}
		})
	}
}

func TestMeshStatusJSONWithFakeStatus(t *testing.T) {
	r := collectMeshStatus(context.Background(), meshStatusTestDeps(true, true, nil))
	var buf bytes.Buffer
	if err := writeMeshStatus(&buf, r, true); err != nil {
		t.Fatal(err)
	}
	var got network.MeshStatusReport
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("output is not the schema: %v\n%s", err, buf.String())
	}
	if got.SchemaVersion != network.MeshStatusSchemaVersion || !got.Tunnel.Up || got.Tunnel.ControlPlane != "unknown" {
		t.Errorf("tunnel = %+v", got.Tunnel)
	}
	if len(got.Peers) != 1 || got.Peers[0].Path != "direct" || got.Peers[0].Endpoint != "192.0.2.1:41641" {
		t.Errorf("peers = %+v", got.Peers)
	}

	buf.Reset()
	if err := writeMeshStatus(&buf, r, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Tunnel:", "up", "peer-a", "direct 192.0.2.1:41641"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("text output missing %q:\n%s", want, buf.String())
		}
	}
}
