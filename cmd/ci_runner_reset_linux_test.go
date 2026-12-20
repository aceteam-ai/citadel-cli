//go:build linux

package cmd

import (
	"context"
	"os/user"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
)

func TestCIStatusUIDMatchIncludesSavedAndSubordinate(t *testing.T) {
	ranges := []cirunner.IDRange{{First: 990, Last: 990}, {First: 100000, Last: 165535}}
	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"Name:\tworker\nUid:\t1001\t1001\t990\t1001\n", true},
		{"Uid:\t1001\t100001\t1001\t1001\n", true},
		{"Uid:\t1001\t1001\t1001\t1001\n", false},
		{"Uid:\t1001\t1001\n", false},
	} {
		if got := ciStatusHasUID([]byte(tc.status), ranges); got != tc.want {
			t.Errorf("status %q: got %t, want %t", tc.status, got, tc.want)
		}
	}
}

func TestCIUserCommandUsesValidScopeOptions(t *testing.T) {
	ci := &user.User{Uid: "990", Gid: "991", HomeDir: "/var/lib/citadel-ci"}
	cmd := newCIUserCommand(context.Background(), ci, "podman", "ps")
	args := strings.Join(cmd.Args, " ")
	if !strings.Contains(args, "--scope") || !strings.Contains(args, "--slice=user-990.slice") {
		t.Fatalf("CI command is outside its user slice: %s", args)
	}
	if strings.Contains(args, "--pipe") || strings.Contains(args, "--pty") {
		t.Fatalf("systemd-run refuses pipe and pty with scope: %s", args)
	}
	if cmd.WaitDelay <= 0 {
		t.Fatal("job command must bound inherited output pipe waits")
	}
}
