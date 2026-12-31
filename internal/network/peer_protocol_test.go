package network

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"tailscale.com/ipn/ipnstate"
)

// TestPeerInfoFromStatusProtocol pins that the session protocol the mesh
// library reports reaches PeerInfo unchanged, and that an absent one stays
// absent (no invented value) and is omitted from JSON.
func TestPeerInfoFromStatusProtocol(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
	}{
		{"unknown", ""},
		{"classic", ipnstate.ProtocolWireGuardV1},
		{"hybrid post-quantum", ipnstate.ProtocolWireGuardV1TSPQHybridV1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := peerInfoFromStatus(&ipnstate.PeerStatus{
				HostName:     "peer-a",
				Online:       true,
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.9")},
				Protocol:     tc.protocol,
			})
			if info.Protocol != tc.protocol {
				t.Fatalf("Protocol = %q, want %q", info.Protocol, tc.protocol)
			}
			if info.Hostname != "peer-a" || info.IP != "100.64.0.9" || !info.Online {
				t.Fatalf("other fields lost: %+v", info)
			}
		})
	}
}

// TestPeerInfoFromStatusExitNode pins that the exit-node fields come straight
// from the mesh library: ExitNode means selected, ExitNodeOption means the peer
// offers an approved exit route. Neither is invented, and both are omitted from
// JSON when false.
func TestPeerInfoFromStatusExitNode(t *testing.T) {
	cases := []struct {
		name             string
		selected, option bool
	}{
		{"neither", false, false},
		{"offered", false, true},
		{"selected", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := peerInfoFromStatus(&ipnstate.PeerStatus{
				HostName:       "peer-a",
				ExitNode:       tc.selected,
				ExitNodeOption: tc.option,
			})
			if info.ExitNode != tc.selected || info.ExitNodeOption != tc.option {
				t.Fatalf("exit node fields = %v/%v, want %v/%v", info.ExitNode, info.ExitNodeOption, tc.selected, tc.option)
			}
			raw, err := jsonMarshal(info)
			if err != nil {
				t.Fatal(err)
			}
			if contains(raw, `"exit_node"`) != tc.selected || contains(raw, `"exit_node_option"`) != tc.option {
				t.Fatalf("JSON = %s", raw)
			}
		})
	}
}

func TestPeerInfoProtocolJSONOmittedWhenEmpty(t *testing.T) {
	empty, err := jsonMarshal(PeerInfo{Hostname: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if contains(empty, `"protocol"`) {
		t.Fatalf("empty protocol must be omitted: %s", empty)
	}
	set, err := jsonMarshal(PeerInfo{Hostname: "a", Protocol: ipnstate.ProtocolWireGuardV1TSPQHybridV1})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(set, `"protocol":"wg-v1-ts-pqh-v1"`) {
		t.Fatalf("protocol missing from JSON: %s", set)
	}
}

func jsonMarshal(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
