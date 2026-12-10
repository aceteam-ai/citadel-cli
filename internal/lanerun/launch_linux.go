//go:build linux

package lanerun

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// PlatformSupported is true on Linux.
func PlatformSupported() bool { return true }

// procDir is the process table; a variable so a test can point it nowhere.
var procDir = "/proc"

var subreaperOnce sync.Once
var subreaperErr error

// NewLauncher returns the Linux launcher. It makes this process a child
// subreaper, so a descendant that double-forks, calls setsid or orphans itself
// is reparented to this process instead of to init and stays in its process
// tree, and Kill walks that tree. Changing group, session or environment does
// not leave it.
//
// What this does not contain: a process the harness gets started by something
// outside the tree (a user service manager, a terminal multiplexer server the
// user already runs, the user's scheduler) is not a descendant and is not
// killed. The harness runs as the runner's own user until #2207, so it can ask
// any such service to start work. Containment by cgroup (#2243) and a separate
// OS identity (#2207) are what close that.
//
// Kill acts on every descendant of this process that was not already a child
// when the harness started, so the launcher is for a dedicated process: any
// other child started during a run (a forwarder, an unrelated job) must exist
// before the harness starts, or it will be killed with it. #2206 and #2207 must
// keep to that.
func NewLauncher() (Launcher, error) {
	subreaperOnce.Do(func() {
		subreaperErr = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)
	})
	if subreaperErr != nil {
		return nil, refuse(ReasonUnsupportedPlatform, "this kernel refuses child subreaper")
	}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		return nil, refuse(ReasonUnsupportedPlatform, "process table is not readable")
	}
	return treeLauncher{}, nil
}

type treeLauncher struct{}

func (treeLauncher) Start(s Spec) (Process, error) {
	cmd := exec.Command(s.Path, s.Args...)
	cmd.Env = s.Env
	cmd.Dir = s.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The child gets pipe write ends we own, so Wait returns when the child
	// exits even if a descendant still holds the pipe open; the copiers below
	// drain until every holder is gone (Kill ensures they are).
	p := &treeProcess{cmd: cmd}
	// Children the runner already had (a forwarder started before the harness,
	// say) are not the harness's and are never killed by Kill.
	existing, err := descendants(os.Getpid(), nil)
	if err != nil {
		return nil, err
	}
	p.exempt = make(map[int]string, len(existing))
	for pid, info := range existing {
		p.exempt[pid] = info.start
	}
	var writers []*os.File
	closeAll := func() {
		for _, f := range append(writers, p.readers...) {
			_ = f.Close()
		}
	}
	for _, dst := range []struct {
		w   io.Writer
		set func(*os.File)
	}{
		{s.Stdout, func(f *os.File) { cmd.Stdout = f }},
		{s.Stderr, func(f *os.File) { cmd.Stderr = f }},
	} {
		r, w, err := os.Pipe()
		if err != nil {
			closeAll()
			return nil, err
		}
		writers = append(writers, w)
		p.readers = append(p.readers, r)
		dst.set(w)
		out := dst.w
		if out == nil {
			out = io.Discard
		}
		p.copiers.Add(1)
		go func() {
			defer p.copiers.Done()
			_, _ = io.Copy(out, r)
		}()
	}
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, err
	}
	for _, w := range writers {
		_ = w.Close()
	}
	return p, nil
}

type treeProcess struct {
	cmd     *exec.Cmd
	mu      sync.Mutex
	done    bool
	exempt  map[int]string // pre-existing children (pid to start time), left alone
	readers []*os.File
	copiers sync.WaitGroup
	drained sync.Once
}

// drain waits for the output copiers (bounded) and then closes the read ends.
// It runs after the descendants are dead, so the pipes are at EOF.
func (p *treeProcess) drain() {
	p.drained.Do(func() {
		finished := make(chan struct{})
		go func() { p.copiers.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
		}
		for _, r := range p.readers {
			_ = r.Close()
		}
	})
}

func (p *treeProcess) Wait() (ExitInfo, error) {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.done = true
	p.mu.Unlock()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return ExitInfo{Code: -1, Signaled: true}, nil
		}
		return ExitInfo{Code: ee.ExitCode()}, nil
	}
	if err != nil {
		return ExitInfo{}, err
	}
	return ExitInfo{}, nil
}

// Kill freezes the whole descendant tree before killing it: stopping a process
// prevents it from forking again, so repeating until the set stops growing
// leaves nothing that can escape. Zombies are reaped; the child's own status is
// left for Wait.
func (p *treeProcess) Kill() error {
	self := os.Getpid()
	leader := p.cmd.Process.Pid
	var stopped map[int]bool
	for pass := 0; pass < 32; pass++ {
		found, err := descendants(self, p.exempt)
		if err != nil {
			return err
		}
		now := make(map[int]bool, len(found))
		for pid := range found {
			now[pid] = true
		}
		fresh := false
		for pid := range now {
			if !stopped[pid] {
				fresh = true
			}
		}
		if len(now) == 0 || !fresh {
			stopped = now
			break
		}
		if stopped == nil {
			stopped = map[int]bool{}
		}
		for pid := range now {
			_ = syscall.Kill(pid, syscall.SIGSTOP)
			stopped[pid] = true
		}
		time.Sleep(2 * time.Millisecond)
	}
	for pid := range stopped {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		live, err := descendants(self, p.exempt)
		if err != nil {
			return err
		}
		if len(live) == 0 {
			p.drain()
			return nil
		}
		allZombie := true
		for pid, info := range live {
			if info.zombie {
				if pid != leader {
					var ws syscall.WaitStatus
					_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
				}
				continue
			}
			allZombie = false
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if allZombie && p.leaderGone() {
			p.drain()
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return errors.New("descendant processes survived the kill")
}

func (p *treeProcess) leaderGone() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// procInfo is what descendants records about a process.
type procInfo struct {
	zombie bool
	start  string // start time in clock ticks since boot, from /proc/<pid>/stat
}

// descendants returns every process below root in the process table. root
// itself is excluded, and so are the processes in skip (matched by pid and start
// time, so a reused pid is not spared) and everything below them. An unreadable process table is an error:
// "found nothing" must never be confused with "could not look".
func descendants(root int, skip map[int]string) (map[int]procInfo, error) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, err
	}
	type entry struct {
		ppid int
		procInfo
	}
	table := map[int]entry{}
	children := map[int][]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(procDir + "/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		s := string(raw)
		// The command name may contain spaces and parentheses; the fields that
		// matter follow the last closing parenthesis.
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 20 {
			continue
		}
		ppid, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		table[pid] = entry{ppid: ppid, procInfo: procInfo{zombie: f[0] == "Z", start: f[19]}}
		children[ppid] = append(children[ppid], pid)
	}
	out := map[int]procInfo{}
	queue := []int{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, c := range children[cur] {
			if _, seen := out[c]; seen {
				continue
			}
			if start, skipped := skip[c]; skipped && start == table[c].start {
				continue
			}
			out[c] = table[c].procInfo
			queue = append(queue, c)
		}
	}
	return out, nil
}

// resolveBinary finds name on the absolute entries of searchPath and returns the
// symlink-resolved path that must be the one executed. The file must be a
// regular executable, owned by this user or root, and not writable by group or
// others, so nothing else can replace it between this check and the exec.
func resolveBinary(name, searchPath string) (string, bool) {
	if name == "" || strings.ContainsRune(name, os.PathSeparator) {
		return "", false
	}
	uid := uint32(os.Geteuid())
	for _, dir := range strings.Split(searchPath, string(os.PathListSeparator)) {
		if dir == "" || !strings.HasPrefix(dir, "/") {
			continue
		}
		resolved, err := evalSymlinks(dir + "/" + name)
		if err != nil {
			continue
		}
		st, err := os.Stat(resolved)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 || st.Mode().Perm()&0o022 != 0 {
			continue
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || (sys.Uid != uid && sys.Uid != 0) {
			continue
		}
		return resolved, true
	}
	return "", false
}

var evalSymlinks = filepath.EvalSymlinks

// describeBinary says why resolveBinary refuses (or finds) name, for an
// operator's diagnostic: one entry per PATH directory that holds it, with the
// resolved path, mode and owner. It is never part of a record.
func describeBinary(name, searchPath string) string {
	uid := uint32(os.Geteuid())
	var out []string
	for _, dir := range strings.Split(searchPath, string(os.PathListSeparator)) {
		if dir == "" || !strings.HasPrefix(dir, "/") {
			continue
		}
		resolved, err := evalSymlinks(dir + "/" + name)
		if err != nil {
			continue
		}
		st, err := os.Stat(resolved)
		if err != nil {
			continue
		}
		why := "acceptable"
		sys, ok := st.Sys().(*syscall.Stat_t)
		switch {
		case !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0:
			why = "not a regular executable"
		case st.Mode().Perm()&0o022 != 0:
			why = "writable by group or others"
		case !ok || (sys.Uid != uid && sys.Uid != 0):
			why = "owned by another user"
		}
		out = append(out, fmt.Sprintf("%s mode=%04o: %s", resolved, st.Mode().Perm(), why))
	}
	if len(out) == 0 {
		return "not found on the search path"
	}
	return strings.Join(out, "; ")
}
