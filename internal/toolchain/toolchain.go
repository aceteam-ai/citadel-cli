// Package toolchain resolves and verifies the tools a declared session needs,
// and materializes a host-mode session's toolchain from a pinned Nix flake.
//
// Nothing here launches a session, escalates privileges or runs an arbitrary
// command: the only commands this package can produce are a tool's own version
// probe and one reference to the pinned flake commit.
package toolchain

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrManifest reports a toolchain declaration this package refuses.
var ErrManifest = errors.New("toolchain manifest refused")

// MaxTools bounds one manifest so a declaration cannot request unbounded probes.
const MaxTools = 32

// MaxManifestBytes bounds one manifest document.
const MaxManifestBytes = 16 << 10

// Tool is one requested tool and the versions it must satisfy.
type Tool struct {
	Name       string `yaml:"tool" json:"tool"`
	Constraint string `yaml:"constraint" json:"constraint"`
}

// Flake names the repository and the exact commit a host-mode session's
// toolchain is built from. A branch, tag or any other moving reference is
// refused: the whole point of the pin is that the built toolchain cannot drift.
type Flake struct {
	Repo   string `yaml:"repo" json:"repo"`
	Commit string `yaml:"commit" json:"commit"`
	Attr   string `yaml:"attr,omitempty" json:"attr,omitempty"`
}

// Manifest is the toolchain a declared session references.
type Manifest struct {
	Tools []Tool `yaml:"tools" json:"tools"`
	Flake *Flake `yaml:"flake,omitempty" json:"flake,omitempty"`
}

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var attrPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Validate rejects a manifest that could ask for a path, an unpinned flake or
// an unparsable constraint.
func (m Manifest) Validate() error {
	if len(m.Tools) == 0 || len(m.Tools) > MaxTools {
		return fmt.Errorf("%w: tools must be 1..%d", ErrManifest, MaxTools)
	}
	for _, tool := range m.Tools {
		if !toolNamePattern.MatchString(tool.Name) {
			return fmt.Errorf("%w: tool name %q", ErrManifest, tool.Name)
		}
		if _, err := ParseConstraint(tool.Constraint); err != nil {
			return err
		}
	}
	if m.Flake == nil {
		return nil
	}
	if _, _, err := PinnedRef(*m.Flake); err != nil {
		return err
	}
	return nil
}

// PinnedRef renders the flake reference for a pinned commit and returns the
// attribute it names. It refuses anything that is not a full commit identifier.
func PinnedRef(flake Flake) (ref string, attr string, err error) {
	if !repoPattern.MatchString(flake.Repo) || !commitPattern.MatchString(flake.Commit) {
		return "", "", fmt.Errorf("%w: a flake needs a repository and a full commit identifier, not a branch", ErrUnpinnedFlake)
	}
	attr = flake.Attr
	if attr == "" {
		attr = "default"
	}
	if !attrPattern.MatchString(attr) {
		return "", "", fmt.Errorf("%w: attribute %q", ErrManifest, flake.Attr)
	}
	return "github:" + flake.Repo + "/" + flake.Commit, attr, nil
}

// ErrUnpinnedFlake reports a flake reference that is not pinned to a commit.
var ErrUnpinnedFlake = errors.New("toolchain flake is not pinned to a commit")

// DecodeManifest decodes one manifest document and refuses unknown keys, so a
// typo cannot silently weaken a declared toolchain.
func DecodeManifest(raw []byte) (Manifest, error) {
	if len(raw) == 0 || len(raw) > MaxManifestBytes {
		return Manifest{}, ErrManifest
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var document struct {
		Tools []Tool `yaml:"tools"`
		Flake *Flake `yaml:"flake"`
	}
	if err := decoder.Decode(&document); err != nil || decoder.Decode(new(yaml.Node)) != io.EOF {
		return Manifest{}, ErrManifest
	}
	manifest := Manifest{Tools: document.Tools, Flake: document.Flake}
	if err := manifest.Validate(); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// Normalize trims the whitespace an operator's YAML may carry without changing
// what the manifest asks for.
func (m Manifest) Normalize() Manifest {
	out := Manifest{Tools: make([]Tool, 0, len(m.Tools))}
	for _, tool := range m.Tools {
		out.Tools = append(out.Tools, Tool{Name: strings.TrimSpace(tool.Name), Constraint: strings.TrimSpace(tool.Constraint)})
	}
	if m.Flake != nil {
		flake := *m.Flake
		flake.Repo = strings.TrimSpace(flake.Repo)
		flake.Commit = strings.ToLower(strings.TrimSpace(flake.Commit))
		flake.Attr = strings.TrimSpace(flake.Attr)
		out.Flake = &flake
	}
	return out
}
