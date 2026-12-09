//go:build !windows && !darwin

// internal/platform/process_owner_test.go
//
// Strict owner identity tests (citadel-cli#2162). procIdentity is injected, so
// the cases run on Linux without spawning processes; the last test uses this
// process and /proc.
package platform

import (
	"errors"
	"os"
	"testing"
)

// ProcessStartToken reads pid's kernel start time through the injectable
// process table. It lives here because only tests need the raw helper.
func ProcessStartToken(pid int) (int64, error) {
	start, _, err := procIdentity(pid)
	return int64(start), err
}

func TestProcessOwnerVerified(t *testing.T) {
	old := procIdentity
	t.Cleanup(func() { procIdentity = old })

	const liveStart = 424242
	table := func(pid int) (uint64, bool, error) {
		switch pid {
		case 1:
			return liveStart, true, nil
		case 2:
			return 0, false, os.ErrNotExist
		case 3:
			return liveStart, false, nil // zombie
		case 4:
			return 0, false, os.ErrPermission
		case 5:
			return liveStart + 1, true, nil
		}
		return 0, false, errors.New("unexpected pid")
	}
	procIdentity = table

	cases := []struct {
		name  string
		pid   int
		token int64
		want  bool
	}{
		{name: "pid zero", pid: 0, token: liveStart},
		{name: "pid negative", pid: -1, token: liveStart},
		{name: "token zero", pid: 1, token: 0},
		{name: "token negative", pid: 1, token: -1},
		{name: "gone process", pid: 2, token: liveStart},
		{name: "zombie", pid: 3, token: liveStart},
		{name: "permission denied", pid: 4, token: liveStart},
		{name: "matching token", pid: 1, token: liveStart, want: true},
		{name: "mismatching token", pid: 5, token: liveStart},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProcessOwnerVerified(tc.pid, tc.token); got != tc.want {
				t.Fatalf("ProcessOwnerVerified(%d, %d) = %v, want %v", tc.pid, tc.token, got, tc.want)
			}
		})
	}
}

func TestProcessOwnerVerifiedCurrentProcess(t *testing.T) {
	if _, _, err := procIdentity(os.Getpid()); err != nil {
		t.Skipf("this platform cannot read /proc for the current process: %v", err)
	}
	token := ProcessIdentityToken()
	if token == 0 {
		t.Fatal("ProcessIdentityToken returned 0 for the current process")
	}
	if got, err := ProcessStartToken(os.Getpid()); err != nil || got != token {
		t.Fatalf("ProcessStartToken = %d, %v; ProcessIdentityToken = %d", got, err, token)
	}
	if !ProcessOwnerVerified(os.Getpid(), token) {
		t.Fatal("the current process did not verify against its own identity token")
	}
	if ProcessOwnerVerified(os.Getpid(), token+1) {
		t.Fatal("a wrong start token verified")
	}
}
