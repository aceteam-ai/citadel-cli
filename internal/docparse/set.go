package docparse

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// Backend is one document-parse engine's adapter into the contract. Adding a
// third engine is a registry entry, an image and a Backend.
type Backend interface {
	// Engine is the engine's registry name.
	Engine() string
	// Accepts reports whether the backend can parse this normalized content
	// type.
	Accepts(contentType string) bool
	// Parse parses one page. It must honor ctx and the package bounds.
	Parse(ctx context.Context, req Request) (*Response, error)
}

// Set holds the Backends installed on this node and routes a Request to one.
type Set struct {
	reg *engine.Registry

	mu       sync.RWMutex
	backends map[string]Backend
}

// NewSet returns an empty Set that validates engine names against reg
// (engine.Default() when nil).
func NewSet(reg *engine.Registry) *Set {
	if reg == nil {
		reg = engine.Default()
	}
	return &Set{reg: reg, backends: map[string]Backend{}}
}

// Register adds a backend. Its engine must be in the registry with
// RoleDocumentParse, and may be registered once.
func (s *Set) Register(b Backend) error {
	name := b.Engine()
	if err := s.checkEngine(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.backends[name]; dup {
		return fmt.Errorf("docparse: backend for %q already registered", name)
	}
	s.backends[name] = b
	return nil
}

// Engines returns the registered engine names, sorted.
func (s *Set) Engines() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.backends))
	for n := range s.backends {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (s *Set) checkEngine(name string) error {
	e, ok := s.reg.Lookup(name)
	if !ok || e.Spec().Role != engine.RoleDocumentParse {
		return fmt.Errorf("%w: %q", ErrUnknownEngine, name)
	}
	return nil
}

// resolve picks the backend for a request.
func (s *Set) resolve(name string) (Backend, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if name != "" {
		if err := s.checkEngine(name); err != nil {
			return nil, err
		}
		b, ok := s.backends[name]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrEngineNotInstalled, name)
		}
		return b, nil
	}
	switch len(s.backends) {
	case 0:
		return nil, ErrNoBackend
	case 1:
		for _, b := range s.backends {
			return b, nil
		}
	}
	return nil, ErrEngineRequired
}

// Parse validates the request, routes it, runs the backend under a deadline
// and checks the result against the output bounds.
func (s *Set) Parse(ctx context.Context, req Request) (*Response, error) {
	ct, err := req.Validate()
	if err != nil {
		return nil, err
	}
	b, err := s.resolve(req.Engine)
	if err != nil {
		return nil, err
	}
	if !b.Accepts(ct) {
		return nil, fmt.Errorf("%w: %s does not accept %s", ErrUnsupportedContentType, b.Engine(), ct)
	}
	ctx, cancel := withDefaultDeadline(ctx)
	defer cancel()
	resp, err := b.Parse(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// withDefaultDeadline applies DefaultTimeout when ctx has no deadline.
func withDefaultDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, DefaultTimeout)
}

// checkResponse enforces the output bounds on whatever a backend returned.
func checkResponse(r *Response) error {
	if r == nil {
		return fmt.Errorf("%w: nil response", ErrBadUpstream)
	}
	if len(r.Markdown) > MaxOutputBytes {
		return fmt.Errorf("%w: markdown %d bytes", ErrOutputTooLarge, len(r.Markdown))
	}
	if len(r.Blocks) > MaxBlocks {
		return fmt.Errorf("%w: %d blocks", ErrOutputTooLarge, len(r.Blocks))
	}
	total := 0
	for _, b := range r.Blocks {
		total += len(b.Text)
	}
	if total > MaxOutputBytes {
		return fmt.Errorf("%w: block text %d bytes", ErrOutputTooLarge, total)
	}
	return nil
}
