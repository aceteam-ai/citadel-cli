package pairingdisplay

import (
	"strings"
	"testing"
)

func TestPipeNameForStateDir(t *testing.T) {
	if got := pipeNameForStateDir(""); got != "" {
		t.Fatalf("empty state dir: got %q, want empty", got)
	}
	a := pipeNameForStateDir("/srv/citadel-node")
	if !strings.HasPrefix(a, pipePrefix) {
		t.Fatalf("name %q lacks prefix %q", a, pipePrefix)
	}
	if b := pipeNameForStateDir("/srv/citadel-node"); a != b {
		t.Fatalf("not deterministic: %q vs %q", a, b)
	}
	// Windows paths are case insensitive, so case must not change the name.
	if b := pipeNameForStateDir("/SRV/Citadel-Node"); a != b {
		t.Fatalf("case changed the name: %q vs %q", a, b)
	}
	if b := pipeNameForStateDir("/srv/citadel-node/"); a != b {
		t.Fatalf("trailing separator changed the name: %q vs %q", a, b)
	}
	if b := pipeNameForStateDir("/srv/other-node"); a == b {
		t.Fatalf("different dirs share a name %q", a)
	}
	// The digest stands in for the path; the path itself never appears.
	if strings.Contains(a, "citadel-node") {
		t.Fatalf("name %q leaks the path", a)
	}
}

func TestPipeSDDLGrantsOnlyOwnerAndAdministrators(t *testing.T) {
	const owner = "S-1-5-21-1-2-3-1001"
	got := pipeSDDL(owner)
	want := "D:P(A;;GA;;;S-1-5-21-1-2-3-1001)(A;;GA;;;BA)"
	if got != want {
		t.Fatalf("pipeSDDL = %q, want %q", got, want)
	}
	// Protected (no inheritance) and no grant to Everyone, Users or
	// Authenticated Users.
	if !strings.HasPrefix(got, "D:P") {
		t.Fatalf("DACL is not protected: %q", got)
	}
	for _, broad := range []string{";WD)", ";BU)", ";AU)", ";IU)"} {
		if strings.Contains(got, broad) {
			t.Fatalf("DACL %q grants a broad group %s", got, broad)
		}
	}
}

func TestPipeServerAllowed(t *testing.T) {
	const (
		client = "S-1-5-21-1-2-3-1001"
		owner  = "S-1-5-21-1-2-3-1002"
		other  = "S-1-5-21-1-2-3-1003"
	)
	cases := []struct {
		name                     string
		server, client, dirOwner string
		want                     bool
	}{
		{"same account", client, client, "", true},
		{"same account, case differs", strings.ToLower(client), client, "", true},
		{"LocalSystem service", localSystemSID, client, "", true},
		{"Administrators owner", administratorsSID, client, "", true},
		{"node dir owner", owner, client, owner, true},
		{"other account", other, client, owner, false},
		{"other account, dir owner unknown", other, client, "", false},
		{"unknown server", "", client, owner, false},
	}
	for _, c := range cases {
		if got := pipeServerAllowed(c.server, c.client, c.dirOwner); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
