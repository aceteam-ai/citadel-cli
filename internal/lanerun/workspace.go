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
	"syscall"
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

// snapshotTimeout bounds the copy of the checkout. A var so a test can shorten it.
var snapshotTimeout = 2 * time.Minute

// removeDiffDir removes the directory diff works in; a seam for tests.
var removeDiffDir = removeAll

// snapshotBeforeOpen runs just before the snapshot opens a regular file it saw
// in the walk. It does nothing in production; a test uses it to swap the file.
var snapshotBeforeOpen = func(rel string) {}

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

// workspace is one run's checkout: history up to the base only, with its own
// .git that the harness may use and the runner never reads after the harness
// starts. The patch is computed from a snapshot of the files in a repository
// the runner creates after the harness is dead (see diff).
type workspace struct {
	g      gitTool
	root   string
	work   string
	base   string
	bundle string
	// diffCleanupFailed is set when the directory diff created could not be removed.
	diffCleanupFailed bool
}

// prepareWorkspace builds the checkout from a bundle at the base commit. The
// trusted repository fetches the bundle and is then reduced to the base: every
// ref is deleted, the base is the only ref, and unreachable objects are pruned,
// so no commit after the base exists anywhere the harness can read. The
// harness's checkout is fetched from that repository, so it has history up to
// the base, no remote and no ref.
func prepareWorkspace(ctx context.Context, g gitTool, root, bundle, base string, sizeCap int64) (*workspace, error) {
	w := &workspace{
		g: g, root: root, base: base, bundle: bundle,
		work: filepath.Join(root, "work"),
	}
	trustedGit := filepath.Join(root, "trusted", ".git")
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
	gd := "--git-dir=" + trustedGit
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
	// The intermediate repository served its purpose; nothing reads it again.
	if err := os.RemoveAll(filepath.Join(root, "trusted")); err != nil {
		return nil, err
	}
	if size, _ := scanTree(w.work, w.work); size > sizeCap {
		return nil, errCheckoutLarge
	}
	return w, nil
}

// diff computes the patch of the final checkout against the base. It runs after
// the harness and everything it started are dead, and it takes nothing from
// anywhere the harness could have written except file contents:
//
//   - a fresh directory is created now (random name, 0700) and holds a fresh git
//     repository (no templates, so no hooks), a fresh index, a fresh empty home
//     and a snapshot of the checkout;
//   - the base objects are fetched into that repository from the bundle; git
//     verifies every object by its hash, so a bundle edited by the harness cannot
//     change the tree behind the base commit;
//   - the snapshot is copied through os.Root (no link is followed out of the
//     checkout, no special file or nested repository is copied, the checkout's
//     own .git and the run directory are skipped), so git never sees the
//     harness's repository metadata, commondir, hooks, config, attributes files
//     outside the snapshot, or any path that is not plain file data;
//   - attributes are read from the empty tree (--attr-source), never from the
//     snapshot, so no .gitattributes can select a filter, an end-of-line
//     conversion or an ident rewrite, and config comes only from the fresh
//     repository, which defines no filter, textconv or external diff.
//
// This holds against the contained process tree, which is dead and swept before
// diff runs. It does NOT hold against a same-user process that survived the kill
// (one a user service, a terminal multiplexer or the scheduler started for the
// harness): the fresh directory is owned by the same uid, so such a process can
// list it, write into the repository between init and add, and change the
// checkout during the snapshot, and the runner's own git would then run what it
// planted. Until the harness runs as a different uid (#2207), the runner-owned
// 0700 directory is out of its reach only in the sense of being unknown, not
// unreachable; after #2207 the boundary holds unconditionally.
//
// maxPatch bounds the returned diff; a larger one reports tooBig. The returned
// findings are things the snapshot refused to copy.
func (w *workspace) diff(ctx context.Context, parent string, maxPatch, maxSnapshot int64) (diff []byte, files []ChangedFile, tooBig bool, findings []GateFinding, err error) {
	if err := checkBundle(w.bundle); err != nil {
		return nil, nil, false, nil, err
	}
	dir, err := os.MkdirTemp(parent, "lane-diff-")
	if err != nil {
		return nil, nil, false, nil, err
	}
	// The fresh directory holds a copy of the checkout; failing to remove it is
	// recorded like a failed run directory removal.
	defer func() { w.diffCleanupFailed = removeDiffDir(dir) != nil }()
	home := filepath.Join(dir, "home")
	snap := filepath.Join(dir, "snap")
	repo := filepath.Join(dir, "repo")
	for _, d := range []string{home, snap, repo} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, nil, false, nil, err
		}
	}
	g := gitTool{bin: w.g.bin, home: home}
	gitDir := filepath.Join(repo, ".git")
	step := func(cwd string, extra []string, limit int64, args ...string) ([]byte, bool, error) {
		return g.run(ctx, cwd, extra, limit, args...)
	}
	if _, _, err := step(repo, nil, 1<<20, "init", "--quiet", "--template=", "."); err != nil {
		return nil, nil, false, nil, err
	}
	gd := "--git-dir=" + gitDir
	if _, _, err := step(repo, nil, 1<<20, gd, "fetch", "--quiet", "--no-tags", w.bundle, "+refs/*:refs/lane-src/*"); err != nil {
		return nil, nil, false, nil, err
	}
	if _, _, err := step(repo, nil, 1<<20, gd, "cat-file", "-e", w.base+"^{commit}"); err != nil {
		return nil, nil, false, nil, errBaseMissing
	}
	emptyTree, _, err := step(repo, nil, 1<<10, gd, "hash-object", "-t", "tree", "/dev/null")
	if err != nil {
		return nil, nil, false, nil, err
	}
	sctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()
	findings, err = snapshotTree(sctx, w.work, snap, maxSnapshot)
	if err != nil {
		return nil, nil, false, nil, err
	}
	env := []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + snap, "GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	attr := "--attr-source=" + strings.TrimSpace(string(emptyTree))
	run := func(limit int64, args ...string) ([]byte, bool, error) {
		return step(snap, env, limit, append([]string{attr}, args...)...)
	}
	if _, _, err := run(1<<20, "read-tree", w.base); err != nil {
		return nil, nil, false, nil, err
	}
	if _, _, err := run(1<<20, "add", "-A", "--", "."); err != nil {
		return nil, nil, false, nil, err
	}
	common := []string{"diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv", "--full-index",
		"--src-prefix=a/", "--dst-prefix=b/"}
	raw, rawCut, err := run(8<<20, append(append([]string(nil), common...), "--raw", "-z", w.base)...)
	if err != nil || rawCut {
		return nil, nil, false, nil, errors.New("diff metadata unavailable")
	}
	num, numCut, err := run(8<<20, append(append([]string(nil), common...), "--numstat", "-z", w.base)...)
	if err != nil || numCut {
		return nil, nil, false, nil, errors.New("diff metadata unavailable")
	}
	files, err = parseRawNumstat(raw, num)
	if err != nil {
		return nil, nil, false, nil, err
	}
	diff, tooBig, err = run(maxPatch, append(append([]string(nil), common...), "-U3", w.base)...)
	if err != nil {
		return nil, nil, false, nil, err
	}
	return diff, files, tooBig, findings, nil
}

// snapshotTree copies the plain files of the checkout at src into dst through
// os.Root. It skips the checkout's own .git and the run-private directory at the
// top, and refuses (with a finding, not a copy) a nested .git, a device, socket
// or pipe, and anything it cannot read. Symbolic links are recreated as links,
// never followed. The total size is bounded.
func snapshotTree(ctx context.Context, src, dst string, maxBytes int64) ([]GateFinding, error) {
	root, err := os.OpenRoot(src)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var findings []GateFinding
	var total int64
	note := func(kind GateKind, rel string) { findings = append(findings, GateFinding{Kind: kind, Path: rel}) }
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return walkErr
		}
		if walkErr != nil {
			note(GateInvalidPath, rel)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		top := !strings.Contains(rel, "/")
		if top && (name == ".git" || name == LaneDirName) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		// Any case variant of .git (a case-insensitive file system treats it as
		// the repository directory) is refused rather than copied.
		if strings.EqualFold(name, ".git") {
			note(GateSpecialFile, rel)
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		switch {
		case d.IsDir():
			return os.Mkdir(target, 0o700)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := root.Readlink(rel)
			if err != nil {
				note(GateInvalidPath, rel)
				return nil
			}
			return os.Symlink(link, target)
		case d.Type().IsRegular():
			// O_NONBLOCK, so a file swapped for a pipe after the walk cannot hang
			// the runner; the type is checked on the opened descriptor.
			snapshotBeforeOpen(rel)
			f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				note(GateInvalidPath, rel)
				return nil
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil || !info.Mode().IsRegular() {
				note(GateSpecialFile, rel)
				return nil
			}
			// A file with other hard links may be the same inode as something
			// outside the checkout; it is refused, not copied.
			if linkCount(info) > 1 {
				note(GateSpecialFile, rel)
				return nil
			}
			total += info.Size()
			if total > maxBytes {
				return errCheckoutLarge
			}
			mode := os.FileMode(0o644)
			if info.Mode()&0o111 != 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(out, io.LimitReader(f, info.Size()+1))
			if err := out.Close(); cerr == nil {
				cerr = err
			}
			return cerr
		default:
			note(GateSpecialFile, rel)
			return nil
		}
	})
	return findings, err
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
// of names, sizes and modification times of the files under work (outside its
// .git), used as a progress signal. work is a path inside root or equal to it.
// It does not follow links.
func scanTree(root, work string) (size int64, fingerprint uint64) {
	gitDir := filepath.Join(work, ".git")
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		}
		inWork := p == work || strings.HasPrefix(p, work+string(filepath.Separator))
		inGit := p == gitDir || strings.HasPrefix(p, gitDir+string(filepath.Separator))
		if inWork && !inGit {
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

// checkBundle requires the bundle to be a regular file (not a link or a
// directory) owned by this user or root and not writable by group or others. It
// runs when the task is checked and again just before the patch is computed.
func checkBundle(path string) error {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o022 != 0 || !trustedOwner(st) {
		return errors.New("bundle is not a private regular file")
	}
	return nil
}

// checkGitSupport confirms that git accepts the attribute source option the
// patch computation depends on, so an older git is refused before anything runs.
func checkGitSupport(ctx context.Context, bin string) error {
	g := gitTool{bin: bin, home: os.TempDir()}
	_, _, err := g.run(ctx, os.TempDir(), nil, 1<<10, "--attr-source=4b825dc642cb6eb9a060e54bf8d69288fbee4904", "version")
	return err
}
