package lanerun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Errors from preparing the checkout. They are matched with errors.Is and mapped
// to outcomes; their text is never recorded.
var (
	errBaseMissing   = errors.New("base commit is not in the bundle")
	errCheckoutLarge = errors.New("checkout is over the profile size cap")
	errLaneDirInTree = errors.New("base tree already has a " + LaneDirName + " entry")
)

var commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

const gitStepTimeout = 2 * time.Minute

// gitTool runs git with a scrubbed environment. Git is the runner's own tool: it
// never runs against the harness-writable .git directory (see workspace.diff).
type gitTool struct {
	bin  string
	home string
}

func (g gitTool) env(extra ...string) []string {
	env := []string{
		"PATH=" + filepath.Dir(g.bin),
		"HOME=" + g.home,
		"LC_ALL=C",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=file",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_ATTR_NOSYSTEM=1",
	}
	return append(env, extra...)
}

// run executes one git command in dir and returns at most limit bytes of
// stdout; more than that is reported as truncated.
func (g gitTool) run(ctx context.Context, dir string, extraEnv []string, limit int64, args ...string) (out []byte, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, gitStepTimeout)
	defer cancel()
	full := append([]string{
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.pager=cat",
		"-c", "core.attributesFile=/dev/null", "-c", "core.excludesFile=/dev/null",
		"-c", "protocol.version=2", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
	}, args...)
	cmd := exec.CommandContext(ctx, g.bin, full...)
	cmd.Dir = dir
	cmd.Env = g.env(extraEnv...)
	var buf boundedBuffer
	buf.limit = limit
	cmd.Stdout = &buf
	var stderr boundedBuffer
	stderr.limit = 4096
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, false, fmt.Errorf("git %s failed", args[0])
	}
	return buf.b, buf.truncated, nil
}

// boundedBuffer keeps at most limit bytes and remembers that it dropped some.
type boundedBuffer struct {
	b         []byte
	limit     int64
	truncated bool
}

func (w *boundedBuffer) Write(p []byte) (int, error) {
	room := w.limit - int64(len(w.b))
	if room < int64(len(p)) {
		w.truncated = true
		if room > 0 {
			w.b = append(w.b, p[:room]...)
		}
		return len(p), nil
	}
	w.b = append(w.b, p...)
	return len(p), nil
}

// workspace is one run's checkout. trusted is a runner-owned repository holding
// history up to the base only; work is the checkout the harness edits, with its
// own .git the harness may use and the runner never trusts.
type workspace struct {
	g       gitTool
	root    string
	trusted string // path of the trusted .git directory
	work    string
	index   string
	base    string
}

// prepareWorkspace builds the checkout from a bundle at the base commit. The
// trusted repository fetches the bundle and is then reduced to the base: every
// ref is deleted, the base is the only ref, and unreachable objects are pruned,
// so no commit after the base exists anywhere the harness can read. The
// harness's checkout is fetched from that repository, so it has history up to
// the base, no remote and no ref.
func prepareWorkspace(ctx context.Context, g gitTool, root, bundle, base string, sizeCap int64) (*workspace, error) {
	w := &workspace{
		g: g, root: root, base: base,
		trusted: filepath.Join(root, "trusted", ".git"),
		work:    filepath.Join(root, "work"),
		index:   filepath.Join(root, "trusted.index"),
	}
	if err := os.MkdirAll(filepath.Join(root, "trusted"), 0o700); err != nil {
		return nil, err
	}
	step := func(dir string, args ...string) error {
		_, _, err := g.run(ctx, dir, nil, 1<<20, args...)
		return err
	}
	troot := filepath.Join(root, "trusted")
	if err := step(troot, "init", "--quiet", "--template=", "."); err != nil {
		return nil, err
	}
	gd := "--git-dir=" + w.trusted
	if err := step(troot, gd, "fetch", "--quiet", "--no-tags", bundle, "+refs/*:refs/lane-src/*"); err != nil {
		return nil, err
	}
	if err := step(troot, gd, "cat-file", "-e", base+"^{commit}"); err != nil {
		return nil, errBaseMissing
	}
	refs, _, err := g.run(ctx, troot, nil, 1<<20, gd, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return nil, err
	}
	for _, ref := range strings.Fields(string(refs)) {
		if err := step(troot, gd, "update-ref", "-d", ref); err != nil {
			return nil, err
		}
	}
	if err := step(troot, gd, "update-ref", "refs/lane/base", base); err != nil {
		return nil, err
	}
	if err := step(troot, gd, "reflog", "expire", "--expire=now", "--all"); err != nil {
		return nil, err
	}
	if err := step(troot, gd, "gc", "--prune=now", "--quiet"); err != nil {
		return nil, err
	}
	laneEntry, _, err := g.run(ctx, troot, nil, 1<<16, gd, "ls-tree", "--name-only", base, "--", LaneDirName)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(laneEntry)) > 0 {
		return nil, errLaneDirInTree
	}
	if err := os.MkdirAll(w.work, 0o700); err != nil {
		return nil, err
	}
	if err := step(w.work, "init", "--quiet", "--template=", "."); err != nil {
		return nil, err
	}
	if err := step(w.work, "fetch", "--quiet", "--no-tags", filepath.Join(troot, ".git"), "refs/lane/base:refs/lane/base"); err != nil {
		return nil, err
	}
	if err := step(w.work, "checkout", "--quiet", "--detach", "refs/lane/base"); err != nil {
		return nil, err
	}
	if err := step(w.work, "update-ref", "-d", "refs/lane/base"); err != nil {
		return nil, err
	}
	if size, _ := scanTree(w.work); size > sizeCap {
		return nil, errCheckoutLarge
	}
	return w, nil
}

// diff computes the patch of the work tree against the base using the trusted
// repository only. The index lives outside both trees, the trusted repository's
// config is rewritten to a fixed minimal one first, and no filter, textconv,
// external diff or hook can run. The harness's own .git is ignored by git.
// maxPatch bounds the returned diff; a larger one reports tooBig.
func (w *workspace) diff(ctx context.Context, maxPatch int64) (diff []byte, files []ChangedFile, tooBig bool, err error) {
	if err := os.WriteFile(filepath.Join(w.trusted, "config"),
		[]byte("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tsymlinks = true\n"), 0o600); err != nil {
		return nil, nil, false, err
	}
	for _, p := range []string{"hooks", filepath.Join("info", "attributes"), filepath.Join("info", "exclude"), "objects/info/alternates"} {
		_ = os.RemoveAll(filepath.Join(w.trusted, p))
	}
	env := []string{"GIT_DIR=" + w.trusted, "GIT_WORK_TREE=" + w.work, "GIT_INDEX_FILE=" + w.index}
	run := func(limit int64, args ...string) ([]byte, bool, error) {
		return w.g.run(ctx, w.work, env, limit, args...)
	}
	if _, _, err := run(1<<20, "read-tree", w.base); err != nil {
		return nil, nil, false, err
	}
	if _, _, err := run(1<<20, "add", "-A", "--", ".", ":(exclude)"+LaneDirName); err != nil {
		return nil, nil, false, err
	}
	common := []string{"diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv", "--full-index",
		"--src-prefix=a/", "--dst-prefix=b/"}
	raw, rawCut, err := run(8<<20, append(append([]string(nil), common...), "--raw", "-z", w.base)...)
	if err != nil || rawCut {
		return nil, nil, false, errors.New("diff metadata unavailable")
	}
	num, numCut, err := run(8<<20, append(append([]string(nil), common...), "--numstat", "-z", w.base)...)
	if err != nil || numCut {
		return nil, nil, false, errors.New("diff metadata unavailable")
	}
	files, err = parseRawNumstat(raw, num)
	if err != nil {
		return nil, nil, false, err
	}
	diff, tooBig, err = run(maxPatch, append(append([]string(nil), common...), "-U3", w.base)...)
	if err != nil {
		return nil, nil, false, err
	}
	return diff, files, tooBig, nil
}

// parseRawNumstat reads git's NUL-delimited --raw and --numstat output (taken
// with no rename detection) into one ChangedFile per path.
func parseRawNumstat(raw, num []byte) ([]ChangedFile, error) {
	binary := map[string]bool{}
	for _, rec := range bytes.Split(num, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		parts := strings.SplitN(string(rec), "\t", 3)
		if len(parts) != 3 {
			return nil, errors.New("unreadable numstat record")
		}
		if parts[0] == "-" && parts[1] == "-" {
			binary[parts[2]] = true
		}
	}
	toks := bytes.Split(raw, []byte{0})
	var files []ChangedFile
	for i := 0; i+1 < len(toks); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(string(toks[i]), ":"))
		if len(meta) < 5 {
			return nil, errors.New("unreadable raw record")
		}
		path := string(toks[i+1])
		files = append(files, ChangedFile{Path: path, OldMode: meta[0], NewMode: meta[1], Binary: binary[path]})
	}
	return files, nil
}

// writeLaneFiles creates the run-private directory inside the checkout with the
// task and the instruction overlay. They are runner-written text; the harness
// reads them and writes its report next to them.
func (w *workspace) writeLaneFiles(overlay, task string) error {
	dir := filepath.Join(w.work, LaneDirName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	for name, body := range map[string]string{"OVERLAY.md": overlay, "TASK.md": task} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// readReport reads the harness's report without following a link out of the
// checkout, as a regular file, bounded to max+1 bytes. found is false when
// there is no report; bad is true when the path exists but is not a plain file.
func (w *workspace) readReport(max int64) (body []byte, found, bad bool) {
	root, err := os.OpenRoot(w.work)
	if err != nil {
		return nil, false, false
	}
	defer root.Close()
	name := LaneDirName + "/REPORT.md"
	st, err := root.Lstat(name)
	if err != nil {
		return nil, false, false
	}
	if !st.Mode().IsRegular() {
		return nil, false, true
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, false, true
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, false, true
	}
	return data, true, false
}

// scanTree returns the total size of regular files under root and a fingerprint
// of names, sizes and modification times outside .git, used as a progress
// signal. It does not follow links.
func scanTree(root string) (size int64, fingerprint uint64) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		inGit := false
		if rel, rerr := filepath.Rel(root, p); rerr == nil {
			inGit = rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator))
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		}
		if !inGit {
			h := uint64(len(p))*1099511628211 ^ uint64(info.Size()) ^ uint64(info.ModTime().UnixNano())
			for i := 0; i < len(p); i++ {
				h = h*1099511628211 + uint64(p[i])
			}
			fingerprint += h
		}
		return nil
	})
	return size, fingerprint
}

// removeAll deletes a run directory the harness may have made read-only.
func removeAll(root string) error {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(root)
}
