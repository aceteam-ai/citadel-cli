package docparse

import (
	"fmt"
	"sort"
)

// nodeBackends builds the backend for each document_parse engine this node can
// run. The adapter files fill it in init. A new engine's adapter registers here
// beside its registry entry; TestEveryDocumentParseEngineHasANodeBackend fails
// until it does.
var nodeBackends = map[string]func(model string) (Backend, error){}

func init() {
	nodeBackends[UnlimitedOCREngine] = func(model string) (Backend, error) {
		return NewUnlimitedOCR(UnlimitedOCRConfig{Model: model, Node: true})
	}
	nodeBackends[GraniteDoclingEngine] = func(model string) (Backend, error) {
		return NewGraniteDocling(GraniteDoclingConfig{Model: model, Node: true})
	}
}

// NodeBackend builds the adapter for engineName as installed on this node. It
// dials only the engine's own loopback port, through a client with no proxy that
// refuses redirects (see resolveEndpoint). model is the served model id; empty
// means the engine's registry default. Both arguments come from node state (the
// registry, the installed model), never from a request.
func NodeBackend(engineName, model string) (Backend, error) {
	build, ok := nodeBackends[engineName]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownEngine, engineName)
	}
	return build(model)
}

// NodeEngines returns the engines NodeBackend can build, sorted.
func NodeEngines() []string {
	out := make([]string, 0, len(nodeBackends))
	for n := range nodeBackends {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
