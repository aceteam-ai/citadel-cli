//go:build linux

package jobs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	shellCgroupRoot      = "/sys/fs/cgroup"
	shellCgroupDrainWait = 10 * time.Second
)

// shellCgroup contains a shell job in its own cgroup v2 directory, created
// below the worker's cgroup. A service stop therefore still ends the job.
type shellCgroup struct {
	path string
	dir  *os.File
}

func openShellContainment() (shellContainment, error) {
	self, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, err
	}
	return openShellCgroup(shellCgroupRoot, string(self))
}

// openShellCgroup creates the job's cgroup, or fails when the worker has no
// cgroup v2 directory it may create children in, or the kernel has no
// cgroup.kill, the one operation that ends a cgroup without racing forks.
func openShellCgroup(root, self string) (_ *shellCgroup, err error) {
	parent := ""
	for _, line := range strings.Split(self, "\n") {
		if p, ok := strings.CutPrefix(line, "0::/"); ok {
			parent = filepath.Join(root, p)
		}
	}
	// A path outside the caller's cgroup namespace starts with "..".
	if parent == "" || (parent != root && !strings.HasPrefix(parent, root+"/")) {
		return nil, errors.New("the worker has no cgroup v2 path")
	}
	// Placing a process in a child also needs write access to the parent's
	// process list, which a delegated directory grants along with mkdir.
	if err := unix.Access(filepath.Join(parent, "cgroup.procs"), unix.W_OK); err != nil {
		return nil, fmt.Errorf("the worker does not own its cgroup: %w", err)
	}
	path, err := os.MkdirTemp(parent, "citadel-shell-")
	if err != nil {
		return nil, fmt.Errorf("create job cgroup: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	if err := unix.Access(filepath.Join(path, "cgroup.kill"), unix.W_OK); err != nil {
		return nil, fmt.Errorf("the kernel cannot kill a cgroup: %w", err)
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open job cgroup: %w", err)
	}
	return &shellCgroup{path: path, dir: dir}, nil
}

func (c *shellCgroup) start(cmd *exec.Cmd) error {
	// The kernel creates the shell inside the cgroup, so there is no moment at
	// which it, or anything it forks, is outside.
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(c.dir.Fd())}
	err := cmd.Start()
	for _, refused := range []error{syscall.ENOSYS, syscall.EPERM, syscall.EBUSY, syscall.EOPNOTSUPP} {
		if errors.Is(err, refused) {
			return &containmentError{fmt.Errorf("start in job cgroup: %w", err)}
		}
	}
	return err
}

func (c *shellCgroup) kill() error {
	err := os.WriteFile(filepath.Join(c.path, "cgroup.kill"), []byte("1"), 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // already closed
	}
	return err
}

func (c *shellCgroup) close() error {
	defer c.dir.Close()
	if err := c.kill(); err != nil {
		return fmt.Errorf("kill job cgroup: %w", err)
	}
	for deadline := time.Now().Add(shellCgroupDrainWait); ; time.Sleep(10 * time.Millisecond) {
		events, err := os.ReadFile(filepath.Join(c.path, "cgroup.events"))
		if err != nil {
			return fmt.Errorf("read job cgroup state: %w", err)
		}
		if strings.Contains(string(events), "populated 0") {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("killed processes have not exited yet")
		}
	}
	// Every process is gone. Removing the directories, including any the job
	// made for itself, is only tidying.
	var dirs []string
	_ = filepath.WalkDir(c.path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	return nil
}
