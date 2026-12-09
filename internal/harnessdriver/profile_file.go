package harnessdriver

import "errors"

// ErrProfileFile intentionally carries no supplied path, user or file content.
var ErrProfileFile = errors.New("harness_profile_file_unavailable")

// LoadPrivateProfiles reads the fixed harness.yaml leaf from a supplied local
// directory. This is unwired configuration loading, not admission. The caller
// must establish the authorized owner and the correct directory independently.
// No declared OSUser, workspace root or MCP setting is resolved or activated.
// Platforms without the supported descriptor checks refuse the operation.
func LoadPrivateProfiles(directory string) (*ProfileSet, error) {
	return loadPrivateProfiles(directory)
}

// ReadPrivateLeaf reads one bare-named file (at most MaxProfileDocumentBytes)
// from a supplied owner-only local directory, with the checks LoadPrivateProfiles
// applies to harness.yaml. Other profile documents (lane profiles) reuse it
// rather than copy it. Platforms without the supported descriptor checks refuse.
func ReadPrivateLeaf(directory, leaf string) ([]byte, error) {
	return readPrivateLeaf(directory, leaf)
}
