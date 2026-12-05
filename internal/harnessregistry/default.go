package harnessregistry

import (
	_ "embed"
	"fmt"
	"sync"
)

//go:embed registry.json
var embeddedRegistry []byte

//go:embed registry.schema.json
var embeddedSchema []byte

// EmbeddedJSON returns a copy of the embedded registry document.
func EmbeddedJSON() []byte { return append([]byte(nil), embeddedRegistry...) }

// SchemaJSON returns a copy of the embedded JSON Schema for the document.
func SchemaJSON() []byte { return append([]byte(nil), embeddedSchema...) }

var (
	defaultOnce sync.Once
	defaultReg  *Registry
	defaultErr  error
)

// Default returns the registry compiled into the binary. The embedded file is
// validated by tests, so an error here means a broken build.
func Default() (*Registry, error) {
	defaultOnce.Do(func() {
		defaultReg, defaultErr = Parse(embeddedRegistry)
		if defaultErr != nil {
			defaultErr = fmt.Errorf("embedded harness registry: %w", defaultErr)
		}
	})
	return defaultReg, defaultErr
}
