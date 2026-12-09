package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/network"
)

func TestMeshPeerVerifier(t *testing.T) {
	ok := &network.PeerIdentity{SameOwner: true, StableID: "n1", OwnerID: "7"}
	cases := []struct {
		name string
		id   *network.PeerIdentity
		err  error
		want bool
	}{
		{"verified same-owner", ok, nil, true},
		{"whois error", nil, errors.New("no"), false},
		{"nil identity", nil, nil, false},
		{"other owner", &network.PeerIdentity{StableID: "n1", OwnerID: "7"}, nil, false},
		{"missing stable id", &network.PeerIdentity{SameOwner: true, OwnerID: "7"}, nil, false},
		{"missing owner id", &network.PeerIdentity{SameOwner: true, StableID: "n1"}, nil, false},
	}
	for _, c := range cases {
		v := meshPeerVerifier(func(context.Context, string) (*network.PeerIdentity, error) { return c.id, c.err })
		if got := v(context.Background(), "100.64.0.9:1"); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestStatusBindLAN(t *testing.T) {
	t.Setenv("CITADEL_STATUS_BIND_LAN", "")
	if statusBindLAN(false) {
		t.Fatal("default must not bind LAN")
	}
	if !statusBindLAN(true) {
		t.Fatal("flag must opt in")
	}
	t.Setenv("CITADEL_STATUS_BIND_LAN", "1")
	if !statusBindLAN(false) {
		t.Fatal("env must opt in")
	}
	t.Setenv("CITADEL_STATUS_BIND_LAN", "0")
	if statusBindLAN(false) {
		t.Fatal("0 must not opt in")
	}
}

func TestStatusVPNFailureDescribesConfiguredLocalScope(t *testing.T) {
	for _, surface := range []string{"Status", "Control"} {
		for _, tc := range []struct {
			name, env, want string
			flag            bool
		}{
			{name: "default", want: "local loopback listener only"},
			{name: "explicit off", env: "0", want: "local loopback listener only"},
			{name: "flag", flag: true, want: "local listener with LAN opt-in"},
			{name: "environment", env: "1", want: "local listener with LAN opt-in"},
		} {
			t.Run(surface+"/"+tc.name, func(t *testing.T) {
				t.Setenv("CITADEL_STATUS_BIND_LAN", tc.env)
				got := statusVPNFailureMessage(surface, statusBindLAN(tc.flag), errors.New("fixture listener unavailable"))
				want := surface + " server VPN listener failed (" + tc.want + "): fixture listener unavailable"
				if got != want || strings.Contains(got, "LAN-only") {
					t.Fatalf("got %q, want %q", got, want)
				}
			})
		}
	}
}

func TestMeshStatusReadVerifier(t *testing.T) {
	cases := []struct {
		name     string
		id       *network.PeerIdentity
		whoisErr error
		allow    map[string]bool
		loadErr  error
		want     bool
	}{
		{"same owner", &network.PeerIdentity{SameOwner: true, StableID: "peer-1", OwnerID: "owner-1"}, nil, nil, nil, true},
		{"allowlisted platform", &network.PeerIdentity{LoginName: "platform@example.invalid", StableID: "peer-2", OwnerID: "owner-2"}, nil, map[string]bool{"platform@example.invalid": true}, nil, true},
		{"cross owner", &network.PeerIdentity{LoginName: "other@example.invalid", StableID: "peer-3", OwnerID: "owner-3"}, nil, nil, nil, false},
		{"missing identity", &network.PeerIdentity{LoginName: "platform@example.invalid", OwnerID: "owner-2"}, nil, map[string]bool{"platform@example.invalid": true}, nil, false},
		{"WhoIs error", nil, errors.New("unavailable"), nil, nil, false},
		{"nil identity", nil, nil, nil, nil, false},
		{"allowlist error", &network.PeerIdentity{LoginName: "platform@example.invalid", StableID: "peer-2", OwnerID: "owner-2"}, nil, nil, errors.New("unavailable"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			verifier := meshStatusReadVerifier(
				func(context.Context, string) (*network.PeerIdentity, error) { return tc.id, tc.whoisErr },
				func() (map[string]bool, error) { return tc.allow, tc.loadErr },
			)
			if got := verifier(context.Background(), "100.64.0.2:1234"); got != tc.want {
				t.Fatalf("verified = %v, want %v", got, tc.want)
			}
		})
	}
}
