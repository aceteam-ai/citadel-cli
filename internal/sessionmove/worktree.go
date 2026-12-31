// Package sessionmove holds the node-side pieces of moving a host-mode declared
// session from one node to another (SESSION_MOVE_OUT on the source,
// SESSION_MOVE_IN on the target, citadel-cli#1703).
//
// This file is the worktree half: CaptureWorktree turns a checkout into a
// manifest (repo, branch, head, upstream base, ahead count), a git bundle of the
// commits not on the upstream and a binary diff of the dirty files, and
// RestoreWorktree rebuilds the same checkout at a new path from a clone of the
// repository plus that snapshot. Credentials never travel: a snapshot that
// names a credential file, in its dirty files or its unpushed commits, or whose
// diff carries a private key, is refused (CheckCredentialFree), and the repo URL
// is recorded without userinfo.
package sessionmove

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Size caps. A snapshot is held in memory and streamed to the target, so both
// halves are bounded; a worktree past either cap cannot be moved by snapshot.
const (
	MaxBundleBytes = 256 << 20
	MaxDiffBytes   = 64 << 20
)

// gitStepTimeout bounds one git invocation. A var so a test can shorten it.
var gitStepTimeout = 5 * time.Minute

var (
	// ErrCredentialFile is returned when a snapshot would carry a credential.
	ErrCredentialFile = errors.New("sessionmove: snapshot would carry a credential")
	// ErrOperationInProgress is returned when a merge, rebase, cherry-pick,
	// revert or bisect is in progress: the diff cannot represent that state.
	ErrOperationInProgress = errors.New("sessionmove: a git operation is in progress in the worktree")
	// ErrNoHead is returned for a repository with no commit.
	ErrNoHead = errors.New("sessionmove: worktree has no commit")
	// ErrTooLarge is returned when the bundle or diff exceeds its cap.
	ErrTooLarge = errors.New("sessionmove: worktree snapshot exceeds its size cap")
	// ErrDestinationExists is returned when the restore path already exists.
	ErrDestinationExists = errors.New("sessionmove: restore destination already exists")
	// ErrSnapshotMismatch is returned when the snapshot does not match its manifest.
	ErrSnapshotMismatch = errors.New("sessionmove: snapshot does not match its manifest")
)

// WorktreeManifest describes one checkout. It is the declaration-level record
// the target uses to recreate the worktree; Bundle and Diff hashes bind the two
// payloads to it.
type WorktreeManifest struct {
	// Path is the absolute path of the worktree on the source. The target
	// recreates it at the same declared path.
	Path string `json:"path"`
	// Repo is the URL of the upstream remote with any userinfo removed.
	Repo string `json:"repo,omitempty"`
	// Remote is the upstream remote's name, for example "origin".
	Remote string `json:"remote,omitempty"`
	// Branch is the checked-out branch, empty for a detached HEAD.
	Branch string `json:"branch,omitempty"`
	// Upstream is the tracking ref, for example "origin/main".
	Upstream string `json:"upstream,omitempty"`
	// Base is the upstream commit the bundle is relative to. Empty means the
	// bundle carries the whole history of HEAD.
	Base string `json:"base,omitempty"`
	// Head is the commit HEAD names.
	Head string `json:"head"`
	// Ahead counts commits reachable from Head and not from Base.
	Ahead int `json:"ahead"`
	// BundleSHA256 and DiffSHA256 are hex digests of the two payloads, empty
	// when the payload is empty.
	BundleSHA256 string `json:"bundle_sha256,omitempty"`
	DiffSHA256   string `json:"diff_sha256,omitempty"`
}

// WorktreeSnapshot is a manifest plus its payloads.
type WorktreeSnapshot struct {
	Manifest WorktreeManifest
	// Bundle is a git bundle of Base..Head (all of Head when Base is empty).
	// Empty when Ahead is 0.
	Bundle []byte
	// Diff is `git diff --binary` from Head to the working tree, untracked
	// (not ignored) files included. Empty for a clean worktree.
	Diff []byte
}

// Git runs git with a scrubbed environment: no global or system config, no
// hooks, no pager, no prompt.
type Git struct {
	// Bin is the absolute path of the git executable.
	Bin string
	// AllowProtocols is GIT_ALLOW_PROTOCOL for clones made by RestoreWorktree.
	// Empty means "file". Choosing the transport and the target's own
	// credentials for it is the caller's job; nothing here carries any.
	AllowProtocols string
}

// NewGit resolves git on PATH.
func NewGit() (Git, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return Git{}, fmt.Errorf("sessionmove: git not found: %w", err)
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return Git{}, err
	}
	return Git{Bin: abs}, nil
}

func (g Git) env(extra ...string) []string {
	proto := g.AllowProtocols
	if proto == "" {
		proto = "file"
	}
	env := []string{
		"PATH=" + filepath.Dir(g.Bin),
		"HOME=" + os.TempDir(),
		"LC_ALL=C",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=" + proto,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_ATTR_NOSYSTEM=1",
	}
	return append(env, extra...)
}

// run executes git in dir and returns stdout, at most limit bytes.
func (g Git) run(ctx context.Context, dir string, extraEnv []string, limit int64, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitStepTimeout)
	defer cancel()
	full := append([]string{
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.pager=cat",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "advice.detachedHead=false",
	}, args...)
	cmd := exec.CommandContext(ctx, g.Bin, full...)
	cmd.Dir = dir
	cmd.Env = g.env(extraEnv...)
	out := &capped{limit: limit}
	cmd.Stdout = out
	stderr := &capped{limit: 2048}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(stderr.b)))
	}
	if out.over {
		return nil, ErrTooLarge
	}
	return out.b, nil
}

func (g Git) line(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := g.run(ctx, dir, nil, 64<<10, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

type capped struct {
	b     []byte
	limit int64
	over  bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.limit - int64(len(c.b))
	if int64(len(p)) > room {
		c.over = true
		if room > 0 {
			c.b = append(c.b, p[:room]...)
		}
		return len(p), nil
	}
	c.b = append(c.b, p...)
	return len(p), nil
}

var objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// CaptureWorktree snapshots the checkout at dir. It never writes to the
// checkout or its index: the dirty files are staged into a private copy of the
// index.
func CaptureWorktree(ctx context.Context, g Git, dir string) (*WorktreeSnapshot, error) {
	top, err := g.line(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("sessionmove: %s is not a git worktree: %w", dir, err)
	}
	top, err = filepath.Abs(top)
	if err != nil {
		return nil, err
	}
	if err := refuseInProgress(ctx, g, top); err != nil {
		return nil, err
	}
	head, err := g.line(ctx, top, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || !objectID.MatchString(head) {
		return nil, ErrNoHead
	}
	m := WorktreeManifest{Path: top, Head: head}
	if branch, err := g.line(ctx, top, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		m.Branch = branch
	}
	if m.Branch != "" {
		if up, err := g.line(ctx, top, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); err == nil && up != "" {
			base, err := g.line(ctx, top, "rev-parse", "--verify", "--quiet", "@{u}^{commit}")
			if err == nil && objectID.MatchString(base) {
				// The bundle is relative to the merge base, so a branch that is
				// also behind its upstream still restores from a clone.
				mb, err := g.line(ctx, top, "merge-base", head, base)
				if err == nil && objectID.MatchString(mb) {
					m.Upstream, m.Base = up, mb
				}
			}
			if remote, err := g.line(ctx, top, "config", "--get", "branch."+m.Branch+".remote"); err == nil {
				m.Remote = remote
			}
		}
	}
	if m.Remote == "" {
		if remotes, err := g.line(ctx, top, "remote"); err == nil {
			for _, r := range strings.Fields(remotes) {
				if r == "origin" {
					m.Remote = r
				}
			}
		}
	}
	if m.Remote != "" {
		if u, err := g.line(ctx, top, "remote", "get-url", m.Remote); err == nil {
			m.Repo = RedactRepoURL(u)
		}
	}

	rangeSpec := head
	if m.Base != "" {
		rangeSpec = m.Base + ".." + head
	}
	count, err := g.line(ctx, top, "rev-list", "--count", rangeSpec)
	if err != nil {
		return nil, err
	}
	if m.Ahead, err = strconv.Atoi(count); err != nil {
		return nil, fmt.Errorf("sessionmove: rev-list count %q: %w", count, err)
	}

	snap := &WorktreeSnapshot{}
	var committed []string
	if m.Ahead > 0 {
		names, err := g.run(ctx, top, nil, 16<<20, "log", "--format=", "--name-only", "-z", "--no-renames", rangeSpec)
		if err != nil {
			return nil, err
		}
		committed = splitZ(names)
		if snap.Bundle, err = makeBundle(ctx, g, top, m.Base); err != nil {
			return nil, err
		}
		m.BundleSHA256 = digest(snap.Bundle)
	}

	dirty, diff, err := dirtyDiff(ctx, g, top)
	if err != nil {
		return nil, err
	}
	snap.Diff = diff
	if len(diff) > 0 {
		m.DiffSHA256 = digest(diff)
	}
	snap.Manifest = m
	if err := CheckCredentialFree(append(committed, dirty...), diff); err != nil {
		return nil, err
	}
	return snap, nil
}

// refuseInProgress refuses a worktree mid merge, rebase, cherry-pick, revert or
// bisect: its state is more than HEAD plus a diff.
func refuseInProgress(ctx context.Context, g Git, top string) error {
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG", "rebase-merge", "rebase-apply"} {
		p, err := g.line(ctx, top, "rev-parse", "--git-path", name)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(top, p)
		}
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("%w (%s)", ErrOperationInProgress, name)
		}
	}
	return nil
}

func makeBundle(ctx context.Context, g Git, top, base string) ([]byte, error) {
	tmp, err := os.MkdirTemp("", "sessionmove-bundle-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "b.bundle")
	args := []string{"bundle", "create", "--quiet", file, "HEAD"}
	if base != "" {
		args = append(args, "^"+base)
	}
	if _, err := g.run(ctx, top, nil, 4096, args...); err != nil {
		return nil, err
	}
	return readCapped(file, MaxBundleBytes)
}

// dirtyDiff stages the whole working tree into a private copy of the index and
// diffs it against HEAD. Returns the dirty paths and the binary diff.
func dirtyDiff(ctx context.Context, g Git, top string) ([]string, []byte, error) {
	idx, err := g.line(ctx, top, "rev-parse", "--git-path", "index")
	if err != nil {
		return nil, nil, err
	}
	if !filepath.IsAbs(idx) {
		idx = filepath.Join(top, idx)
	}
	tmp, err := os.MkdirTemp("", "sessionmove-index-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tmp)
	private := filepath.Join(tmp, "index")
	if err := copyFile(idx, private); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	env := []string{"GIT_INDEX_FILE=" + private}
	if _, err := g.run(ctx, top, env, 4096, "add", "--all", "--", "."); err != nil {
		return nil, nil, err
	}
	names, err := g.run(ctx, top, env, 16<<20, "diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD")
	if err != nil {
		return nil, nil, err
	}
	diff, err := g.run(ctx, top, env, MaxDiffBytes, "diff", "--cached", "--binary", "--full-index",
		"--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "HEAD")
	if err != nil {
		return nil, nil, err
	}
	return splitZ(names), diff, nil
}

// RestoreWorktree recreates the snapshot's worktree at dest. dest must not
// exist; its parent must. cloneFrom is the repository the target clones (it
// must hold Manifest.Base); empty means start from an empty repository, which
// works only when the bundle carries the whole history. On any failure the
// directory this call created is removed.
func RestoreWorktree(ctx context.Context, g Git, snap *WorktreeSnapshot, dest, cloneFrom string) (err error) {
	m := snap.Manifest
	if err := validateSnapshot(snap); err != nil {
		return err
	}
	if !filepath.IsAbs(dest) {
		return fmt.Errorf("sessionmove: restore path %q is not absolute", dest)
	}
	dest = filepath.Clean(dest)
	if _, err := os.Lstat(dest); err == nil {
		return ErrDestinationExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dest)
	if m.Branch != "" {
		if _, err := g.run(ctx, parent, nil, 4096, "check-ref-format", "--branch", m.Branch); err != nil {
			return fmt.Errorf("%w: branch name", ErrSnapshotMismatch)
		}
	}
	created := false
	defer func() {
		if err != nil && created {
			_ = os.RemoveAll(dest)
		}
	}()
	if cloneFrom != "" {
		if _, err := g.run(ctx, parent, nil, 4096, "clone", "--no-checkout", "--quiet", "--", cloneFrom, dest); err != nil {
			return err
		}
		created = true
		if m.Repo != "" && m.Repo != cloneFrom {
			if _, err := g.run(ctx, dest, nil, 4096, "remote", "set-url", "origin", m.Repo); err != nil {
				return err
			}
		}
	} else {
		if err := os.Mkdir(dest, 0o700); err != nil {
			return err
		}
		created = true
		if _, err := g.run(ctx, dest, nil, 4096, "init", "--quiet"); err != nil {
			return err
		}
		if m.Repo != "" && m.Remote != "" {
			if _, err := g.run(ctx, dest, nil, 4096, "remote", "add", "--", m.Remote, m.Repo); err != nil {
				return err
			}
		}
	}
	if m.Base != "" {
		if _, err := g.line(ctx, dest, "cat-file", "-e", m.Base+"^{commit}"); err != nil {
			return fmt.Errorf("sessionmove: upstream base %s is not in the cloned repository", m.Base)
		}
	}
	gitDir, err := g.line(ctx, dest, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	if len(snap.Bundle) > 0 {
		file := filepath.Join(gitDir, "sessionmove.bundle")
		if err := os.WriteFile(file, snap.Bundle, 0o600); err != nil {
			return err
		}
		_, ferr := g.run(ctx, dest, nil, 4096, "fetch", "--quiet", "--no-tags", "--", file, "HEAD")
		_ = os.Remove(file)
		if ferr != nil {
			return ferr
		}
		got, err := g.line(ctx, dest, "rev-parse", "--verify", "--quiet", "FETCH_HEAD^{commit}")
		if err != nil || got != m.Head {
			return fmt.Errorf("%w: bundle head", ErrSnapshotMismatch)
		}
	}
	if _, err := g.line(ctx, dest, "cat-file", "-e", m.Head+"^{commit}"); err != nil {
		return fmt.Errorf("%w: head %s not available", ErrSnapshotMismatch, m.Head)
	}
	if m.Branch != "" {
		if _, err := g.run(ctx, dest, nil, 4096, "checkout", "--quiet", "-B", m.Branch, m.Head); err != nil {
			return err
		}
		if m.Upstream != "" {
			if _, err := g.line(ctx, dest, "rev-parse", "--verify", "--quiet", "refs/remotes/"+m.Upstream); err == nil {
				if _, err := g.run(ctx, dest, nil, 4096, "branch", "--quiet", "--set-upstream-to="+m.Upstream, m.Branch); err != nil {
					return err
				}
			}
		}
	} else {
		if _, err := g.run(ctx, dest, nil, 4096, "checkout", "--quiet", "--detach", m.Head); err != nil {
			return err
		}
	}
	if len(snap.Diff) > 0 {
		file := filepath.Join(gitDir, "sessionmove.diff")
		if err := os.WriteFile(file, snap.Diff, 0o600); err != nil {
			return err
		}
		_, aerr := g.run(ctx, dest, nil, 4096, "apply", "--binary", "--whitespace=nowarn", "--", file)
		_ = os.Remove(file)
		if aerr != nil {
			return aerr
		}
	}
	got, err := g.line(ctx, dest, "rev-parse", "HEAD")
	if err != nil || got != m.Head {
		return fmt.Errorf("%w: restored head", ErrSnapshotMismatch)
	}
	return nil
}

func validateSnapshot(snap *WorktreeSnapshot) error {
	m := snap.Manifest
	if !objectID.MatchString(m.Head) || (m.Base != "" && !objectID.MatchString(m.Base)) {
		return fmt.Errorf("%w: object id", ErrSnapshotMismatch)
	}
	if m.Ahead < 0 || (m.Ahead == 0) != (len(snap.Bundle) == 0) {
		return fmt.Errorf("%w: ahead count", ErrSnapshotMismatch)
	}
	if len(snap.Bundle) > MaxBundleBytes || len(snap.Diff) > MaxDiffBytes {
		return ErrTooLarge
	}
	if hashOrEmpty(snap.Bundle) != m.BundleSHA256 || hashOrEmpty(snap.Diff) != m.DiffSHA256 {
		return fmt.Errorf("%w: payload digest", ErrSnapshotMismatch)
	}
	if strings.HasPrefix(m.Remote, "-") {
		return fmt.Errorf("%w: remote name", ErrSnapshotMismatch)
	}
	return CheckCredentialFree(nil, snap.Diff)
}

// credentialNames are base names, lowercased, that hold secrets: harness
// sign-ins, cloud and package-registry credentials, SSH keys and env files.
var credentialNames = map[string]bool{
	".credentials.json": true, "credentials.json": true, "auth.json": true,
	"oauth_creds.json": true, "credentials": true, ".netrc": true, "_netrc": true,
	".git-credentials": true, ".npmrc": true, ".pypirc": true, ".pgpass": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
	".env": true, "secrets.yaml": true, "secrets.yml": true,
}

// credentialExts are extensions, lowercased, of key and keystore files.
var credentialExts = map[string]bool{".pem": true, ".key": true, ".p12": true, ".pfx": true, ".jks": true, ".keystore": true}

var privateKeyMarker = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)

// IsCredentialPath reports whether a repository-relative path names a file that
// holds a credential and must never be moved.
func IsCredentialPath(p string) bool {
	base := strings.ToLower(path.Base(filepath.ToSlash(p)))
	if credentialNames[base] {
		return true
	}
	if strings.HasPrefix(base, ".env.") && base != ".env.example" && base != ".env.sample" && base != ".env.template" {
		return true
	}
	return credentialExts[path.Ext(base)]
}

// CheckCredentialFree refuses a snapshot that names a credential file or whose
// diff carries a private key.
func CheckCredentialFree(paths []string, diff []byte) error {
	for _, p := range paths {
		if IsCredentialPath(p) {
			return fmt.Errorf("%w: %s", ErrCredentialFile, p)
		}
	}
	if privateKeyMarker.Match(diff) {
		return fmt.Errorf("%w: private key in a changed file", ErrCredentialFile)
	}
	return nil
}

// RedactRepoURL drops userinfo, query and fragment from a URL-form remote. An
// scp-like remote (user@host:path) keeps its user, which is not a secret.
func RedactRepoURL(raw string) string {
	if !strings.Contains(raw, "://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func splitZ(b []byte) []string {
	var out []string
	for _, s := range bytes.Split(b, []byte{0}) {
		if len(s) > 0 {
			out = append(out, string(s))
		}
	}
	return out
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashOrEmpty(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return digest(b)
}

func readCapped(file string, limit int64) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, ErrTooLarge
	}
	return b, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
