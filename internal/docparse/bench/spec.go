package bench

import (
	"fmt"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/docparse"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// Spec names one thing to benchmark: a document_parse engine and the model it
// serves. Two sizes of one engine are two Specs.
type Spec struct {
	// Engine is the registry name.
	Engine string
	// Model is the full model id the engine is asked to serve.
	Model string
}

// String is the form ParseSpec reads back: engine:model.
func (s Spec) String() string { return s.Engine + ":" + s.Model }

// DefaultSpecs is the comparison the harness was written for.
func DefaultSpecs() []Spec {
	return []Spec{
		{Engine: docparse.UnlimitedOCREngine, Model: defaultModel(docparse.UnlimitedOCREngine)},
		{Engine: docparse.GraniteDoclingEngine, Model: engine.GraniteDoclingModel2B},
		{Engine: docparse.GraniteDoclingEngine, Model: engine.GraniteDoclingModel500M},
	}
}

func defaultModel(name string) string {
	if e, ok := engine.Default().Lookup(name); ok && e.Spec().DefaultModel != nil {
		return *e.Spec().DefaultModel
	}
	return ""
}

// ParseSpec reads "engine" or "engine:model". The engine must be a registry
// document_parse engine. The model is resolved the way the node resolves it:
// an engine with a model allowlist takes a short size ("2b", "500m") or a full
// id from that list; any other engine serves the model its install carries, so
// naming one is refused rather than guessed at. No model means the engine's
// registry default.
func ParseSpec(s string) (Spec, error) {
	name, model, _ := strings.Cut(strings.TrimSpace(s), ":")
	if name == "" {
		return Spec{}, fmt.Errorf("empty engine in %q", s)
	}
	e, ok := engine.Default().Lookup(name)
	if !ok || e.Spec().Role != engine.RoleDocumentParse {
		return Spec{}, fmt.Errorf("%q is not a document_parse engine", name)
	}
	if model == "" {
		def := defaultModel(name)
		if def == "" {
			return Spec{}, fmt.Errorf("%s has no default model", name)
		}
		return Spec{Engine: name, Model: def}, nil
	}
	full, ok := engine.ResolveModel(name, model)
	if !ok {
		if allowed := engine.AllowedModels(name); allowed != nil {
			return Spec{}, fmt.Errorf("%q is not a %s model (use 2b, 500m or one of: %s)", model, name, strings.Join(allowed, ", "))
		}
		return Spec{}, fmt.Errorf("%s serves the model its install carries; do not name one (%q)", name, model)
	}
	return Spec{Engine: name, Model: full}, nil
}

// ParseSpecs parses a list, refusing a duplicate.
func ParseSpecs(list []string) ([]Spec, error) {
	var out []Spec
	seen := map[Spec]bool{}
	for _, s := range list {
		sp, err := ParseSpec(s)
		if err != nil {
			return nil, err
		}
		if seen[sp] {
			return nil, fmt.Errorf("%s listed twice", sp)
		}
		seen[sp] = true
		out = append(out, sp)
	}
	return out, nil
}
