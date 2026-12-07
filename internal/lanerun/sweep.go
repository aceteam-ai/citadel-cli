package lanerun

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	// runDirPrefix is the prefix os.MkdirTemp gives a per-run directory. The
	// startup sweep looks at nothing else.
	runDirPrefix = "lane-run-"
	// runOwnerFile records which process created a run directory. A directory
	// without it is never removed: the sweep only acts on a directory it can
	// prove this user's runner created.
	runOwnerFile = "owner"
	// maxRunOwnerBytes bounds the marker; it is two short lines.
	maxRunOwnerBytes = 256
)

// runOwner names the process that created a run directory: its pid and the
// kernel's start time for that pid. A pid on its own is reused after the process
// exits, so the start time is what makes "the owner is still running" checkable.
// It is never used to signal a process.
type runOwner struct {
	PID   int
	Start string
}

// SweepReport says what a startup sweep removed or could not remove. The paths
// are absolute and local: a report goes to the operator, never into a run record
// or an outbox.
type SweepReport struct {
	Removed []string
	Failed  []string
}

// String renders the report for an operator, or "" when there is nothing to say.
func (r SweepReport) String() string {
	var parts []string
	if len(r.Removed) > 0 {
		parts = append(parts, fmt.Sprintf("removed %d stale lane run director%s: %s",
			len(r.Removed), plural(len(r.Removed), "y", "ies"), strings.Join(r.Removed, ", ")))
	}
	if len(r.Failed) > 0 {
		parts = append(parts, fmt.Sprintf("could not remove %d stale lane run director%s: %s",
			len(r.Failed), plural(len(r.Failed), "y", "ies"), strings.Join(r.Failed, ", ")))
	}
	return strings.Join(parts, "; ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// writeRunOwner marks a freshly created run directory with the process that owns
// it. Run removes the directory on every normal exit path; the marker is for the
// one path it cannot: a runner killed outright.
func writeRunOwner(root string) error {
	o, err := currentProcessOwner()
	if err != nil {
		return err
	}
	return writeRootedFile(root, runOwnerFile, []byte(fmt.Sprintf("pid %d\nstart %s\n", o.PID, o.Start)))
}

// readRunOwner reads the marker without following a link out of dir. It reports
// false for anything that is not a complete, well-formed marker.
func readRunOwner(dir string) (runOwner, bool) {
	raw, err := readRooted(dir, runOwnerFile, maxRunOwnerBytes)
	if err != nil {
		return runOwner{}, false
	}
	var o runOwner
	for _, line := range strings.Split(string(raw), "\n") {
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch key {
		case "pid":
			pid, err := strconv.Atoi(val)
			if err != nil || pid <= 0 {
				return runOwner{}, false
			}
			o.PID = pid
		case "start":
			o.Start = val
		}
	}
	if o.PID <= 0 || o.Start == "" {
		return runOwner{}, false
	}
	return o, true
}

// SweepStaleRuns removes the per-run directories a killed runner left under
// workRoot. It removes a directory only when all of these hold:
//
//   - the name has the per-run prefix and the entry is a real directory, not a
//     link or a file;
//   - the directory is owned by this user;
//   - it carries a well-formed owner marker; and
//   - the process named by that marker is gone (its pid no longer exists, the
//     pid now belongs to a process with a different start time, or it is a
//     zombie).
//
// It never signals a process: a harness the dead owner started may still be
// running somewhere, and finding a live pid is not a reason to kill it. A
// directory this user cannot prove its own is left alone. The returned report
// names what it removed and what it failed to remove; an error means the work
// root itself could not be read, and then nothing was removed.
func SweepStaleRuns(workRoot string) (SweepReport, error) {
	var rep SweepReport
	if workRoot == "" {
		workRoot = os.TempDir()
	}
	root, err := filepath.Abs(workRoot)
	if err != nil {
		return rep, err
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return rep, err
	}
	for _, e := range ents {
		name := e.Name()
		if !strings.HasPrefix(name, runDirPrefix) || e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, name)
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() || !userOwner(st) {
			continue
		}
		owner, ok := readRunOwner(dir)
		if !ok || !ownerGone(owner) {
			continue
		}
		if err := removeAll(dir); err != nil {
			rep.Failed = append(rep.Failed, dir)
			continue
		}
		rep.Removed = append(rep.Removed, dir)
	}
	sort.Strings(rep.Removed)
	sort.Strings(rep.Failed)
	return rep, nil
}
