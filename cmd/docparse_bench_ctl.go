// cmd/docparse_bench_ctl.go
//
// The production engine controller behind `citadel docparse bench` managed mode.
package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	docbench "github.com/aceteam-ai/citadel-cli/internal/docparse/bench"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// docparseBenchController is the production docbench.Controller. Engines are
// started and stopped through the swap controller, which is the node's own
// start path behind model hotswap (a SERVICE_START job carrying the service and
// model), so the harness runs the same compose file, env and start code a node
// does. It reads engine state and image facts through the container runtime
// seam and puts back what a start changes on the node: the engine's persisted
// model selection and its boot-time stop marker.
type docparseBenchController struct {
	configDir string
	swap      *swapController
	rt        catalog.ContainerRuntime
	logf      func(string, ...any)

	mu    sync.Mutex
	saved map[string]savedEngineState
}

// savedEngineState is what an engine's node state was before the first start.
type savedEngineState struct {
	// The persisted model selection in the sibling env file (restricted-model
	// engines only; envKey is empty otherwise).
	envPath, envKey, envValue string
	envHad                    bool
	// inManifest and stopped are the manifest entry's state: SERVICE_START adds a
	// missing entry and clears a stop marker, so the next boot would start the
	// engine unless the marker is put back.
	inManifest, stopped bool
}

func newDocparseBenchController(configDir string, pinned []string, logf func(string, ...any)) *docparseBenchController {
	return &docparseBenchController{
		configDir: configDir,
		swap:      newSwapController(configDir, "", pinned, logf),
		rt:        catalog.SelectContainerRuntime(),
		logf:      logf,
		saved:     map[string]savedEngineState{},
	}
}

func (c *docparseBenchController) composePath(name string) string {
	return filepath.Join(c.configDir, "services", name+".yml")
}

// Running reports whether the engine is serving or its container is up (a
// container still loading its model does not answer the engine probe yet).
func (c *docparseBenchController) Running(ctx context.Context, name string) bool {
	if c.swap.Resident(ctx, name) {
		return true
	}
	out, err := c.rt.EngineCommandContext(ctx, "inspect", "-f", "{{.State.Running}}", embeddedContainerName(name)).Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// Start records the engine's node state, then starts it.
func (c *docparseBenchController) Start(ctx context.Context, name, model string) error {
	c.snapshotNodeState(name)
	return c.swap.Start(ctx, name, model)
}

func (c *docparseBenchController) Stop(name string) error { return c.swap.StopNonDurable(name) }

func (c *docparseBenchController) ServedModels(ctx context.Context, name string) ([]string, bool) {
	for _, e := range status.DiscoverLocalEngines(ctx) {
		if e.Name == name {
			return e.Models, true
		}
	}
	return nil, false
}

func (c *docparseBenchController) snapshotNodeState(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, done := c.saved[name]; done {
		return
	}
	var st savedEngineState
	if vars := status.EngineModelEnvVars(name); len(vars) > 0 && engine.AllowedModels(name) != nil {
		st.envPath = compose.SiblingEnvPath(c.composePath(name))
		st.envKey = vars[0]
		st.envValue, st.envHad = compose.ReadEnvVar(st.envPath, st.envKey)
	}
	if m, err := readManifestAt(c.configDir); err == nil {
		for _, s := range m.Services {
			if s.Name == name {
				st.inManifest, st.stopped = true, s.DesiredStatus == "stopped"
			}
		}
	}
	c.saved[name] = st
}

// Restore puts node state back for every engine the harness started, except
// keep (left running on purpose, so its config still matches its container):
//
//   - The model selection a start persisted returns to what it was; an absent
//     selection is restored as the registry default, which is what absent means
//     to the compose file.
//   - SERVICE_START adds a missing manifest entry and clears a stop marker. An
//     engine that was absent or marked stopped before is marked stopped again, so
//     the next worker boot does not start an engine the harness introduced. (Its
//     compose file stays, so the node still counts it as installed.)
func (c *docparseBenchController) Restore(keep string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for name, st := range c.saved {
		if name == keep {
			continue
		}
		if st.envKey != "" {
			want := st.envValue
			if !st.envHad {
				if e, ok := engine.Default().Lookup(name); ok && e.Spec().DefaultModel != nil {
					want = *e.Spec().DefaultModel
				} else {
					want = ""
				}
			}
			if _, err := os.Stat(st.envPath); err == nil && want != "" {
				if cur, present := compose.ReadEnvVar(st.envPath, st.envKey); !present || cur != want {
					if err := compose.UpsertEnvVar(st.envPath, st.envKey, want); err != nil {
						errs = append(errs, err)
					} else {
						c.logf("restored %s=%s in %s", st.envKey, want, st.envPath)
					}
				}
			}
		}
		if (!st.inManifest || st.stopped) && c.manifestHas(name) {
			if err := setServiceDesiredStatus(c.configDir, name, "stopped"); err != nil {
				errs = append(errs, fmt.Errorf("mark %s stopped: %w", name, err))
			} else {
				c.logf("marked %s stopped so the next boot does not start it", name)
			}
		}
		delete(c.saved, name)
	}
	return errors.Join(errs...)
}

func (c *docparseBenchController) manifestHas(name string) bool {
	m, err := readManifestAt(c.configDir)
	if err != nil {
		return false
	}
	for _, s := range m.Services {
		if s.Name == name {
			return true
		}
	}
	return false
}

// Image reads the engine's image facts. Nothing is inferred: a digest is
// reported only with the source that established it.
func (c *docparseBenchController) Image(ctx context.Context, name string) docbench.ImageFacts {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run := func(args ...string) (string, error) {
		out, err := c.rt.EngineCommandContext(ctx, args...).Output()
		return strings.TrimSpace(string(out)), err
	}
	var ref string
	if data, err := os.ReadFile(c.composePath(name)); err == nil {
		ref = composeImageRef(string(data))
	}
	container := embeddedContainerName(name)
	facts := imageFactsFromRuntime(ref, container, run)
	if v, err := run("exec", container, "python3", "-c", "import transformers; print(transformers.__version__)"); err == nil && transformersVersionRE.MatchString(v) {
		facts.TransformersVersion = v
	}
	return facts
}

var transformersVersionRE = regexp.MustCompile(`^[0-9][0-9A-Za-z.+-]{0,39}$`)

// composeImageRef returns the first `image:` value of a compose file.
func composeImageRef(composeYAML string) string {
	for _, line := range strings.Split(composeYAML, "\n") {
		t := strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(t, "image:"); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

// imageFactsFromRuntime assembles image facts from the configured reference and
// the running container. run executes one engine-CLI invocation and returns its
// trimmed stdout; it is the seam a test replaces.
func imageFactsFromRuntime(ref, container string, run func(args ...string) (string, error)) docbench.ImageFacts {
	facts := docbench.ImageFacts{Ref: ref, DigestSource: docbench.DigestUnknown}
	if _, d, ok := strings.Cut(ref, "@"); ok && strings.HasPrefix(d, "sha256:") {
		facts.Digest, facts.DigestSource = d, docbench.DigestFromComposePin
	}
	id, err := run("inspect", "-f", "{{.Image}}", container)
	if err != nil || id == "" {
		return facts
	}
	facts.ImageID = id
	raw, err := run("image", "inspect", "-f", "{{json .RepoDigests}}", id)
	if err != nil {
		return facts
	}
	var digests []string
	if json.Unmarshal([]byte(raw), &digests) != nil {
		return facts
	}
	if d := pickRepoDigest(ref, digests); d != "" {
		facts.Digest, facts.DigestSource = d, docbench.DigestFromInspect
	}
	return facts
}

// pickRepoDigest chooses the digest in repoDigests ("repo@sha256:...") that
// belongs to ref's repository (any one when ref names none). It returns "" when
// that is not exactly one digest, rather than guess.
func pickRepoDigest(ref string, repoDigests []string) string {
	repo := ref
	if i := strings.Index(repo, "@"); i >= 0 {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	var match []string
	for _, rd := range repoDigests {
		r, d, ok := strings.Cut(rd, "@")
		if !ok || !strings.HasPrefix(d, "sha256:") {
			continue
		}
		if repo == "" || r == repo || strings.TrimPrefix(r, "docker.io/") == strings.TrimPrefix(repo, "docker.io/") {
			match = append(match, d)
		}
	}
	if len(match) == 1 {
		return match[0]
	}
	return ""
}

var _ docbench.Controller = (*docparseBenchController)(nil)
