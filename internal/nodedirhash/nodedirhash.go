// Package nodedirhash derives the deterministic identifier citadel uses to
// scope a compose project and the containers it starts to a --node-dir
// override.
//
// It is a leaf package (no citadel imports) so callers that must not pull in
// the services package -- directly or through internal/compose -- can still
// derive the identical hash. A second implementation that drifts from this one
// silently reintroduces the container-name collision the override scoping
// exists to prevent; do not copy it elsewhere. internal/compose.NodeDirHash
// delegates here for the callers that already depend on that package.
package nodedirhash

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// NodeDirHash returns a deterministic 12-hex-char identifier for an override
// directory: sha256 of the absolute, cleaned path, truncated to 12 hex chars.
// This is the EXACT derivation cmd/nodedir.go's composeProjectOverride uses for
// the compose "-p" project name (as "citadel-nodedir-"+NodeDirHash(dir)).
//
// Returns "" for an empty/whitespace-only dir (the "no override" case); callers
// use that as the "apply no namespacing" signal, matching
// composeProjectOverride's "" convention.
func NodeDirHash(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return hex.EncodeToString(sum[:])[:12]
}
