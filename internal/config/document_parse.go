package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// DocumentParse is the node's document-parsing selection (citadel-cli#2298,
// slice 3): which document_parse engine serves a request that names none.
//
// It is node policy, not a grant. An absent file, or an empty Default, means
// "no node default": a request without an engine then goes to the single
// installed parser, or is refused when several are installed.
type DocumentParse struct {
	// Default is the registry name of the engine used when a request names
	// none. It must be an engine with the document_parse role.
	Default string `yaml:"default,omitempty" json:"default,omitempty"`
	// Model optionally selects the model the default engine is started with. It
	// is accepted only for an engine that restricts its models (granite-docling:
	// "2b" or "500m", or the full model id) and is stored as the full id.
	Model string `yaml:"model,omitempty" json:"model,omitempty"`
}

const documentParseFile = "document-parse.yaml"

// documentParseKeepOwner is a seam so a test can observe the call without
// needing a second user.
var documentParseKeepOwner = keepOwner

// Validate checks d against the engine registry and normalizes Model to its full
// id. It does not look at what is installed: a default may be set before its
// engine is deployed.
func (d *DocumentParse) Validate() error {
	if d.Default == "" {
		if d.Model != "" {
			return errors.New("document_parse: model needs a default engine")
		}
		return nil
	}
	e, ok := engine.Default().Lookup(d.Default)
	if !ok || e.Spec().Role != engine.RoleDocumentParse {
		return fmt.Errorf("document_parse: %q is not a document_parse engine", d.Default)
	}
	if d.Model == "" {
		return nil
	}
	full, ok := engine.ResolveModel(d.Default, d.Model)
	if !ok {
		return fmt.Errorf("document_parse: %q is not a selectable model for %s", d.Model, d.Default)
	}
	d.Model = full
	return nil
}

// LoadDocumentParse reads document-parse.yaml from configDir for a routing
// decision. A missing file is "no default". A file that cannot be read, does not
// parse, has an unknown key, or fails Validate is an error and a nil result: the
// caller refuses a request that names no engine rather than route it to a parser
// the operator did not choose.
func LoadDocumentParse(configDir string) (*DocumentParse, error) {
	data, err := os.ReadFile(filepath.Join(configDir, documentParseFile))
	if errors.Is(err, fs.ErrNotExist) {
		return &DocumentParse{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", documentParseFile, err)
	}
	d := &DocumentParse{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(d); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: %w", documentParseFile, err)
	}
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", documentParseFile, err)
	}
	return d, nil
}

// SaveDocumentParse validates d and replaces document-parse.yaml atomically: a
// concurrent reader sees the old file or the new one, never a partial write.
func SaveDocumentParse(configDir string, d *DocumentParse) error {
	cp := *d
	if err := cp.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(&cp)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", documentParseFile, err)
	}
	tmp, err := os.CreateTemp(configDir, documentParseFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("create %s temp file: %w", documentParseFile, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	// Keep the existing file's owner, as SavePermissions does, so a save by root
	// (APPLY_DEVICE_CONFIG in a root worker) does not leave a file the node's own
	// user can no longer replace.
	if err := documentParseKeepOwner(tmp, filepath.Join(configDir, documentParseFile)); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", documentParseFile, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod %s temp file: %w", documentParseFile, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync %s: %w", documentParseFile, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s temp file: %w", documentParseFile, err)
	}
	return os.Rename(tmpName, filepath.Join(configDir, documentParseFile))
}
