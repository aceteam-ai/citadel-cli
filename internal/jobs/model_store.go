// internal/jobs/model_store.go
//
// Job-side glue for the operator-configured model store root per engine
// (aceteam-ai/citadel-cli#2203). services.ResolveModelStore owns what a
// configured path means; this file feeds it the manifest, turns it into the
// compose env at the best-effort `up` sites, and gives MODEL_CACHE_PULL its
// "present and verified is a no-op, never write into a store Citadel does not
// own" gate.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/clilog"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// modelStoreConfigProvider supplies the node manifest's model-store
// configuration to the handlers that have no config directory of their own
// (ModelCachePullHandler is a zero value). cmd installs it at init, reading the
// manifest on every call so an APPLY_DEVICE_CONFIG change takes effect for the
// next job. Nil means "no store configured": every engine keeps its default.
var modelStoreConfigProvider func() services.ModelStoreConfig

// SetModelStoreConfigProvider installs the provider. Call it before any worker
// starts; it is not synchronized.
func SetModelStoreConfigProvider(fn func() services.ModelStoreConfig) {
	modelStoreConfigProvider = fn
}

func currentModelStoreConfig() services.ModelStoreConfig {
	if modelStoreConfigProvider == nil {
		return services.ModelStoreConfig{}
	}
	return modelStoreConfigProvider()
}

// defaultStoreRootFor is the Citadel-owned default directory for an engine.
func defaultStoreRootFor(engine string) string {
	switch engine {
	case "llamacpp", "llamampere": // one shared directory (services.EngineCacheDirs)
		return llamaCppCacheDirFn()
	case "bonsai":
		return defaultBonsaiCacheDir()
	case "basalt":
		return defaultBasaltCacheDir()
	}
	return ""
}

// defaultBasaltCacheDir is the Citadel-owned default ~/citadel-cache/basalt,
// the directory services/compose/basalt.yml mounts at /models.
func defaultBasaltCacheDir() string {
	home, err := platform.UserHomeDir()
	if err != nil {
		return filepath.Join("citadel-cache", services.BasaltCacheDirName)
	}
	return filepath.Join(home, "citadel-cache", services.BasaltCacheDirName)
}

// modelStoreFor resolves an engine's store from the node manifest. It is the
// one call the pull, evict and display paths make.
func modelStoreFor(engine string) (services.ModelStore, error) {
	cfg := currentModelStoreConfig()
	if err := services.ValidateModelStoreConfig(cfg); err != nil {
		return services.ModelStore{}, err
	}
	return services.ResolveModelStore(engine, cfg, defaultStoreRootFor(engine))
}

// modelStoreRoot returns the resolved store root, or fallback when the store is
// refused. It is for read-only display and lookup callers ONLY: it never checks
// Owned and silently falls back to the default. Anything that writes or deletes
// must call modelStoreFor once, honor the error and Owned, and keep using that
// store's Root rather than resolving again.
func modelStoreRoot(engine, fallback string) string {
	store, err := modelStoreFor(engine)
	if err != nil {
		return fallback
	}
	return store.Root
}

// modelStoreConfigFromManifestFile reads the model-store configuration from the
// manifest at path. A missing or unparseable file is "none configured" (the
// best-effort compose-up sites then render the default mount).
func modelStoreConfigFromManifestFile(path string) services.ModelStoreConfig {
	data, err := os.ReadFile(path)
	if err != nil {
		return services.ModelStoreConfig{}
	}
	var m serviceManifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return services.ModelStoreConfig{}
	}
	return services.ModelStoreConfig{Roots: m.ModelStore, AllowForeignOwner: m.ModelStoreAllowForeignOwner}
}

// modelStoreComposeEnvFromManifest normalizes env's model-store entries for
// engine from the manifest at manifestPath. Used by every `up` site that does
// not hold a parsed manifest. A refused store degrades to the default mount
// plus a returned error for the caller to log; the matching MODEL_CACHE_PULL
// refuses the same store, so the two never disagree.
func modelStoreComposeEnvFromManifest(env []string, manifestPath, engine string) ([]string, error) {
	if _, ok := services.ModelStoreEnvVarName(engine); !ok {
		return env, nil
	}
	return services.ModelStoreComposeEnv(env, engine, modelStoreConfigFromManifestFile(manifestPath), defaultStoreRootFor(engine))
}

// requireComposeConsumesModelStore makes sure the compose file about to be used
// mounts the configured store; a stale or hand-edited file would keep mounting
// the default while MODEL_CACHE_PULL targets the configured one.
func (h *ServiceHandler) requireComposeConsumesModelStore(serviceName, composePath string) error {
	ok, err := h.composeConsumes(serviceName, composePath, func(content string) bool {
		return services.ComposeConsumesModelStore(content, serviceName)
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("model_store is set for %s but its compose file does not reference its model-store variables (a hand-edited compose file); remove the edit so citadel can re-materialize it, or remove model_store", serviceName)
	}
	return nil
}

// ErrModelStoreReadOnly reports that a pull needs to write into a store
// Citadel does not own.
var ErrModelStoreReadOnly = errors.New("model store is read-only to citadel")

var (
	reStorePullRevision = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// storeRequest is one file a pull needs. SizeKnown says Size is a verified
// expectation (a zero Size with SizeKnown set means an empty file); SHA256 empty
// means the request pins no digest.
type storeRequest struct {
	Path      string
	Size      int64
	SizeKnown bool
	SHA256    string
}

// storePullOptions reads the optional `revision` and `sha256` payload keys:
// revision names the hub snapshot (commit hash or ref) to resolve; sha256 is a
// JSON object mapping a repo-relative file to its pinned digest.
func storePullOptions(payload map[string]string) (revision string, pins map[string]string, err error) {
	revision = strings.TrimSpace(payload["revision"])
	if revision != "" && !reStorePullRevision.MatchString(revision) {
		return "", nil, ErrUnsafeModelArgument
	}
	raw := strings.TrimSpace(payload["sha256"])
	if raw == "" {
		return revision, nil, nil
	}
	var in map[string]string
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return "", nil, fmt.Errorf("payload sha256 must be a JSON object of path to digest: %w", err)
	}
	pins = make(map[string]string, len(in))
	for p, d := range in {
		if !services.ValidStoreRelPath(p) || !services.ValidStoreSHA256(d) {
			return "", nil, ErrUnsafeModelArgument
		}
		pins[p] = strings.ToLower(d)
	}
	return revision, pins, nil
}

// refusePinnedPayloadWithoutStore refuses a MODEL_CACHE_PULL payload that pins
// a revision or sha256 when the engine has no configured model store
// (aceteam-ai/citadel-cli#2238): the default store's download path verifies
// nothing, so the pins would be silently ignored rather than honored.
func refusePinnedPayloadWithoutStore(payload map[string]string, engine string) error {
	revision, pins, err := storePullOptions(payload)
	if err != nil {
		return err
	}
	if revision == "" && len(pins) == 0 {
		return nil
	}
	return fmt.Errorf("the payload pins %s, but no model_store is configured for %s so the pin cannot be verified or honored; configure a model store for %s to use revision and sha256 pins",
		pinDescription(revision, len(pins)), engine, engine)
}

// checkDefaultCacheDirWritable refuses a pull into the Citadel-owned default
// store when that directory exists but this process cannot write it, which is
// what a container runtime leaves behind when it creates a missing bind source
// as root (citadel-cli#682). The refusal names the directory and the fix
// rather than letting the downloader fail with a bare permission error.
func checkDefaultCacheDirWritable(ctx JobContext, jobID, dir string) error {
	if err := services.CheckEngineCacheDirWritable(dir); err != nil {
		ctx.Log("error", "     - [Job %s] MODEL_CACHE_PULL refused: %v", jobID, err)
		return err
	}
	return nil
}

// engineCacheBaseFn resolves the ~/citadel-cache base the embedded compose files
// mount from. A seam so tests never create directories under the real home;
// "" skips the pre-create entirely.
var engineCacheBaseFn = defaultEngineCacheBase

func defaultEngineCacheBase() string {
	home, err := platform.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "citadel-cache")
}

// ensureDefaultEngineCacheDir creates an embedded engine's default cache
// directory before compose up, so the container runtime never creates it as
// root (citadel-cli#682). It does nothing when the manifest configures a
// model_store for the engine (that directory is mounted instead, and Citadel
// never creates an operator store). Best effort: a failure is logged and the
// start proceeds as it did before.
func ensureDefaultEngineCacheDir(ctx JobContext, manifestPath, engine string) {
	if _, custom := modelStoreConfigFromManifestFile(manifestPath).Roots[engine]; custom {
		return
	}
	if _, err := services.EnsureEngineCacheDir(engineCacheBaseFn(), engine); err != nil {
		ctx.Log("warn", "     - could not create the cache directory for %s before start: %v", engine, err)
	}
}

func pinDescription(revision string, pinCount int) string {
	if revision != "" && pinCount > 0 {
		return fmt.Sprintf("revision %q and %d sha256 pin(s)", revision, pinCount)
	}
	if revision != "" {
		return fmt.Sprintf("revision %q", revision)
	}
	return fmt.Sprintf("%d sha256 pin(s)", pinCount)
}

// storeCheck is the outcome of verifying a request list against a store.
type storeCheck struct {
	Present []services.StoreFile
	Missing []string
}

// checkStoreFiles locates and verifies each request: it must exist, match the
// requested size when one is known, and match its pinned sha256. A file the
// store cannot read safely (a symlink leaving the root, not a regular file) is
// an error, not "missing", so it is never overwritten or trusted.
//
// A request with neither a known size nor a pinned sha256 is "unverified" and
// counts as missing, except under a pinned revision, where the snapshot's commit
// identity is the verification.
func checkStoreFiles(ctx context.Context, store services.ModelStore, repo, revision string, reqs []storeRequest) (storeCheck, error) {
	var out storeCheck
	for _, r := range reqs {
		sf, err := store.LocateFile(repo, revision, r.Path)
		if err != nil {
			if errors.Is(err, services.ErrStoreFileNotFound) {
				out.Missing = append(out.Missing, r.Path)
				continue
			}
			return storeCheck{}, err
		}
		if r.SizeKnown && sf.Size != r.Size {
			out.Missing = append(out.Missing, fmt.Sprintf("%s (size %d, want %d)", r.Path, sf.Size, r.Size))
			continue
		}
		if !r.SizeKnown && r.SHA256 == "" && revision == "" {
			out.Missing = append(out.Missing, fmt.Sprintf("%s (unverified: no size or sha256 to check against)", r.Path))
			continue
		}
		if r.SHA256 != "" {
			if err := store.VerifySHA256(ctx, sf.Rel, r.SHA256); err != nil {
				if cerr := ctx.Err(); cerr != nil {
					return storeCheck{}, cerr
				}
				out.Missing = append(out.Missing, fmt.Sprintf("%s (%v)", r.Path, err))
				continue
			}
		}
		out.Present = append(out.Present, sf)
	}
	return out, nil
}

func summarizeMissing(missing []string) string {
	const max = 5
	if len(missing) <= max {
		return strings.Join(missing, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(missing[:max], ", "), len(missing)-max)
}

// gateModelStore decides what a MODEL_CACHE_PULL does for a configured
// (custom) store, before anything is downloaded:
//
//   - every request present and verified: handled, a no-op success; nothing is
//     written and no downloader is needed;
//   - something missing and the store is not owned: handled, a refusal; a store
//     Citadel does not own is never written;
//   - something missing in a pure Hugging Face hub layout: handled, a refusal
//     (download into a hub layout is not supported yet);
//   - something missing in an owned flat store: not handled; the caller's
//     download runs into the store root.
//
// unknown means the request list could not be derived (the repo tree was
// unreachable): nothing can be verified, so a read-only store refuses and an
// owned flat store proceeds to download -- unless the payload pins a revision
// or a sha256, which the default-branch download could not honor (citadel
// #2238): that refuses too.
//
// Verification strength under a pinned revision with no sha256 (#2238): a
// file that exists in snapshots/<commit> counts as verified by the snapshot's
// commit identity alone. That is only as honest as the store's local hub
// state: a commit-hash revision is the snapshot directory's own name, but a
// branch-name revision resolves through the store's refs/<name> file, which
// can be stale or simply wrong. Callers that need content verification pin a
// sha256.
func gateModelStore(ctx JobContext, jobID string, store services.ModelStore, repo, modelName string, payload map[string]string, reqs []storeRequest, unknown bool) (handled bool, out []byte, err error) {
	ctx.Log("info", "     - [Job %s] %s model store: %s", jobID, store.Engine, store.Describe())
	revision, pins, perr := storePullOptions(payload)
	if perr != nil {
		return true, nil, perr
	}
	if !unknown {
		known := map[string]bool{}
		for _, r := range reqs {
			known[r.Path] = true
		}
		for p := range pins {
			if !known[p] {
				return true, nil, fmt.Errorf("payload sha256 names %q, which is not among the requested files", p)
			}
		}
		for i := range reqs {
			reqs[i].SHA256 = pins[reqs[i].Path]
			if revision != "" {
				// The tree describes the default branch, not the pinned snapshot, so
				// its sizes do not apply; the snapshot's commit (and any sha256 pin)
				// is the verification.
				reqs[i].Size, reqs[i].SizeKnown = 0, false
			}
		}
	}

	refuseWrite := func(why string) (bool, []byte, error) {
		return true, nil, fmt.Errorf("%w: %s", ErrModelStoreReadOnly, why)
	}
	if unknown {
		if store.ReadOnly() {
			return refuseWrite(fmt.Sprintf("the requested files of %q could not be determined and %s is read-only (%s)", modelName, store.Root, store.ReadOnlyReason))
		}
		if store.Layout == services.StoreLayoutHFHub {
			return true, nil, fmt.Errorf("cannot download into the Hugging Face hub layout at %s yet", store.Root)
		}
		if revision != "" || len(pins) > 0 {
			what := pinDescription(revision, len(pins))
			return true, nil, fmt.Errorf("model store %s: the requested files of %q could not be determined (repo tree unreachable) and the payload pins %s; downloading the default branch would ignore the pin", store.Root, modelName, what)
		}
		return false, nil, nil
	}

	check, cerr := checkStoreFiles(ctx.Context(), store, repo, revision, reqs)
	if cerr != nil {
		return true, nil, fmt.Errorf("model store %s: %w", store.Root, cerr)
	}
	if len(check.Missing) == 0 {
		var total int64
		for _, f := range check.Present {
			total += f.Size
		}
		ctx.Log("info", "     - [Job %s] all %d requested file(s) already present and verified in %s; nothing to download", jobID, len(check.Present), store.Root)
		res, merr := json.Marshal(modelCachePullResult{
			Status:    "cached",
			ModelName: modelName,
			SizeBytes: total,
			Engine:    store.Engine,
			Message:   "already present in the configured model store; nothing downloaded",
		})
		return true, res, merr
	}
	if store.ReadOnly() {
		return refuseWrite(fmt.Sprintf("%s is read-only (%s) and is missing or has unverified: %s", store.Root, store.ReadOnlyReason, summarizeMissing(check.Missing)))
	}
	if store.Layout == services.StoreLayoutHFHub {
		return true, nil, fmt.Errorf("model store %s is a Hugging Face hub layout and is missing or has unverified: %s; downloading into a hub layout is not supported yet, populate it with `hf download --cache-dir` or point model_store at a flat GGUF directory", store.Root, summarizeMissing(check.Missing))
	}
	if revision != "" {
		return true, nil, fmt.Errorf("model store %s is missing or has unverified: %s; downloading a pinned revision into a model store is not supported yet", store.Root, summarizeMissing(check.Missing))
	}
	clilog.Writef("info", "model store %s: downloading %d missing file(s) into the store root", store.Root, len(check.Missing))
	return false, nil, nil
}

// llamaCppStoreRequests derives the files a llamacpp pull needs from the repo
// tree: every file the allow/ignore patterns include, with the tree's size.
func llamaCppStoreRequests(entries []hfTreeEntry, allow, ignore []string) []storeRequest {
	var reqs []storeRequest
	for _, e := range entries {
		if e.Type != "file" || !patternsInclude(e.Path, allow, ignore) {
			continue
		}
		reqs = append(reqs, storeRequest{Path: e.Path, Size: e.fileSize(), SizeKnown: true})
	}
	return reqs
}

// configuredModelStore reports the manifest's model_store entry for an engine.
func (h *ServiceHandler) configuredModelStore(engine string) (string, bool) {
	cfg := modelStoreConfigFromManifestFile(filepath.Join(h.ConfigDir, "citadel.yaml"))
	root, ok := cfg.Roots[engine]
	return root, ok
}
