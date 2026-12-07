package lanerun

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

// runDirName is the exact name os.MkdirTemp gives a run directory: the prefix
// followed only by its random decimal suffix. Anything else is not a run
// directory, however much it looks like one.
var runDirName = regexp.MustCompile(`^` + runDirPrefix + `[0-9]+$`)

// runOwner names the process that created a run directory: its pid and the
// kernel's start time for that pid. A pid on its own is reused after the process
// exits, so the start time is what makes "the owner is still running" checkable.
// It is never used to signal a process.
type runOwner struct {
	PID   int
	Start uint64
}

// SweepReport says what a startup sweep removed or could not remove. The paths
// are absolute and local: a report goes to the operator, never into a run record
// or an outbox.
type SweepReport struct {
	Removed []string
	Failed  []string
}

// String renders the report for an operator, or "" when there is nothing to say.
// Every path is quoted so a directory name can never inject a newline or a
// terminal escape into the operator's stderr.
func (r SweepReport) String() string {
	var parts []string
	if len(r.Removed) > 0 {
		parts = append(parts, fmt.Sprintf("removed %d stale lane run director%s: %s",
			len(r.Removed), plural(len(r.Removed), "y", "ies"), quotePaths(r.Removed)))
	}
	if len(r.Failed) > 0 {
		parts = append(parts, fmt.Sprintf("could not remove %d stale lane run director%s: %s",
			len(r.Failed), plural(len(r.Failed), "y", "ies"), quotePaths(r.Failed)))
	}
	return strings.Join(parts, "; ")
}

func quotePaths(paths []string) string {
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = strconv.Quote(p)
	}
	return strings.Join(quoted, ", ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// writeRunOwner marks a freshly created run directory with the process that owns
// it. Run removes the directory on every normal exit path; the marker is for the
// one path it cannot: a runner killed outright. The marker is written to a
// temporary file inside the directory and renamed into place, so a sweep never
// sees a half-written one.
func writeRunOwner(root string) error {
	o, err := currentProcessOwner()
	if err != nil {
		return err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	tmp := runOwnerFile + ".tmp"
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(f, "pid %d\nstart %d\n", o.PID, o.Start)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = r.Remove(tmp)
		return werr
	}
	if err := r.Rename(tmp, runOwnerFile); err != nil {
		_ = r.Remove(tmp)
		return err
	}
	return nil
}

// readRunOwner reads the marker without following a link out of dir. It reports
// false for anything that is not a complete, well-formed, private marker.
func readRunOwner(dir string) (runOwner, bool) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return runOwner{}, false
	}
	defer r.Close()
	f, err := openRunOwnerFile(r, runOwnerFile)
	if err != nil {
		return runOwner{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !userOwner(info) ||
		info.Mode().Perm()&0o022 != 0 || linkCount(info) != 1 {
		return runOwner{}, false
	}
	if info.Size() > maxRunOwnerBytes {
		return runOwner{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxRunOwnerBytes+1))
	if err != nil || len(raw) > maxRunOwnerBytes {
		return runOwner{}, false
	}
	return parseRunOwner(raw)
}

// parseRunOwner accepts exactly the two newline-terminated lines writeRunOwner
// writes, in order, with a positive decimal pid and a decimal start time. An
// unknown key, a duplicate, a carriage return or a non-digit value makes the
// whole marker untrustworthy.
func parseRunOwner(raw []byte) (runOwner, bool) {
	pidLine, rest, ok := strings.Cut(string(raw), "\n")
	if !ok {
		return runOwner{}, false
	}
	startLine, tail, ok := strings.Cut(rest, "\n")
	if !ok || tail != "" {
		return runOwner{}, false
	}
	pid, ok := parsePIDField(pidLine)
	if !ok {
		return runOwner{}, false
	}
	start, ok := parseStartField(startLine)
	if !ok {
		return runOwner{}, false
	}
	return runOwner{PID: pid, Start: start}, true
}

func parsePIDField(line string) (int, bool) {
	val, ok := strings.CutPrefix(line, "pid ")
	if !ok || val == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(val, 10, strconv.IntSize-1)
	if err != nil || n == 0 {
		return 0, false
	}
	return int(n), true
}

func parseStartField(line string) (uint64, bool) {
	val, ok := strings.CutPrefix(line, "start ")
	if !ok || val == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(val, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// SweepStaleRuns removes the per-run directories a killed runner left under
// workRoot. It removes a directory only when all of these hold:
//
//   - the name is exactly what os.MkdirTemp gives a run directory and the entry
//     is a real directory, not a link or a file;
//   - the directory is owned by this user and not writable by group or others;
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
		if !runDirName.MatchString(name) || e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, name)
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() || !userOwner(st) || st.Mode().Perm()&0o022 != 0 {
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
