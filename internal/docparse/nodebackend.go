package docparse

import (
	"fmt"
	"net/http"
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

// LoopbackBackend builds the adapter for engineName against an engine that is
// already running on a loopback port of this machine, for a caller that did not
// start it and cannot assume its port (the benchmark's --base-url). The rules
// are NodeBackend's with the port left free: baseURL must be http://<loopback IP
// literal>:<port> with nothing else, the client has no proxy, dials only
// loopback addresses (checked at connect time, after resolution) and refuses
// redirects. model empty means the engine's registry default.
func LoopbackBackend(engineName, model, baseURL string) (Backend, error) {
	if _, ok := nodeBackends[engineName]; !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownEngine, engineName)
	}
	base, err := loopbackBaseURL(engineName, baseURL, 0)
	if err != nil {
		return nil, err
	}
	switch engineName {
	case UnlimitedOCREngine:
		return NewUnlimitedOCR(UnlimitedOCRConfig{Model: model, BaseURL: base, HTTPClient: nodeClient()})
	case GraniteDoclingEngine:
		return NewGraniteDocling(GraniteDoclingConfig{Model: model, BaseURL: base, HTTPClient: nodeClient()})
	}
	return nil, fmt.Errorf("%w: %q has no loopback adapter", ErrUnknownEngine, engineName)
}

// LoopbackBaseURL validates and normalizes a loopback engine address with the
// same rules as LoopbackBackend, for a caller that probes the engine itself.
func LoopbackBaseURL(engineName, baseURL string) (string, error) {
	return loopbackBaseURL(engineName, baseURL, 0)
}

// LoopbackClient returns an HTTP client that dials only loopback addresses, uses
// no proxy and refuses redirects.
func LoopbackClient() *http.Client { return nodeClient() }

// NodeEngines returns the engines NodeBackend can build, sorted.
func NodeEngines() []string {
	out := make([]string, 0, len(nodeBackends))
	for n := range nodeBackends {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
