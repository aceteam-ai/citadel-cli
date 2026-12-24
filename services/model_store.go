// services/model_store.go
//
// Operator-configured model store root per engine (aceteam-ai/citadel-cli#2203,
// slice of #2174 and #682).
//
// The llamacpp and bonsai compose files mount one host directory at /models.
// Until this file that directory was fixed at ~/citadel-cache/<dir>, so an
// operator whose weights already sit on a mounted shared model cache got a
// second copy on the node's own disk. A manifest `model_store:` map (engine ->
// absolute path) now moves it, and ResolveModelStore is the ONE function that
// decides what that path means: the compose mount (via ModelStoreComposeEnv),
// MODEL_CACHE_PULL, the eviction refusal and `citadel services` all call it, so
// they can never disagree about which directory is in play.
//
// An unset store is the Citadel-owned default, unchanged: ModelStoreComposeEnv
// injects an explicit empty value, which makes the compose `:-` default render
// exactly the pre-#2203 mount.
//
// A configured root is operator-managed:
//   - it must be an absolute path to an existing directory (Docker would
//     otherwise create a missing bind source as root) that is not itself a
//     symlink, not world-writable and, unless the manifest allows it, owned by
//     the user running Citadel;
//   - Citadel writes into it only when it owns it and every parent directory is
//     trusted without model_store_allow_foreign_owner; every other store is
//     mounted read-only and never written, indexed, garbage-collected or evicted;
//   - it may be a flat directory of GGUF files or a Hugging Face hub layout
//     (models--org--repo/snapshots/<rev>/...); LocateFile resolves the pinned
//     revision's files in place, without copying.
package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

// Compose env var names the llamacpp/bonsai templates reference for the model
// store. The path variable defaults (compose `:-`) to today's literal mount;
// the mode variable is empty or "ro" and renders as an optional `:ro` suffix.
const (
	EnvLlamacppModelStore       = "CITADEL_LLAMACPP_MODEL_STORE"
	EnvLlamAmpereModelStore     = "CITADEL_LLAMAMPERE_MODEL_STORE"
	EnvLlamAmpereModelStoreMode = "CITADEL_LLAMAMPERE_MODEL_STORE_MODE"
	EnvLlamacppModelStoreMode   = "CITADEL_LLAMACPP_MODEL_STORE_MODE"
	EnvBonsaiModelStore         = "CITADEL_BONSAI_MODEL_STORE"
	EnvBonsaiModelStoreMode     = "CITADEL_BONSAI_MODEL_STORE_MODE"
	EnvBasaltModelStore         = "CITADEL_BASALT_MODEL_STORE"
	EnvBasaltModelStoreMode     = "CITADEL_BASALT_MODEL_STORE_MODE"
)

type modelStoreVars struct{ path, mode string }

// modelStoreEnv maps each engine that honors `model_store` to its compose vars.
// Each mounts one flat model directory at /models.
var modelStoreEnv = map[string]modelStoreVars{
	"llamacpp":   {EnvLlamacppModelStore, EnvLlamacppModelStoreMode},
	"llamampere": {EnvLlamAmpereModelStore, EnvLlamAmpereModelStoreMode},
	"bonsai":     {EnvBonsaiModelStore, EnvBonsaiModelStoreMode},
	"basalt":     {EnvBasaltModelStore, EnvBasaltModelStoreMode},
}

// ModelStoreEnvVarName returns the compose env var carrying an engine's store
// path, and whether the engine honors `model_store` at all.
func ModelStoreEnvVarName(engine string) (string, bool) {
	v, ok := modelStoreEnv[engine]
	return v.path, ok
}

// ModelStoreEngines lists the engines that honor `model_store`, sorted.
func ModelStoreEngines() []string {
	names := make([]string, 0, len(modelStoreEnv))
	for name := range modelStoreEnv {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ComposeConsumesModelStore reports whether a compose file's content references
// the engine's store variable. A stale or hand-edited materialized file that
// lacks it would keep mounting the default directory while MODEL_CACHE_PULL
// targeted the configured one, so the start paths refuse instead.
func ComposeConsumesModelStore(composeContent, engine string) bool {
	v, ok := modelStoreEnv[engine]
	if !ok {
		return false
	}
	return strings.Contains(composeContent, v.path) && strings.Contains(composeContent, v.mode)
}

// ModelStoreConfig is the manifest's model-store configuration.
type ModelStoreConfig struct {
	// Roots maps an engine name to the absolute host directory it serves from.
	Roots map[string]string
	// AllowForeignOwner lists engines whose store may be owned by another user.
	// Such a store is always read-only to Citadel.
	AllowForeignOwner []string
}

func (c ModelStoreConfig) allows(engine string) bool {
	for _, e := range c.AllowForeignOwner {
		if e == engine {
			return true
		}
	}
	return false
}

// StoreLayout describes what a store root holds.
type StoreLayout string

const (
	StoreLayoutEmpty   StoreLayout = "empty"
	StoreLayoutGGUFDir StoreLayout = "gguf-dir"
	StoreLayoutHFHub   StoreLayout = "hf-hub"
	StoreLayoutMixed   StoreLayout = "mixed"
)

// ModelStore is a resolved, validated model store.
type ModelStore struct {
	Engine string
	// Root is the absolute, symlink-resolved host directory mounted at /models.
	Root string
	// Custom is false for the Citadel-owned default under ~/citadel-cache.
	Custom bool
	Layout StoreLayout
	// Owned is true when Citadel may write into Root. A custom store that the
	// running user does not own, or cannot write, is not owned.
	Owned bool
	// ReadOnlyReason says why Owned is false, for logs and `citadel services`.
	ReadOnlyReason string
}

// ReadOnly reports whether the store is mounted read-only and never written.
func (s ModelStore) ReadOnly() bool { return !s.Owned }

// Describe renders the store for logs and operator surfaces.
func (s ModelStore) Describe() string {
	if !s.Custom {
		return s.Root + " (default)"
	}
	mode := "read-write"
	if s.ReadOnly() {
		mode = "read-only"
	}
	return fmt.Sprintf("%s (%s, %s)", s.Root, s.Layout, mode)
}

// ErrModelStoreRefused wraps every refusal ResolveModelStore returns.
var ErrModelStoreRefused = errors.New("model store refused")

func refuseStore(engine, format string, args ...any) error {
	return fmt.Errorf("%w: model_store for %s: %s", ErrModelStoreRefused, engine, fmt.Sprintf(format, args...))
}

// storeDirStat is what the owner and mode checks read. Seams (statStoreDir,
// processUID, processGID) let tests simulate a foreign owner or group
// without chown.
type storeDirStat struct {
	Perm       fs.FileMode
	Sticky     bool
	PermsKnown bool
	UID        int
	OwnerKnown bool
	GID        int
	GroupKnown bool
}

var (
	statStoreDir = defaultStatStoreDir
	processUID   = os.Geteuid
	processGID   = os.Getegid
)

// ValidateModelStoreConfig refuses configuration that no engine would read:
// an unsupported engine key, an empty path, or an allow entry for an engine
// with no store. It does not touch the filesystem.
func ValidateModelStoreConfig(cfg ModelStoreConfig) error {
	for engine, root := range cfg.Roots {
		if _, ok := modelStoreEnv[engine]; !ok {
			return fmt.Errorf("%w: model_store is not supported for %q (supported: %s)",
				ErrModelStoreRefused, engine, strings.Join(ModelStoreEngines(), ", "))
		}
		if strings.TrimSpace(root) == "" {
			return refuseStore(engine, "path is empty")
		}
	}
	for _, engine := range cfg.AllowForeignOwner {
		if _, ok := modelStoreEnv[engine]; !ok {
			return fmt.Errorf("%w: model_store_allow_foreign_owner names unsupported engine %q (supported: %s)",
				ErrModelStoreRefused, engine, strings.Join(ModelStoreEngines(), ", "))
		}
		if _, ok := cfg.Roots[engine]; !ok {
			return fmt.Errorf("%w: model_store_allow_foreign_owner names %q, which has no model_store entry",
				ErrModelStoreRefused, engine)
		}
	}
	return nil
}

// ResolveModelStore is the single authority for an engine's model store.
// defaultRoot is the engine's Citadel-owned directory (~/citadel-cache/<dir>),
// supplied by the caller because the home directory resolver lives outside
// this leaf package. An engine with no configured root resolves to that
// default untouched (no filesystem access, so a missing default is created by
// the engine exactly as before). A configured root is validated; any problem
// returns an error wrapping ErrModelStoreRefused.
func ResolveModelStore(engine string, cfg ModelStoreConfig, defaultRoot string) (ModelStore, error) {
	configured, hasRoot := cfg.Roots[engine]
	if !hasRoot {
		return ModelStore{Engine: engine, Root: defaultRoot, Layout: StoreLayoutGGUFDir, Owned: true}, nil
	}
	if _, ok := modelStoreEnv[engine]; !ok {
		return ModelStore{}, fmt.Errorf("%w: model_store is not supported for %q (supported: %s)",
			ErrModelStoreRefused, engine, strings.Join(ModelStoreEngines(), ", "))
	}
	root, err := checkStoreRootPath(engine, configured)
	if err != nil {
		return ModelStore{}, err
	}
	// The leaf must not be a symlink: its target could be retargeted after this
	// check. Intermediate links are fine and are resolved here so the mount
	// names the real directory.
	leaf, err := os.Lstat(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ModelStore{}, refuseStore(engine, "%s does not exist; create it first (Citadel never creates an operator store)", root)
		}
		return ModelStore{}, refuseStore(engine, "cannot inspect %s: %v", root, err)
	}
	if leaf.Mode()&fs.ModeSymlink != 0 {
		return ModelStore{}, refuseStore(engine, "%s is a symbolic link; configure the directory it points to", root)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return ModelStore{}, refuseStore(engine, "cannot resolve %s: %v", root, err)
	}
	// The resolved path, not the configured string, is what reaches the compose
	// volume entry, so it gets the same character and root checks: an ancestor
	// symlink may point somewhere whose name carries a ':' (which would turn
	// `<dir>:/models` into a different bind) or a control character.
	if err := checkStoreRootChars(engine, real); err != nil {
		return ModelStore{}, err
	}
	if filepath.Dir(real) == real {
		return ModelStore{}, refuseStore(engine, "%s resolves to a filesystem root", root)
	}
	st, err := statStoreDir(real)
	if err != nil {
		return ModelStore{}, refuseStore(engine, "%s is not a usable directory: %v", real, err)
	}
	if st.PermsKnown && st.Perm&0o002 != 0 {
		return ModelStore{}, refuseStore(engine, "%s is world-writable (mode %04o); anyone on this host could replace the weights it serves", real, st.Perm)
	}
	ancestorNeedsFlag, err := checkStoreAncestors(engine, real, cfg.allows(engine))
	if err != nil {
		return ModelStore{}, err
	}

	store := ModelStore{Engine: engine, Root: real, Custom: true}
	mine := st.OwnerKnown && st.UID == processUID()
	switch {
	case ancestorNeedsFlag:
		store.ReadOnlyReason = "a parent directory is group-writable and was accepted only by model_store_allow_foreign_owner (read-only, so a member of that group cannot redirect a write)"
	case mine && st.PermsKnown && st.Perm&0o200 != 0:
		store.Owned = true
	case mine:
		store.ReadOnlyReason = "the directory is not writable by its owner"
	case cfg.allows(engine):
		if st.OwnerKnown {
			store.ReadOnlyReason = fmt.Sprintf("owned by uid %d, not the user running Citadel (allowed by model_store_allow_foreign_owner)", st.UID)
		} else {
			store.ReadOnlyReason = "ownership cannot be determined on " + runtime.GOOS + " (allowed by model_store_allow_foreign_owner)"
		}
	case st.OwnerKnown:
		return ModelStore{}, refuseStore(engine, "%s is owned by uid %d, not the user running Citadel; set model_store_allow_foreign_owner to use it read-only", real, st.UID)
	default:
		return ModelStore{}, refuseStore(engine, "ownership of %s cannot be determined on %s; set model_store_allow_foreign_owner to use it read-only", real, runtime.GOOS)
	}
	store.Layout = detectStoreLayout(real)
	return store, nil
}

// checkStoreRootPath refuses a path that is not an absolute, clean-enough host
// path safe to hand to a compose volume entry.
func checkStoreRootPath(engine, raw string) (string, error) {
	if raw != strings.TrimSpace(raw) || raw == "" {
		return "", refuseStore(engine, "path %q has leading or trailing whitespace or is empty", raw)
	}
	if err := checkStoreRootChars(engine, raw); err != nil {
		return "", err
	}
	if !filepath.IsAbs(raw) {
		return "", refuseStore(engine, "path %q is not absolute", raw)
	}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return "", refuseStore(engine, "path %q contains a .. segment", raw)
		}
	}
	clean := filepath.Clean(raw)
	if filepath.Dir(clean) == clean {
		return "", refuseStore(engine, "path %q is a filesystem root", raw)
	}
	return clean, nil
}

// checkStoreRootChars refuses control characters (including a newline) and a
// colon, either of which would corrupt or re-split the compose volume entry.
// A drive-letter colon at index 1 is the one legitimate use, on Windows only.
// It runs on the configured string and again on the symlink-resolved path.
func checkStoreRootChars(engine, p string) error {
	for _, r := range p {
		if r < ' ' || r == 0x7f {
			return refuseStore(engine, "path contains a control character")
		}
	}
	if i := strings.IndexByte(p, ':'); i >= 0 && !(runtime.GOOS == "windows" && i == 1) {
		return refuseStore(engine, "path %q contains ':', which the compose volume syntax cannot carry", p)
	}
	return nil
}

// checkStoreAncestors refuses a store whose parent directories could be
// swapped by another user between this check and the bind: an ancestor that is
// other-writable without the sticky bit, or group-writable without the sticky
// bit whose ownership the operator has not accepted (aceteam-ai/citadel-cli
// #2238):
//
//   - an ancestor the running user owns is accepted when it is group-writable
//     only if its group is the process's effective group -- the private-group
//     norm creates every directory that way, but another group would let
//     other users write it;
//   - an ancestor owned by someone else is accepted only under
//     model_store_allow_foreign_owner: a shared setgid cache tree owned by
//     another user (group-writable, not sticky) is exactly the shared-cache
//     shape the feature targets, and the flag is the operator's explicit
//     opt-in to that path's trust. An ancestor accepted only because of the
//     flag is reported through flagOnly so the caller can keep the store
//     read-only: the flag has always meant read access, and a group member
//     could still rename the path entry under such an ancestor.
//
// Where permission bits are unknown (Windows) nothing is checked.
func checkStoreAncestors(engine, real string, allowForeign bool) (flagOnly bool, err error) {
	for dir := filepath.Dir(real); ; dir = filepath.Dir(dir) {
		st, err := statStoreDir(dir)
		if err != nil {
			return flagOnly, refuseStore(engine, "cannot inspect parent directory %s: %v", dir, err)
		}
		if st.PermsKnown && !st.Sticky {
			mine := st.OwnerKnown && st.UID == processUID()
			switch {
			case st.Perm&0o002 != 0:
				return flagOnly, refuseStore(engine, "parent directory %s is writable by others (mode %04o) and not sticky; another user could replace the store", dir, st.Perm)
			case st.Perm&0o020 != 0:
				privateGroup := mine && st.GroupKnown && st.GID == processGID()
				if !allowForeign && !privateGroup {
					return flagOnly, refuseStore(engine, "parent directory %s is group-writable (mode %04o) and not sticky; another user could replace the store (its group is not the process's effective group, or it is owned by another user without model_store_allow_foreign_owner)", dir, st.Perm)
				}
				if !privateGroup {
					flagOnly = true
				}
			}
		}
		if filepath.Dir(dir) == dir {
			return flagOnly, nil
		}
	}
}

// detectStoreLayout classifies a store root from its top level only.
func detectStoreLayout(root string) StoreLayout {
	d, err := os.Open(root)
	if err != nil {
		return StoreLayoutEmpty
	}
	defer d.Close()
	entries, _ := d.ReadDir(4096)
	hasHub, hasOther := false, false
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, "."):
		case strings.HasPrefix(name, "models--") && e.IsDir():
			hasHub = true
		default:
			hasOther = true
		}
	}
	switch {
	case hasHub && hasOther:
		return StoreLayoutMixed
	case hasHub:
		return StoreLayoutHFHub
	case hasOther:
		return StoreLayoutGGUFDir
	}
	return StoreLayoutEmpty
}

// ModelStoreComposeEnv returns env with exactly one effective store path entry
// and one mode entry for an engine that honors `model_store`, after removing
// every inherited duplicate. An unset store, and any refused store, yields two
// explicit empty entries, so the compose `:-` default renders the pre-#2203
// mount and an ambient shell or .env value can never redirect a mount that was
// not validated. A refused store also returns the refusal: strict callers
// refuse the start, best-effort callers log it and proceed with the default
// mount (their pull refuses the same store, so the two never disagree).
//
// For an engine that does not honor the field, env is returned unchanged.
func ModelStoreComposeEnv(env []string, engine string, cfg ModelStoreConfig, defaultRoot string) ([]string, error) {
	vars, ok := modelStoreEnv[engine]
	if !ok {
		return env, nil
	}
	pathVal, modeVal := "", ""
	var err error
	if verr := ValidateModelStoreConfig(cfg); verr != nil {
		err = verr
	} else {
		var store ModelStore
		store, err = ResolveModelStore(engine, cfg, defaultRoot)
		if err == nil && store.Custom {
			pathVal = store.Root
			if store.ReadOnly() {
				modeVal = "ro"
			}
		}
	}
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key != vars.path && key != vars.mode {
			out = append(out, entry)
		}
	}
	return append(out, vars.path+"="+pathVal, vars.mode+"="+modeVal), err
}

// StoreFile is a file located inside a store.
type StoreFile struct {
	// Rel is the slash path relative to the store root, which is also its path
	// under /models in the container (what LLAMACPP_MODEL / BONSAI_MODEL carry).
	Rel  string
	Size int64
	// Layout is StoreLayoutGGUFDir for a flat file, StoreLayoutHFHub for a
	// snapshot file.
	Layout StoreLayout
}

// ErrStoreFileNotFound reports a file absent from the store.
var ErrStoreFileNotFound = errors.New("file not found in model store")

var (
	reStoreRepo     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)?$`)
	reStoreRevision = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	reStoreCommit   = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	reStoreSHA256   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// ValidStoreRelPath reports whether rel is a plain slash-separated relative
// path with no empty, "." or ".." element.
func ValidStoreRelPath(rel string) bool {
	if rel == "" || len(rel) > 512 || strings.ContainsAny(rel, "\\\x00") || strings.HasPrefix(rel, "/") {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return path.Clean(rel) == rel
}

// ValidStoreSHA256 reports whether s is a 64-digit hex digest.
func ValidStoreSHA256(s string) bool { return reStoreSHA256.MatchString(s) }

// LocateFile finds repo's file rel in the store without copying anything:
// first as a flat file at rel, then in a Hugging Face hub layout at
// models--<org>--<name>/snapshots/<rev>/rel. revision may be a commit hash
// (the snapshot directory name) or a ref name read from refs/<name>; empty
// means refs/main, else the only snapshot present. Symlinks inside the store
// (hub snapshots point into blobs/) are followed only while they stay inside
// the root; an escape is an error, not "not found". The returned Size is the
// size of the file the lookup resolved.
func (s ModelStore) LocateFile(repo, revision, rel string) (StoreFile, error) {
	if !ValidStoreRelPath(rel) {
		return StoreFile{}, fmt.Errorf("invalid model file path %q", rel)
	}
	if repo != "" && !reStoreRepo.MatchString(repo) {
		return StoreFile{}, fmt.Errorf("invalid repo id %q", repo)
	}
	if revision != "" && !reStoreRevision.MatchString(revision) {
		return StoreFile{}, fmt.Errorf("invalid revision %q", revision)
	}
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return StoreFile{}, fmt.Errorf("open model store: %w", err)
	}
	defer root.Close()

	// A pinned revision names a hub snapshot; a top-level file of the same name
	// must never satisfy it, so the flat lookup only runs without one.
	if revision == "" {
		if sf, err := statStoreFile(root, rel, StoreLayoutGGUFDir); err == nil {
			return sf, nil
		} else if !errors.Is(err, ErrStoreFileNotFound) {
			return StoreFile{}, err
		}
	}
	if repo == "" {
		return StoreFile{}, fmt.Errorf("%w: %s", ErrStoreFileNotFound, rel)
	}
	snap, err := hubSnapshotDir(root, repo, revision)
	if err != nil {
		return StoreFile{}, err
	}
	return statStoreFile(root, snap+"/"+rel, StoreLayoutHFHub)
}

func statStoreFile(root *os.Root, rel string, layout StoreLayout) (StoreFile, error) {
	info, err := root.Stat(filepath.FromSlash(rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return StoreFile{}, fmt.Errorf("%w: %s", ErrStoreFileNotFound, rel)
		}
		return StoreFile{}, fmt.Errorf("model store file %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		return StoreFile{}, fmt.Errorf("model store entry %s is not a regular file", rel)
	}
	return StoreFile{Rel: rel, Size: info.Size(), Layout: layout}, nil
}

// hubSnapshotDir resolves the snapshot directory (relative to the root) for
// repo at revision. Only a genuinely absent directory or ref is "not found": a
// symlink leaving the store or any other failure is returned as an error, the
// same as at file level.
func hubSnapshotDir(root *os.Root, repo, revision string) (string, error) {
	repoDir := "models--" + strings.ReplaceAll(repo, "/", "--")
	snapshots := repoDir + "/snapshots"
	notFound := func() (string, error) {
		return "", fmt.Errorf("%w: no snapshot of %s", ErrStoreFileNotFound, repo)
	}
	isDir := func(rel string) (bool, error) {
		info, err := root.Stat(filepath.FromSlash(rel))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return false, fmt.Errorf("model store entry %s: %w", rel, err)
		}
		return info.IsDir(), nil
	}
	snapshotAt := func(commit string) (string, error) {
		ok, err := isDir(snapshots + "/" + commit)
		if err != nil {
			return "", err
		}
		if !ok {
			return notFound()
		}
		return snapshots + "/" + commit, nil
	}
	if revision != "" && reStoreCommit.MatchString(revision) {
		return snapshotAt(revision)
	}
	ref := revision
	if ref == "" {
		ref = "main"
	}
	commit, found, err := readStoreRef(root, repoDir+"/refs/"+ref)
	if err != nil {
		return "", err
	}
	if found {
		return snapshotAt(commit)
	}
	if revision != "" {
		return notFound()
	}
	// No refs/main: use the only snapshot when there is exactly one.
	d, err := root.Open(filepath.FromSlash(snapshots))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return notFound()
		}
		return "", fmt.Errorf("model store entry %s: %w", snapshots, err)
	}
	defer d.Close()
	entries, _ := d.ReadDir(8)
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) != 1 {
		return notFound()
	}
	return snapshots + "/" + dirs[0], nil
}

// readStoreRef reads a hub ref file. A missing file or one that does not hold a
// commit hash is "not found" (false, nil); any other failure is an error.
func readStoreRef(root *os.Root, rel string) (commit string, found bool, err error) {
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("model store entry %s: %w", rel, err)
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, 128))
	if err != nil {
		return "", false, fmt.Errorf("model store entry %s: %w", rel, err)
	}
	commit = strings.TrimSpace(string(buf))
	if !reStoreCommit.MatchString(commit) {
		return "", false, nil
	}
	return commit, true, nil
}

// maxSnapshotFiles bounds SnapshotFiles.
const maxSnapshotFiles = 4096

// SnapshotFiles lists the regular files of repo's hub snapshot (revision as in
// LocateFile; empty means refs/main, else the only snapshot) as store-relative
// slash paths, which are also their paths under /models. Symlinks resolving
// inside the store (the hub layout's own blobs links) count as the files they
// name; one leaving the store is an error. An absent repo is
// ErrStoreFileNotFound. Nothing is written.
func (s ModelStore) SnapshotFiles(repo, revision string) ([]string, error) {
	if !reStoreRepo.MatchString(repo) {
		return nil, fmt.Errorf("invalid repo id %q", repo)
	}
	if revision != "" && !reStoreRevision.MatchString(revision) {
		return nil, fmt.Errorf("invalid revision %q", revision)
	}
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return nil, fmt.Errorf("open model store: %w", err)
	}
	defer root.Close()
	snap, err := hubSnapshotDir(root, repo, revision)
	if err != nil {
		return nil, err
	}
	var files []string
	var walkErr error
	_ = fs.WalkDir(root.FS(), snap, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			walkErr = fmt.Errorf("model store entry %s: %w", p, werr)
			return fs.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		info, serr := root.Stat(filepath.FromSlash(p))
		if serr != nil {
			if errors.Is(serr, fs.ErrNotExist) {
				return nil // dangling link: not a file
			}
			walkErr = fmt.Errorf("model store entry %s: %w", p, serr)
			return fs.SkipAll
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if len(files) >= maxSnapshotFiles {
			walkErr = fmt.Errorf("snapshot of %s has more than %d files", repo, maxSnapshotFiles)
			return fs.SkipAll
		}
		files = append(files, p)
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.Strings(files)
	return files, nil
}

// VerifySHA256 hashes the store file at rel and compares it with want. It reads
// through the store root, so a symlink leaving the root is refused.
func (s ModelStore) VerifySHA256(ctx context.Context, rel, want string) error {
	if !ValidStoreSHA256(want) {
		return fmt.Errorf("invalid sha256 %q", want)
	}
	if !ValidStoreRelPath(rel) {
		return fmt.Errorf("invalid model file path %q", rel)
	}
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := f.Read(buf)
		h.Write(buf[:n])
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch for %s: have %s, want %s", rel, got, strings.ToLower(want))
	}
	return nil
}
