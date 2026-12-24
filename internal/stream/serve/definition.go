// Package serve is the always-on stream host behind `citadel stream serve`.
// It tails allowlisted files and syslog listeners, evaluates the ST1 rules
// engine, and writes alerts to a durable node-local outbox together with the
// source positions and engine state that produced them. It sends nothing off
// the node: delivery of the outbox is a later slice.
package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/stream/definition"
	"github.com/aceteam-ai/citadel-cli/internal/stream/rules"
)

const (
	definitionsDir = "definitions"
	packsDir       = "packs"
	maxDefinitions = 64
)

// Identity is this node's enrollment. It must come from the node's own saved
// device configuration, never from a definition file.
type Identity struct {
	OrganizationID string
	NodeID         string
}

// Source is one validated source of a definition. RealPath is the allowlisted
// path with its directory symlinks resolved; the tailer only opens that.
type Source struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Parser   string `json:"parser"`
	Path     string `json:"path,omitempty"`
	Bind     string `json:"bind,omitempty"`
	Port     int    `json:"port,omitempty"`
	RealPath string `json:"-"`
}

// Evidence is the definition's evidence policy. The node never widens it.
type Evidence struct {
	Mode            string `json:"mode"`
	MaxLines        int    `json:"max_lines"`
	MaxBytesPerLine int    `json:"max_bytes_per_line"`
}

// Definition is a stream definition that passed every node-side check.
type Definition struct {
	StreamID string   `json:"stream_id"`
	Version  int64    `json:"version"`
	NodeID   string   `json:"node_id"`
	Sources  []Source `json:"sources"`
	Pack     struct {
		ID      string `json:"id"`
		Version string `json:"version"`
		Digest  string `json:"digest"`
	} `json:"pack"`
	Evidence Evidence `json:"evidence"`
	Time     string   `json:"time"`

	Digest   string      `json:"-"`
	Compiled *rules.Pack `json:"-"`
}

// Refusal names a definition file that did not load and why. Reasons are
// fixed strings; they never quote file content.
type Refusal struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

type wrapper struct {
	OrganizationID string          `json:"organization_id"`
	Definition     json.RawMessage `json:"definition"`
}

// LoadDefinitions reads <dir>/definitions/*.json. Each file holds
// {"organization_id", "definition"}, the shape of the v1 contract vector.
// A definition loads only if its digest validates, its organization and node
// match this node's enrollment, every file source is inside the allowlist,
// every listener bind is loopback or allowlisted, no two listeners share a
// port, and its pack is present locally with exactly the pinned digest.
func LoadDefinitions(dir string, id Identity, settings *config.StreamSettings) ([]*Definition, []Refusal) {
	var loaded []*Definition
	var refused []Refusal
	entries, err := os.ReadDir(filepath.Join(dir, definitionsDir))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			refused = append(refused, Refusal{File: definitionsDir, Reason: "definitions_unreadable"})
		}
		return nil, refused
	}
	names := []string{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) > maxDefinitions {
		for _, n := range names[maxDefinitions:] {
			refused = append(refused, Refusal{File: n, Reason: "too_many_definitions"})
		}
		names = names[:maxDefinitions]
	}
	ports := map[string]string{}
	for _, name := range names {
		d, reason := loadDefinition(dir, name, id, settings)
		if reason == "" {
			seen := map[string]bool{}
			for _, s := range d.Sources {
				if s.Type == "file" {
					continue
				}
				key := fmt.Sprintf("%s/%d", strings.TrimPrefix(s.Type, "syslog_"), s.Port)
				if ports[key] != "" || seen[key] {
					reason = "port_in_use"
					break
				}
				seen[key] = true
			}
		}
		if reason != "" {
			refused = append(refused, Refusal{File: name, Reason: reason})
			continue
		}
		for _, s := range d.Sources {
			if s.Type != "file" {
				ports[fmt.Sprintf("%s/%d", strings.TrimPrefix(s.Type, "syslog_"), s.Port)] = d.StreamID
			}
		}
		loaded = append(loaded, d)
	}
	return loaded, refused
}

// HasDefinitions reports whether the local store holds any definition file.
// The supervisor uses it to decide whether a host process is wanted at all.
func HasDefinitions(dir string) bool {
	entries, err := os.ReadDir(filepath.Join(dir, definitionsDir))
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			return true
		}
	}
	return false
}

func loadDefinition(dir, name string, id Identity, settings *config.StreamSettings) (*Definition, string) {
	path := filepath.Join(dir, definitionsDir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, "not_a_regular_file"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "unreadable"
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, definition.MaxBytes+4096))
	if err != nil || len(data) > definition.MaxBytes+4095 {
		return nil, "too_large"
	}
	var w wrapper
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil || dec.More() {
		return nil, "invalid_wrapper"
	}
	digest, err := definition.Digest(w.OrganizationID, w.Definition)
	if err != nil {
		return nil, "invalid_definition"
	}
	if id.OrganizationID == "" {
		return nil, "enrollment_organization_unknown"
	}
	if w.OrganizationID != id.OrganizationID {
		return nil, "organization_mismatch"
	}
	var d Definition
	if err := json.Unmarshal(w.Definition, &d); err != nil {
		return nil, "invalid_definition"
	}
	d.Digest = digest
	if name != d.StreamID+".json" {
		return nil, "file_name_mismatch"
	}
	if id.NodeID == "" {
		return nil, "enrollment_node_unknown"
	}
	if d.NodeID != id.NodeID {
		return nil, "node_mismatch"
	}
	for i := range d.Sources {
		s := &d.Sources[i]
		switch s.Type {
		case "file":
			real, ok := allowedPath(s.Path, settings.AllowedPaths)
			if !ok {
				return nil, "path_not_allowed"
			}
			s.RealPath = real
		case "syslog_udp", "syslog_tcp":
			if !bindAllowed(s.Bind, settings.SyslogBinds) {
				return nil, "bind_not_allowed"
			}
		default:
			return nil, "unsupported_source"
		}
	}
	pack, reason := loadPack(dir, &d)
	if reason != "" {
		return nil, reason
	}
	d.Compiled = pack
	return &d, ""
}

func loadPack(dir string, d *Definition) (*rules.Pack, string) {
	hexDigest := strings.TrimPrefix(d.Pack.Digest, "sha256:")
	packDir := filepath.Join(dir, packsDir, hexDigest)
	info, err := os.Lstat(packDir)
	if err != nil || !info.IsDir() {
		return nil, "pack_missing"
	}
	pack, err := rules.LoadPack(packDir)
	if err != nil {
		return nil, "pack_refused"
	}
	if pack.Digest != d.Pack.Digest || pack.Manifest.ID != d.Pack.ID || pack.Manifest.Version != d.Pack.Version {
		return nil, "pack_digest_mismatch"
	}
	return pack, ""
}

// allowedPath resolves symlinks in the directory part of p and of every
// allowlist entry, then requires an exact file match or a directory entry
// prefix. The leaf itself must not be a symlink; the tailer refuses one too.
func allowedPath(p string, allowed []string) (string, bool) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return "", false
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return "", false
	}
	real := filepath.Join(dir, filepath.Base(p))
	for _, entry := range allowed {
		if !config.ValidStreamPathEntry(entry) {
			continue
		}
		if strings.HasSuffix(entry, "/") {
			root, err := filepath.EvalSymlinks(strings.TrimSuffix(entry, "/"))
			if err != nil {
				continue
			}
			if strings.HasPrefix(real, root+string(filepath.Separator)) {
				return real, true
			}
			continue
		}
		entryDir, err := filepath.EvalSymlinks(filepath.Dir(entry))
		if err != nil {
			continue
		}
		if filepath.Join(entryDir, filepath.Base(entry)) == real {
			return real, true
		}
	}
	return "", false
}

// bindAllowed admits a loopback literal, or an address the node owner listed.
// A hostname is refused: a bind must not depend on name resolution.
func bindAllowed(bind string, allowed []string) bool {
	addr, err := netip.ParseAddr(bind)
	if err != nil || addr.Zone() != "" {
		return false
	}
	if addr.IsLoopback() {
		return true
	}
	for _, a := range allowed {
		if b, err := netip.ParseAddr(a); err == nil && b == addr {
			return true
		}
	}
	return false
}
