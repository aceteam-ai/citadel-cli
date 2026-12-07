package cmd

import (
	"context"
	"encoding/json"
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
// seam and puts back the one thing a start persists: the engine's model
// selection in its sibling env file.
type docparseBenchController struct {
	configDir string
	swap      *swapController
	rt        catalog.ContainerRuntime
	logf      func(string, ...any)

	mu    sync.Mutex
	saved map[string]savedModelEnv
}

// savedModelEnv is an engine's persisted model selection before the first start.
type savedModelEnv struct {
	path, key, value string
	had              bool
}

func newDocparseBenchController(configDir string, logf func(string, ...any)) *docparseBenchController {
	return &docparseBenchController{
		configDir: configDir,
		swap:      newSwapController(configDir, "", nil, logf),
		rt:        catalog.SelectContainerRuntime(),
		logf:      logf,
		saved:     map[string]savedModelEnv{},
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

// Start records the engine's persisted model selection, then starts it.
func (c *docparseBenchController) Start(ctx context.Context, name, model string) error {
	c.snapshotModelEnv(name)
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

func (c *docparseBenchController) snapshotModelEnv(name string) {
	vars := status.EngineModelEnvVars(name)
	if len(vars) == 0 || engine.AllowedModels(name) == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, done := c.saved[name]; done {
		return
	}
	path := compose.SiblingEnvPath(c.composePath(name))
	v, had := compose.ReadEnvVar(path, vars[0])
	c.saved[name] = savedModelEnv{path: path, key: vars[0], value: v, had: had}
}

// Restore puts each engine's persisted model selection back. A selection that
// was absent is restored as the registry default, which is what an absent one
// means to the compose file.
func (c *docparseBenchController) Restore() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var firstErr error
	for name, s := range c.saved {
		want := s.value
		if !s.had {
			if e, ok := engine.Default().Lookup(name); ok && e.Spec().DefaultModel != nil {
				want = *e.Spec().DefaultModel
			} else {
				continue
			}
		}
		if _, err := os.Stat(s.path); err != nil {
			continue
		}
		if cur, present := compose.ReadEnvVar(s.path, s.key); present && cur == want {
			continue
		}
		if err := compose.UpsertEnvVar(s.path, s.key, want); err != nil && firstErr == nil {
			firstErr = err
		} else if err == nil {
			c.logf("restored %s=%s in %s", s.key, want, s.path)
		}
		delete(c.saved, name)
	}
	return firstErr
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
