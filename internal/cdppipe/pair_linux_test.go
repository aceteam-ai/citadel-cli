package cdppipe

import (
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNewPairReachesOnlyTheChildItIsGivenTo(t *testing.T) {
	in, out, child, err := NewPair()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer out.Close()
	for _, f := range child {
		flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC == 0 {
			t.Fatalf("descriptor is inheritable: flags=%d err=%v", flags, err)
		}
	}

	// A sibling started while the pair is open sees neither descriptor.
	list, err := exec.Command("sh", "-c", "ls -l /proc/$$/fd").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(list), "socket:") {
		t.Fatalf("an unrelated child inherited a socket:\n%s", list)
	}

	// The child reads commands on 3 and answers on 4.
	cmd := exec.Command("sh", "-c", "cat <&3 >&4")
	cmd.ExtraFiles = child
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, f := range child {
		f.Close()
	}
	if _, err := out.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := in.Read(buf); err != nil || string(buf) != "ping" {
		t.Fatalf("read %q, %v", buf, err)
	}
	out.Close() // end of input ends the child
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}
