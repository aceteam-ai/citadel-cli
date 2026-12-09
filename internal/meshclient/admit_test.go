package meshclient

import (
	"os"
	"testing"
)

func TestAdmitIsAnExplicitAllowlist(t *testing.T) {
	if Admit(1000, nil) || Admit(0, []uint32{}) {
		t.Error("an empty allowlist must admit nobody, including root and the node's own user")
	}
	if !Admit(1001, []uint32{1000, 1001}) {
		t.Error("a listed uid must be admitted")
	}
	if Admit(1002, []uint32{1000, 1001}) {
		t.Error("an unlisted uid must be refused")
	}
}

func TestSocketModesDependOnWhoMustReachIt(t *testing.T) {
	const owner = 1000
	cases := []struct {
		allowed    []uint32
		dir, sock  os.FileMode
		wantReason string
	}{
		{[]uint32{owner}, 0o700, 0o600, "only the node's own user"},
		{[]uint32{owner, owner}, 0o700, 0o600, "own user twice"},
		{[]uint32{2000}, 0o711, 0o666, "another user must reach it"},
		{[]uint32{owner, 2000}, 0o711, 0o666, "own user plus another"},
		{nil, 0o711, 0o666, "empty is refused elsewhere"},
	}
	for _, c := range cases {
		d, s := SocketModes(c.allowed, owner)
		if d != c.dir || s != c.sock {
			t.Errorf("%s: got %o/%o want %o/%o", c.wantReason, d, s, c.dir, c.sock)
		}
	}
}
