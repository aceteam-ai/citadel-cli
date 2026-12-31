package browserurl

import (
	"net/netip"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
)

// TestBlockedAddrDelegatesToEgressPolicy pins that the browser guard's
// classifier is egresspolicy's, so the two lists cannot drift. The route and
// own-network tests live in internal/egresspolicy with the code.
func TestBlockedAddrDelegatesToEgressPolicy(t *testing.T) {
	for _, s := range []string{
		"9.9.9.9", "10.0.0.1", "100.64.0.1", "127.0.0.1", "169.254.169.254", "224.0.0.1",
		"255.255.255.255", "::1", "fe80::1", "fc00::1", "::ffff:10.0.0.1", "::ffff:9.9.9.9",
		"64:ff9b::a00:1", "64:ff9b::909:909", "2001:db8::1", "2606:4700:4700::1111",
	} {
		a := netip.MustParseAddr(s)
		if BlockedAddr(a) != egresspolicy.BlockedAddr(a) {
			t.Errorf("%s: browserurl and egresspolicy disagree", s)
		}
	}
}
