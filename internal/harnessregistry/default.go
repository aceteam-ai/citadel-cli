package harnessregistry

import (
	_ "embed"
	"fmt"
)

//go:embed registry.json
var embeddedRegistry []byte

//go:embed registry.schema.json
var embeddedSchema []byte

// EmbeddedJSON returns a copy of the embedded registry document.
func EmbeddedJSON() []byte { return append([]byte(nil), embeddedRegistry...) }

// SchemaJSON returns a copy of the embedded JSON Schema for the document.
func SchemaJSON() []byte { return append([]byte(nil), embeddedSchema...) }

// Default decodes the registry compiled into the binary. Every call returns a
// fresh copy, so a caller that edits it cannot change what another caller sees.
// The embedded file is validated by tests, so an error here means a broken build.
func Default() (*Registry, error) {
	r, err := Parse(embeddedRegistry)
	if err != nil {
		return nil, fmt.Errorf("embedded harness registry: %w", err)
	}
	return r, nil
}
