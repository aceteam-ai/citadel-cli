package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/network"
)

func TestExitNodeLabel(t *testing.T) {
	cases := []struct {
		peer network.PeerInfo
		want string
	}{
		{network.PeerInfo{}, ""},
		{network.PeerInfo{ExitNodeOption: true}, " [exit node: available]"},
		{network.PeerInfo{ExitNode: true, ExitNodeOption: true}, " [exit node: in use]"},
		{network.PeerInfo{ExitNode: true}, " [exit node: in use]"},
	}
	for _, tc := range cases {
		if got := exitNodeLabel(tc.peer); got != tc.want {
			t.Errorf("exitNodeLabel(%+v) = %q, want %q", tc.peer, got, tc.want)
		}
	}
}

// TestDashboardPeerFromCarriesExitNode pins the `citadel status --json` shape:
// the exit-node fields reach the dashboard entry and are omitted when false.
func TestDashboardPeerFromCarriesExitNode(t *testing.T) {
	raw, err := json.Marshal(dashboardPeerFrom(network.PeerInfo{Hostname: "a", ExitNodeOption: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"exitNodeOption":true`) || strings.Contains(string(raw), `"exitNode":`) {
		t.Fatalf("JSON = %s", raw)
	}
	raw, err = json.Marshal(dashboardPeerFrom(network.PeerInfo{Hostname: "a"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "exitNode") {
		t.Fatalf("false exit-node fields must be omitted: %s", raw)
	}
}
