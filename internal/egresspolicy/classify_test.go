package egresspolicy

import (
	"net/netip"
	"testing"
)

func TestBlockedAddrStripsIPv6Zone(t *testing.T) {
	for _, addr := range []string{
		"64:ff9b::a00:1%eth0",
		"fec0::1%eth0",
		"2002::1%eth0",
		"2001::1%eth0",
		"::ffff:10.0.0.1%eth0",
		"::ffff:0:10.0.0.1%eth0",
		"192.88.99.1",
	} {
		if !BlockedAddr(netip.MustParseAddr(addr)) {
			t.Errorf("zoned special-use address %s was allowed", addr)
		}
	}
}
