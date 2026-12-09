//go:build linux

package lanerun

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// deadOwner names a process that has already exited and been reaped, so there is
// no process table entry for its pid. The start time is deliberately arbitrary:
// the pid is what is gone, and no reader may trust it on its own anyway.
func deadOwner(t *testing.T) runOwner {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		skipOrFail(t, "sh is not installed")
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process: %v", err)
	}
	if _, err := os.Stat(procDir + "/" + strconv.Itoa(pid)); err == nil {
		t.Skip("the helper pid was reused before the fixture was built")
	}
	return runOwner{PID: pid, Start: 1}
}

func liveOwner(t *testing.T) runOwner {
	t.Helper()
	o, err := currentProcessOwner()
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// makeRunDir builds the directory os.MkdirTemp makes for a run, with the owner
// marker writeRunOwner would have written. With marker false it is a run
// directory no runner of this version created.
func makeRunDir(t *testing.T, root string, o runOwner, marker bool) string {
	t.Helper()
	dir, err := os.MkdirTemp(root, runDirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if marker {
		body := []byte(fmt.Sprintf("pid %d\nstart %d\n", o.PID, o.Start))
		if err := writeRootedFile(dir, runOwnerFile, body); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func containsPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("%s was removed: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s was not removed: %v", path, err)
	}
}

func TestSweepRemovesADeadOwnersRunDirectoryAndKeepsALiveOnes(t *testing.T) {
	work := t.TempDir()
	dead := makeRunDir(t, work, deadOwner(t), true)
	live := makeRunDir(t, work, liveOwner(t), true)

	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(rep.Removed, dead) || len(rep.Removed) != 1 {
		t.Fatalf("removed %v, want only %s", rep.Removed, dead)
	}
	mustNotExist(t, dead)
	mustExist(t, live)
	if len(rep.Failed) != 0 {
		t.Fatalf("failed %v", rep.Failed)
	}
	if line := rep.String(); line == "" {
		t.Fatal("the sweep removed a directory but reported nothing")
	}

	// A second sweep has nothing left to do and keeps the live directory.
	if rep, err := SweepStaleRuns(work); err != nil || len(rep.Removed) != 0 {
		t.Fatalf("second sweep removed %v err %v", rep.Removed, err)
	}
	mustExist(t, live)
}

func TestSweepTreatsAReusedPIDAsGoneAndNeverSignalsIt(t *testing.T) {
	work := t.TempDir()
	owner := liveOwner(t)
	// The same pid with another start time is another process: the runner that
	// wrote the marker is gone, and the live process must not be touched.
	owner.Start++
	dir := makeRunDir(t, work, owner, true)

	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(rep.Removed, dir) {
		t.Fatalf("removed %v, want %s", rep.Removed, dir)
	}
	mustNotExist(t, dir)
	// The sweep never signals anything; the live process is still here.
	if _, err := os.Stat(procDir + "/self/stat"); err != nil {
		t.Fatalf("the sweep killed its own process: %v", err)
	}
}

func TestSweepTouchesNothingOutsideTheWorkRoot(t *testing.T) {
	dead := deadOwner(t)
	outside := t.TempDir()
	outsideRun := makeRunDir(t, outside, dead, true)

	work := t.TempDir()
	// A link with a run directory's name must not lead the sweep out of the root.
	link := filepath.Join(work, runDirPrefix+"link")
	if err := os.Symlink(outsideRun, link); err != nil {
		t.Fatal(err)
	}
	// A directory with no marker is not provably this user's runner's work.
	unmarked := makeRunDir(t, work, dead, false)
	// Neither a marker under another name nor a plain file is a run directory.
	other := filepath.Join(work, "not-a-run")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeRootedFile(other, runOwnerFile, []byte(fmt.Sprintf("pid %d\nstart %d\n", dead.PID, dead.Start))); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(work, runDirPrefix+"file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("removed %v, want nothing in the work root", rep.Removed)
	}
	mustExist(t, outsideRun)
	mustExist(t, link)
	mustExist(t, unmarked)
	mustExist(t, other)
	mustExist(t, file)
}

func TestRunSweepsAStaleRunDirectoryBeforeStarting(t *testing.T) {
	f := newFixture(t)
	stale := makeRunDir(t, f.work, deadOwner(t), true)
	var swept SweepReport
	f.deps.ReportSweep = func(rep SweepReport) { swept = rep }
	f.harness(successBody)

	res := f.mustRun()
	if res.Record.Outcome != OutcomeSuccess {
		t.Fatalf("outcome %s", res.Record.Outcome)
	}
	if !containsPath(swept.Removed, stale) {
		t.Fatalf("reported removals %v, want %s", swept.Removed, stale)
	}
	mustNotExist(t, stale)
	f.workRootEmpty()
}

func TestSweepKeepsDirectoriesWhenTheProcessTableIsMissing(t *testing.T) {
	work := t.TempDir()
	dead := makeRunDir(t, work, deadOwner(t), true)
	old := procDir
	procDir = filepath.Join(t.TempDir(), "no-proc")
	defer func() { procDir = old }()

	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("a missing process table removed %v", rep.Removed)
	}
	mustExist(t, dead)
}

func TestSweepKeepsDirectoriesWhenTheProcessTableCannotBeParsed(t *testing.T) {
	work := t.TempDir()
	dead := makeRunDir(t, work, deadOwner(t), true)
	old := procDir
	procDir = t.TempDir()
	defer func() { procDir = old }()
	if err := os.Mkdir(filepath.Join(procDir, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procDir, "self", "stat"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("an unparseable process table removed %v", rep.Removed)
	}
	mustExist(t, dead)
}

func TestSweepKeepsAMalformedOwnerMarker(t *testing.T) {
	for name, body := range map[string]string{
		"non-numeric start":        "pid 12345\nstart soon\n",
		"extra key":                "pid 12345\nstart 1\nextra 2\n",
		"trailing CR":              "pid 12345\r\nstart 1\r\n",
		"missing trailing newline": "pid 12345\nstart 1",
		"duplicate key":            "pid 12345\npid 12345\n",
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			dir := makeRunDir(t, work, deadOwner(t), false)
			if err := writeRootedFile(dir, runOwnerFile, []byte(body)); err != nil {
				t.Fatal(err)
			}
			rep, err := SweepStaleRuns(work)
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Removed) != 0 {
				t.Fatalf("a malformed marker removed %v", rep.Removed)
			}
			mustExist(t, dir)
		})
	}
}

func TestSweepKeepsAGroupWritableRunDirectory(t *testing.T) {
	work := t.TempDir()
	dir := makeRunDir(t, work, deadOwner(t), true)
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("a group-writable directory was removed: %v", rep.Removed)
	}
	mustExist(t, dir)
}

func TestSweepKeepsNamesThatAreNotMkdirTempRunDirectories(t *testing.T) {
	work := t.TempDir()
	dead := deadOwner(t)
	names := []string{runDirPrefix + "abc", runDirPrefix + "12x", runDirPrefix + "12\n34", runDirPrefix + "12 "}
	var dirs []string
	for _, name := range names {
		dir := filepath.Join(work, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("pid %d\nstart %d\n", dead.PID, dead.Start)
		if err := writeRootedFile(dir, runOwnerFile, []byte(body)); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("a name os.MkdirTemp cannot give was removed: %v", rep.Removed)
	}
	for _, dir := range dirs {
		mustExist(t, dir)
	}
}

func TestSweepReportQuotesEveryPath(t *testing.T) {
	base := t.TempDir()
	removed := filepath.Join(base, "lane-run-1\nforged")
	failed := filepath.Join(base, "lane-run-2\x1b[2J")
	rep := SweepReport{Removed: []string{removed}, Failed: []string{failed}}
	line := rep.String()
	for _, p := range []string{removed, failed} {
		if !strings.Contains(line, strconv.Quote(p)) {
			t.Fatalf("report %q does not quote %q", line, p)
		}
	}
	if strings.Contains(line, "\nforged") || strings.ContainsRune(line, '\x1b') {
		t.Fatalf("report %q contains an unescaped path", line)
	}
}

func TestARefusedRunDoesNotSweep(t *testing.T) {
	f := newFixture(t)
	stale := makeRunDir(t, f.work, deadOwner(t), true)
	swept := false
	f.deps.ReportSweep = func(SweepReport) { swept = true }
	f.deps.Registry = nil

	if _, err := f.run(); err == nil {
		t.Fatal("the run was not refused")
	}
	if swept {
		t.Fatal("a refused run reported a sweep")
	}
	mustExist(t, stale)
}

func TestWriteRunOwnerWritesAPrivateRegularMarker(t *testing.T) {
	root, err := os.MkdirTemp(t.TempDir(), runDirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRunOwner(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, runOwnerFile+".tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the temporary marker was left behind: %v", err)
	}
	info, err := os.Lstat(filepath.Join(root, runOwnerFile))
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("owner marker mode = %v, want a private regular file", info.Mode())
	}
	if _, ok := readRunOwner(root); !ok {
		t.Fatal("the marker writeRunOwner wrote does not read back")
	}
}

func TestSweepKeepsAnOwnerMarkerThatIsNotPrivate(t *testing.T) {
	work := t.TempDir()
	dir := makeRunDir(t, work, deadOwner(t), true)
	if err := os.Chmod(filepath.Join(dir, runOwnerFile), 0o660); err != nil {
		t.Fatal(err)
	}

	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("a group-writable marker removed %v", rep.Removed)
	}
	mustExist(t, dir)
}

func TestSweepKeepsAnOwnerMarkerWithAnotherHardLink(t *testing.T) {
	work := t.TempDir()
	dir := makeRunDir(t, work, deadOwner(t), true)
	if err := os.Link(filepath.Join(dir, runOwnerFile), filepath.Join(dir, runOwnerFile+"-link")); err != nil {
		t.Skipf("hard links are unavailable: %v", err)
	}

	rep, err := SweepStaleRuns(work)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("a hard-linked marker removed %v", rep.Removed)
	}
	mustExist(t, dir)
}

func TestSweepKeepsAFIFOOwnerMarkerWithoutBlocking(t *testing.T) {
	work := t.TempDir()
	dir := makeRunDir(t, work, deadOwner(t), false)
	if err := syscall.Mkfifo(filepath.Join(dir, runOwnerFile), 0o600); err != nil {
		t.Skipf("mkfifo is unavailable: %v", err)
	}

	type result struct {
		rep SweepReport
		err error
	}
	done := make(chan result, 1)
	go func() {
		rep, err := SweepStaleRuns(work)
		done <- result{rep: rep, err: err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if len(got.rep.Removed) != 0 {
			t.Fatalf("a FIFO owner marker removed %v", got.rep.Removed)
		}
		mustExist(t, dir)
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep blocked on a FIFO owner marker")
	}
}
