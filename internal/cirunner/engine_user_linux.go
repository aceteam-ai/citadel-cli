//go:build linux

package cirunner

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"time"
)

// The job account's Podman process and any helpers must live in its own
// slice, not the root supervisor's cgroup. The reset kills that entire slice.
func wrapPodmanUserCommand(ctx context.Context, cmd *exec.Cmd, uid, gid uint32, home string) (*exec.Cmd, error) {
	if cmd.Path == "" || uid == 0 || gid == 0 || home == "" {
		return nil, errors.New("invalid CI job account command")
	}
	u := strconv.FormatUint(uint64(uid), 10)
	g := strconv.FormatUint(uint64(gid), 10)
	args := []string{"--scope", "--quiet", "--collect", "--slice=user-" + u + ".slice", "--uid=" + u, "--gid=" + g,
		"--setenv=HOME=" + home, "--setenv=XDG_RUNTIME_DIR=/run/user/" + u,
		"--setenv=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/" + u + "/bus", "--", cmd.Path}
	args = append(args, cmd.Args[1:]...)
	wrapped := exec.CommandContext(ctx, "systemd-run", args...)
	// A job can leave a helper holding the output pipe after systemd-run exits.
	wrapped.WaitDelay = 2 * time.Second
	wrapped.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	return wrapped, nil
}
