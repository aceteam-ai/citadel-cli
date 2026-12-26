//go:build windows

package cirunner

import (
	"net/netip"

	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
)

// HostOnLinkPrefixes reads this Windows host's interface prefixes and its
// directly connected IPv4 and IPv6 routes (GetIpForwardTable2), normalized
// for the guest firewall. It is read fresh on every call, so a laptop that
// changed networks imports its current LAN.
func HostOnLinkPrefixes() ([]netip.Prefix, error) {
	list, err := egresspolicy.DefaultInterfacePrefixes()
	if err != nil {
		return nil, err
	}
	return NormalizeHostOnLink(list), nil
}

// RefreshHostWSLEgress imports the host's current on-link prefixes into the
// CI distro and runs the confinement probe there.
func RefreshHostWSLEgress(r WSLRunner, ciUser string) error {
	prefixes, err := HostOnLinkPrefixes()
	if err != nil {
		return err
	}
	return RefreshWSLEgress(r, ciUser, prefixes)
}
