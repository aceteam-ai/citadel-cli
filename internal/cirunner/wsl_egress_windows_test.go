//go:build windows

package cirunner

import (
	"reflect"
	"testing"
)

// TestHostOnLinkPrefixesAreNormalized reads the real host route table: the
// result must already be in the form the guest accepts, so the host never
// passes a list the distro refuses.
func TestHostOnLinkPrefixesAreNormalized(t *testing.T) {
	got, err := HostOnLinkPrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, NormalizeHostOnLink(got)) {
		t.Fatalf("not normalized: %v", got)
	}
	if len(got) == 0 {
		t.Skip("no on-link prefixes on this host")
	}
	parsed, err := ParseHostOnLink(EncodeHostOnLink(got))
	if err != nil || !reflect.DeepEqual(parsed, got) {
		t.Fatalf("guest would refuse the host list: %v %v", parsed, err)
	}
}
