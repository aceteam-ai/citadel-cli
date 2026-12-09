package docparse

import (
	"fmt"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// ResolveEngine decides which installed document_parse engine serves a request,
// in this order:
//
//  1. the engine the request names;
//  2. the node's default engine;
//  3. the only installed engine.
//
// An engine named by the request or set as the node default must be a registry
// document_parse engine and must be installed. A stale default is an error, not
// a reason to fall through: silently switching parsers would change the output
// format and quality a caller gets without any sign of it. With several
// installed engines, no default and no request engine, it is an error too
// (ErrEngineRequired). The result is always a member of installed.
//
// installed is the caller's view of what this node has; ResolveEngine decides
// nothing about how that is determined.
func ResolveEngine(reg *engine.Registry, requested, nodeDefault string, installed []string) (string, error) {
	if reg == nil {
		reg = engine.Default()
	}
	has := make(map[string]bool, len(installed))
	for _, n := range installed {
		has[n] = true
	}
	check := func(name string) error {
		e, ok := reg.Lookup(name)
		if !ok || e.Spec().Role != engine.RoleDocumentParse {
			return fmt.Errorf("%w: %q", ErrUnknownEngine, name)
		}
		return nil
	}
	if requested != "" {
		if err := check(requested); err != nil {
			return "", err
		}
		if !has[requested] {
			return "", fmt.Errorf("%w: %q", ErrEngineNotInstalled, requested)
		}
		return requested, nil
	}
	if nodeDefault != "" {
		if err := check(nodeDefault); err != nil {
			return "", err
		}
		if !has[nodeDefault] {
			return "", fmt.Errorf("%w: %q", ErrDefaultNotInstalled, nodeDefault)
		}
		return nodeDefault, nil
	}
	switch len(has) {
	case 0:
		return "", ErrNoBackend
	case 1:
		for n := range has {
			return n, nil
		}
	}
	return "", ErrEngineRequired
}
