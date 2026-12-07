package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/docparse"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// Provenance sources for an image digest. The harness never infers a digest: it
// records where each one came from, or that it has none.
const (
	// DigestFromInspect: read from the running container's image through the
	// container runtime.
	DigestFromInspect = "container_inspect"
	// DigestFromComposePin: the compose file the engine was started from pins the
	// image by digest. It is what was asked for, not proof of what ran.
	DigestFromComposePin = "compose_pin"
	// DigestDeclared: the operator named the image on the command line; unverified.
	DigestDeclared = "operator_declared"
	// DigestUnknown: nothing established a digest.
	DigestUnknown = "unknown"
)

// ImageFacts says what image an engine ran from.
type ImageFacts struct {
	// Ref is the image reference as configured (compose file or operator).
	Ref string `json:"ref,omitempty"`
	// Digest is "sha256:<hex>" or empty.
	Digest       string `json:"digest,omitempty"`
	DigestSource string `json:"digest_source"`
	// ImageID is the runtime's local image id, when inspect gave one.
	ImageID string `json:"image_id,omitempty"`
	// TransformersVersion is the transformers package version inside the image,
	// when it could be read.
	TransformersVersion string `json:"transformers_version,omitempty"`
}

// Prepared is an engine made ready for a Spec.
type Prepared struct {
	Backend docparse.Backend
	Image   ImageFacts
	// ServedModels are the model ids the engine reported on /v1/models.
	ServedModels []string
	// ServedModel is the model the requests are sent with, which is the Spec's
	// model unless the engine does not restrict models and serves another one.
	ServedModel string
	// Managed says the harness started the engine; StartSeconds is how long that
	// took from the start request to the engine answering with the model.
	Managed      bool
	StartSeconds float64
	// BaseURL is where the engine answered, for the log.
	BaseURL string
}

// Target makes an engine ready for a Spec and cleans up after it.
type Target interface {
	// Quiesce brings the machine to the state a measurement of spec should start
	// from (for a managed target: no benchmarked engine running). It runs before
	// the VRAM baseline is read, so the baseline is the idle card.
	Quiesce(ctx context.Context, spec Spec) error
	// Prepare makes the engine for spec resident and ready, or returns why not.
	Prepare(ctx context.Context, spec Spec) (*Prepared, error)
	// Release is called once after spec's pages, whether or not they ran. last is
	// true only for the final Spec of a run that is ending normally.
	Release(ctx context.Context, spec Spec, last bool) error
	// Finish is called exactly once when the run ends, however it ends, to put
	// back anything the run changed.
	Finish(ctx context.Context) error
}

// resolveServed decides which model id requests are sent with, from what the
// engine reports. An engine with a model allowlist (granite-docling) must serve
// exactly the Spec's model: a different size is a different result, so a
// mismatch is an error, not a substitution. Any other engine takes the one model
// it reports.
func resolveServed(spec Spec, served []string) (string, error) {
	if len(served) == 0 {
		return "", errors.New("the engine reported no served model")
	}
	if slices.Contains(served, spec.Model) {
		return spec.Model, nil
	}
	if engine.AllowedModels(spec.Engine) != nil {
		return "", fmt.Errorf("%s is serving %s, not the requested %s", spec.Engine, strings.Join(served, ", "), spec.Model)
	}
	if len(served) == 1 {
		return served[0], nil
	}
	return "", fmt.Errorf("%s serves several models (%s) and none is %s", spec.Engine, strings.Join(served, ", "), spec.Model)
}

// ---------------------------------------------------------------------------
// URLTarget: an engine that is already running on a loopback port.
// ---------------------------------------------------------------------------

// URLTarget benchmarks one already-running engine at a loopback address. The
// harness does not start, stop or restart it, so it cannot establish the image
// or a clean VRAM baseline: ImageRef is whatever the operator declares.
type URLTarget struct {
	BaseURL string
	// ImageRef is the operator's statement of the image; recorded as declared.
	ImageRef string
	// Build builds the adapter; default docparse.LoopbackBackend. The seam exists
	// so a test can substitute an adapter.
	Build func(engineName, model, baseURL string) (docparse.Backend, error)
	// Client probes /v1/models; default docparse.LoopbackClient().
	Client *http.Client
}

// Prepare implements Target.
func (t *URLTarget) Prepare(ctx context.Context, spec Spec) (*Prepared, error) {
	base, err := docparse.LoopbackBaseURL(spec.Engine, t.BaseURL)
	if err != nil {
		return nil, err
	}
	client := t.Client
	if client == nil {
		client = docparse.LoopbackClient()
	}
	served, err := ServedModels(ctx, client, base)
	if err != nil {
		return nil, fmt.Errorf("the engine at %s did not answer /v1/models: %w", base, err)
	}
	model, err := resolveServed(spec, served)
	if err != nil {
		return nil, err
	}
	build := t.Build
	if build == nil {
		build = docparse.LoopbackBackend
	}
	b, err := build(spec.Engine, model, base)
	if err != nil {
		return nil, err
	}
	img := ImageFacts{DigestSource: DigestUnknown}
	if t.ImageRef != "" {
		if err := checkImageRef(t.ImageRef); err != nil {
			return nil, err
		}
		img.Ref = t.ImageRef
		img.DigestSource = DigestDeclared
		if _, d, ok := strings.Cut(t.ImageRef, "@"); ok && strings.HasPrefix(d, "sha256:") {
			img.Digest = d
		}
	}
	return &Prepared{Backend: b, Image: img, ServedModels: served, ServedModel: model, BaseURL: base}, nil
}

// checkImageRef keeps an operator-declared image reference to one printable
// token, since it is echoed into the report.
func checkImageRef(ref string) error {
	if len(ref) > 300 {
		return errors.New("image reference is too long")
	}
	for _, r := range ref {
		if r <= ' ' || r == 0x7f {
			return errors.New("image reference must be one token with no spaces or control characters")
		}
	}
	return nil
}

// Quiesce implements Target: nothing to change.
func (t *URLTarget) Quiesce(context.Context, Spec) error { return nil }

// Release implements Target: nothing was started, nothing is stopped.
func (t *URLTarget) Release(context.Context, Spec, bool) error { return nil }

// Finish implements Target.
func (t *URLTarget) Finish(context.Context) error { return nil }

// ServedModels reads the model ids an OpenAI-compatible engine lists on
// /v1/models.
func ServedModels(ctx context.Context, client *http.Client, base string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errors.New("not an OpenAI-style model list")
	}
	var ids []string
	for _, d := range parsed.Data {
		if d.ID != "" {
			ids = append(ids, d.ID)
		}
	}
	return ids, nil
}

// ---------------------------------------------------------------------------
// ManagedTarget: the harness starts the engine the way the node does.
// ---------------------------------------------------------------------------

// Controller is the managed target's whole reach into the machine. cmd wires it
// to the node's own start path (the swap controller behind model hotswap), so
// the harness runs the same compose file, env and start code a node does and
// writes no compose calls of its own.
type Controller interface {
	// Running reports whether the engine's container is up.
	Running(ctx context.Context, engineName string) bool
	// Start starts the engine serving model and returns when the start request
	// completes. The engine may still be loading.
	Start(ctx context.Context, engineName, model string) error
	// Stop stops the engine without recording a durable stop intent.
	Stop(engineName string) error
	// ServedModels returns what the running engine reports; ok is false while it
	// is not answering.
	ServedModels(ctx context.Context, engineName string) (models []string, ok bool)
	// Image reads the image facts of the running engine, best effort: a failed
	// read yields a digest source of unknown, never an error.
	Image(ctx context.Context, engineName string) ImageFacts
	// Restore puts back what the harness changed in node config: the persisted
	// model selection and the boot-time stop marker. keep names an engine left
	// running on purpose, whose selection is left as the start set it (or ""), so
	// the node's config still matches the container.
	Restore(keep string) error
}

// ManagedTarget starts each Spec's engine through a Controller, one at a time.
// Before every Spec (Quiesce, ahead of the VRAM baseline) it stops any
// benchmarked engine that is running, so each measurement begins from a cold,
// otherwise idle engine and the baseline is the idle card. Every engine is
// stopped when its Spec is done and not restarted afterwards.
type ManagedTarget struct {
	Ctl Controller
	// Engines are the distinct engines of the run: all are stopped before a start.
	Engines []string
	// StartTimeout bounds start plus waiting for the model to be served.
	StartTimeout time.Duration
	// PollInterval is the readiness poll; default 2s.
	PollInterval time.Duration
	// KeepRunning leaves the last Spec's engine running.
	KeepRunning bool
	// Build builds the adapter for the engine; default docparse.NodeBackend,
	// which dials only the engine's own loopback port.
	Build func(engineName, model string) (docparse.Backend, error)
	// Now is the clock for StartSeconds; default time.Now.
	Now func() time.Time
	// Sleep waits between polls; default time.Sleep honoring ctx.
	Sleep func(ctx context.Context, d time.Duration)
	// Log receives progress lines.
	Log func(format string, args ...any)

	kept string // engine Release left running (KeepRunning)
}

func (t *ManagedTarget) logf(format string, args ...any) {
	if t.Log != nil {
		t.Log(format, args...)
	}
}

// Quiesce implements Target: stop every benchmarked engine that is running.
func (t *ManagedTarget) Quiesce(ctx context.Context, _ Spec) error {
	for _, name := range t.Engines {
		if t.Ctl.Running(ctx, name) {
			t.logf("stopping %s before the next measurement", name)
			if err := t.Ctl.Stop(name); err != nil {
				return fmt.Errorf("stop %s: %w", name, err)
			}
		}
	}
	return nil
}

// Prepare implements Target.
func (t *ManagedTarget) Prepare(ctx context.Context, spec Spec) (*Prepared, error) {
	now := t.Now
	if now == nil {
		now = time.Now
	}
	timeout := t.StartTimeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	began := now()
	t.logf("starting %s serving %s", spec.Engine, spec.Model)
	if err := t.Ctl.Start(sctx, spec.Engine, spec.Model); err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Engine, err)
	}
	poll := t.PollInterval
	if poll <= 0 {
		poll = 2 * time.Second
	}
	sleep := t.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	var served []string
	for {
		if models, ok := t.Ctl.ServedModels(sctx, spec.Engine); ok && len(models) > 0 {
			served = models
			break
		}
		if sctx.Err() != nil {
			return nil, fmt.Errorf("%s did not start serving within %s", spec.Engine, timeout)
		}
		sleep(sctx, poll)
	}
	startSeconds := now().Sub(began).Seconds()
	model, err := resolveServed(spec, served)
	if err != nil {
		return nil, err
	}
	build := t.Build
	if build == nil {
		build = docparse.NodeBackend
	}
	b, err := build(spec.Engine, model)
	if err != nil {
		return nil, err
	}
	return &Prepared{
		Backend: b, Image: t.Ctl.Image(ctx, spec.Engine),
		ServedModels: served, ServedModel: model,
		Managed: true, StartSeconds: round3(startSeconds),
	}, nil
}

// Release implements Target: stop the engine this Spec started, unless
// KeepRunning and this is the last Spec of a normal run.
func (t *ManagedTarget) Release(ctx context.Context, spec Spec, last bool) error {
	if last && t.KeepRunning {
		t.kept = spec.Engine
		return nil
	}
	if t.Ctl.Running(ctx, spec.Engine) {
		if err := t.Ctl.Stop(spec.Engine); err != nil {
			return fmt.Errorf("stop %s: %w", spec.Engine, err)
		}
	}
	return nil
}

// Finish implements Target: restore node config.
func (t *ManagedTarget) Finish(context.Context) error {
	if err := t.Ctl.Restore(t.kept); err != nil {
		return fmt.Errorf("restore node config: %w", err)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
