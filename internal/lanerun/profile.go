package lanerun

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/trust"
	"gopkg.in/yaml.v3"
)

// Profile class and the file that holds lane profiles.
const (
	ClassQuarantined = "quarantined"
	// ProfileFileName is the fixed leaf, in an owner-only directory, that holds
	// lane profiles. It is a separate file from harness.yaml (#1735): that
	// document's strict parser accepts only the relay profile shape, and a
	// quarantined entry placed in it is refused there rather than half-read.
	ProfileFileName         = "lane-profiles.yaml"
	MaxProfileDocumentBytes = 64 << 10
	maxProfiles             = 16
	maxProtectedPaths       = 64
	maxPatternLen           = 200
)

// Hard ceilings on every cap a profile may declare. A profile asks for a hard
// maximum at or below these; there is no soft limit and no throttling.
const (
	ceilWallSeconds     = 6 * 60 * 60
	ceilLogBytes        = 256 << 20
	ceilWorktreeBytes   = 16 << 30
	ceilPatchBytes      = 8 << 20
	ceilReportBytes     = 1 << 20
	ceilChangedFiles    = 1000
	ceilRepoSizeCapByte = 16 << 30
)

var (
	profileNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	credRefPattern     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	modelPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)
	protectedPattern   = regexp.MustCompile(`^[A-Za-z0-9._@+=,~*/-]{1,200}$`)
)

// Caps are hard maxima for one run. Every field is enforced by the runner; a
// field that is not enforced does not exist.
type Caps struct {
	MaxWallSeconds   int   `json:"max_wall_seconds"`
	MaxLogBytes      int64 `json:"max_log_bytes"`
	MaxWorktreeBytes int64 `json:"max_worktree_bytes"`
	MaxPatchBytes    int64 `json:"max_patch_bytes"`
	MaxReportBytes   int64 `json:"max_report_bytes"`
	MaxChangedFiles  int   `json:"max_changed_files"`
}

// Repo is the per-repository block. Toolchain names a row of the closed table;
// the commands themselves are never part of a profile.
type Repo struct {
	Toolchain    string `json:"toolchain"`
	SizeCapBytes int64  `json:"size_cap_bytes"`
	Offline      bool   `json:"offline"`
}

// Profile is one quarantined lane profile, after strict parsing and resolution
// against the registry. Harness is the registry's stable id, never an alias.
type Profile struct {
	Name                 string   `json:"name"`
	Class                string   `json:"class"`
	Harness              string   `json:"harness"`
	Model                string   `json:"model"`
	CredentialRef        string   `json:"credential_ref"`
	PrivateRepo          bool     `json:"private_repo"`
	KeepRepoInstructions bool     `json:"keep_repo_instructions"`
	ProtectedPaths       []string `json:"protected_paths"`
	Caps                 Caps     `json:"caps"`
	Repo                 Repo     `json:"repo"`
}

func (p Profile) String() string { return "lane profile " + p.Name }

// ProfileSet is immutable after parsing.
type ProfileSet struct{ profiles map[string]Profile }

// Lookup returns an owned copy of the named profile.
func (s *ProfileSet) Lookup(name string) (Profile, error) {
	if s == nil || len(s.profiles) == 0 {
		return Profile{}, refuse(ReasonProfileInvalid, "no profiles loaded")
	}
	p, ok := s.profiles[name]
	if !ok {
		return Profile{}, refuse(ReasonProfileUnknown, "no such profile")
	}
	p.ProtectedPaths = append([]string(nil), p.ProtectedPaths...)
	return p, nil
}

// Names returns the sorted profile names.
func (s *ProfileSet) Names() []string {
	if s == nil {
		return nil
	}
	out := make([]string, 0, len(s.profiles))
	for n := range s.profiles {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

type kind int

const (
	kStr kind = iota
	kInt
	kBool
	kStrSeq
	kObj
	kObjSeq
)

type node struct {
	k      kind
	fields map[string]node
}

// profileSchema is the whole accepted document shape. A key not listed here is
// refused, which is how a free-text command (test_command, setup, run, ...)
// is refused at parse time.
var profileSchema = node{k: kObj, fields: map[string]node{
	"version": {k: kInt},
	"profiles": {k: kObjSeq, fields: map[string]node{
		"name": {k: kStr}, "class": {k: kStr}, "harness": {k: kStr}, "model": {k: kStr},
		"credential_ref": {k: kStr}, "private_repo": {k: kBool}, "keep_repo_instructions": {k: kBool},
		"protected_paths": {k: kStrSeq},
		"caps": {k: kObj, fields: map[string]node{
			"max_wall_seconds": {k: kInt}, "max_log_bytes": {k: kInt}, "max_worktree_bytes": {k: kInt},
			"max_patch_bytes": {k: kInt}, "max_report_bytes": {k: kInt}, "max_changed_files": {k: kInt},
		}},
		"repo": {k: kObj, fields: map[string]node{
			"toolchain": {k: kStr}, "size_cap_bytes": {k: kInt}, "offline": {k: kBool},
		}},
	}},
}}

type rawProfile struct {
	Name                 string   `yaml:"name"`
	Class                string   `yaml:"class"`
	Harness              string   `yaml:"harness"`
	Model                string   `yaml:"model"`
	CredentialRef        string   `yaml:"credential_ref"`
	PrivateRepo          *bool    `yaml:"private_repo"`
	KeepRepoInstructions *bool    `yaml:"keep_repo_instructions"`
	ProtectedPaths       []string `yaml:"protected_paths"`
	Caps                 *struct {
		MaxWallSeconds   *int   `yaml:"max_wall_seconds"`
		MaxLogBytes      *int64 `yaml:"max_log_bytes"`
		MaxWorktreeBytes *int64 `yaml:"max_worktree_bytes"`
		MaxPatchBytes    *int64 `yaml:"max_patch_bytes"`
		MaxReportBytes   *int64 `yaml:"max_report_bytes"`
		MaxChangedFiles  *int   `yaml:"max_changed_files"`
	} `yaml:"caps"`
	Repo *struct {
		Toolchain    string `yaml:"toolchain"`
		SizeCapBytes *int64 `yaml:"size_cap_bytes"`
		Offline      *bool  `yaml:"offline"`
	} `yaml:"repo"`
}

type rawDocument struct {
	Version  int          `yaml:"version"`
	Profiles []rawProfile `yaml:"profiles"`
}

// ParseProfiles strictly parses one bounded lane profile document and resolves
// every profile against reg. It refuses unknown keys, anchors, aliases and
// custom tags, free-text commands, soft limits, an unknown toolchain id, a
// credential value, an unknown harness, and any harness whose registry gateway
// status is not supported (reason gateway_wire_unsupported), or that
// authenticates with its own seat (reason seat_auth_unsupported). Parsing is
// atomic: one bad profile refuses the whole document.
func ParseProfiles(raw []byte, reg *harnessregistry.Registry) (*ProfileSet, error) {
	if reg == nil {
		return nil, refuse(ReasonRegistryInvalid, "no registry")
	}
	if len(raw) == 0 || len(raw) > MaxProfileDocumentBytes || !utf8.Valid(raw) {
		return nil, refuse(ReasonProfileInvalid, "document is empty, too large or not UTF-8")
	}
	if findings := trust.CheckSecrets("", string(raw)); len(findings) > 0 {
		return nil, refuse(ReasonProfileInvalid, "document carries credential material; name a sealed-store reference instead")
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var root, extra yaml.Node
	if err := dec.Decode(&root); err != nil || len(root.Content) == 0 {
		return nil, refuse(ReasonProfileInvalid, "document does not parse")
	}
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, refuse(ReasonProfileInvalid, "document has more than one YAML document")
	}
	budget := 4096
	if r := checkNode(root.Content[0], profileSchema, 0, &budget); r != nil {
		return nil, r
	}
	dec = yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var doc rawDocument
	if err := dec.Decode(&doc); err != nil {
		return nil, refuse(ReasonProfileInvalid, "document does not match the profile shape")
	}
	if doc.Version != 1 || len(doc.Profiles) < 1 || len(doc.Profiles) > maxProfiles {
		return nil, refuse(ReasonProfileInvalid, "version must be 1 with 1 to 16 profiles")
	}
	set := &ProfileSet{profiles: make(map[string]Profile, len(doc.Profiles))}
	for i := range doc.Profiles {
		p, r := resolveProfile(&doc.Profiles[i], reg)
		if r != nil {
			return nil, r
		}
		if _, dup := set.profiles[p.Name]; dup {
			return nil, refuse(ReasonProfileInvalid, "profile name repeated")
		}
		set.profiles[p.Name] = p
	}
	return set, nil
}

// checkNode validates the YAML node tree against the schema: only plain
// scalars of the declared type, no anchors, aliases or custom tags, no
// repeated keys, and no key outside the schema. Keys that start with soft_ get
// their own reason so a limit that is only advisory is never silently dropped.
func checkNode(n *yaml.Node, want node, depth int, budget *int) *Refusal {
	*budget--
	if *budget < 0 || depth > 8 || n.Kind == yaml.AliasNode || n.Anchor != "" {
		return refuse(ReasonProfileInvalid, "document is too deep or uses anchors or aliases")
	}
	bad := func() *Refusal { return refuse(ReasonProfileInvalid, "a value has the wrong type") }
	switch want.k {
	case kStr:
		if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
			return bad()
		}
	case kInt:
		if n.Kind != yaml.ScalarNode || n.Tag != "!!int" {
			return bad()
		}
	case kBool:
		if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" || (n.Value != "true" && n.Value != "false") {
			return bad()
		}
	case kStrSeq:
		if n.Kind != yaml.SequenceNode {
			return bad()
		}
		for _, c := range n.Content {
			if c.Kind != yaml.ScalarNode || c.Tag != "!!str" || c.Anchor != "" {
				return bad()
			}
		}
	case kObjSeq:
		if n.Kind != yaml.SequenceNode {
			return bad()
		}
		for _, c := range n.Content {
			if r := checkNode(c, node{k: kObj, fields: want.fields}, depth+1, budget); r != nil {
				return r
			}
		}
	case kObj:
		if n.Kind != yaml.MappingNode {
			return bad()
		}
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Anchor != "" {
				return refuse(ReasonProfileInvalid, "a key is not a plain string")
			}
			if strings.HasPrefix(key.Value, "soft_") {
				return refuse(ReasonSoftLimit, "soft limits are not supported; declare a hard max_* cap")
			}
			child, ok := want.fields[key.Value]
			if !ok {
				return refuse(ReasonProfileInvalid, "unknown field "+safeKey(key.Value))
			}
			if seen[key.Value] {
				return refuse(ReasonProfileInvalid, "field repeated")
			}
			seen[key.Value] = true
			if r := checkNode(val, child, depth+1, budget); r != nil {
				return r
			}
		}
	}
	return nil
}

// safeKey echoes a refused key only when it is short and plain, so a value
// pasted into a key position cannot reach a log through the error text.
func safeKey(k string) string {
	if len(k) > 32 || !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(k) {
		return "(unprintable)"
	}
	return k
}

func resolveProfile(rp *rawProfile, reg *harnessregistry.Registry) (Profile, *Refusal) {
	invalid := func(d string) (Profile, *Refusal) { return Profile{}, refuse(ReasonProfileInvalid, d) }
	if !profileNamePattern.MatchString(rp.Name) {
		return invalid("name is not a lowercase identifier")
	}
	if rp.Class != ClassQuarantined {
		return Profile{}, refuse(ReasonProfileClass, "class must be quarantined")
	}
	if !modelPattern.MatchString(rp.Model) {
		return invalid("model is not a plain model id")
	}
	if !credRefPattern.MatchString(rp.CredentialRef) {
		return invalid("credential_ref must be a sealed-store name")
	}
	if rp.PrivateRepo == nil || rp.KeepRepoInstructions == nil || rp.Caps == nil || rp.Repo == nil || rp.ProtectedPaths == nil {
		return invalid("private_repo, keep_repo_instructions, protected_paths, caps and repo are all required")
	}
	entry, ok := reg.Lookup(rp.Harness)
	if !ok {
		return Profile{}, refuse(ReasonHarnessUnknown, "harness is not in the registry")
	}
	if entry.AuthMode() == harnessregistry.AuthSeat {
		return Profile{}, refuse(ReasonSeatAuthUnsupported, "harness "+entry.ID+" authenticates with its own seat, which a gateway lane run does not drive")
	}
	if entry.Gateway.Status != harnessregistry.GatewaySupported {
		return Profile{}, refuse(ReasonGatewayWireUnsupported, "harness "+entry.ID+" is not gateway supported")
	}
	paths, r := normalizeProtected(rp.ProtectedPaths)
	if r != nil {
		return Profile{}, r
	}
	c := rp.Caps
	if c.MaxWallSeconds == nil || c.MaxLogBytes == nil || c.MaxWorktreeBytes == nil || c.MaxPatchBytes == nil ||
		c.MaxReportBytes == nil || c.MaxChangedFiles == nil {
		return invalid("every cap is required")
	}
	caps := Caps{
		MaxWallSeconds: *c.MaxWallSeconds, MaxLogBytes: *c.MaxLogBytes, MaxWorktreeBytes: *c.MaxWorktreeBytes,
		MaxPatchBytes: *c.MaxPatchBytes, MaxReportBytes: *c.MaxReportBytes, MaxChangedFiles: *c.MaxChangedFiles,
	}
	if !inRange(int64(caps.MaxWallSeconds), 1, ceilWallSeconds) || !inRange(caps.MaxLogBytes, 1, ceilLogBytes) ||
		!inRange(caps.MaxWorktreeBytes, 1, ceilWorktreeBytes) || !inRange(caps.MaxPatchBytes, 1, ceilPatchBytes) ||
		!inRange(caps.MaxReportBytes, 1, ceilReportBytes) || !inRange(int64(caps.MaxChangedFiles), 1, ceilChangedFiles) {
		return invalid("a cap is outside its hard ceiling")
	}
	rr := rp.Repo
	if rr.SizeCapBytes == nil || rr.Offline == nil {
		return invalid("repo needs toolchain, size_cap_bytes and offline")
	}
	if _, ok := toolchainTable[rr.Toolchain]; !ok {
		return invalid("toolchain is not in the closed list")
	}
	if !inRange(*rr.SizeCapBytes, 1, ceilRepoSizeCapByte) {
		return invalid("size_cap_bytes is outside its hard ceiling")
	}
	return Profile{
		Name: rp.Name, Class: ClassQuarantined, Harness: entry.ID, Model: rp.Model, CredentialRef: rp.CredentialRef,
		PrivateRepo: *rp.PrivateRepo, KeepRepoInstructions: *rp.KeepRepoInstructions, ProtectedPaths: paths,
		Caps: caps, Repo: Repo{Toolchain: rr.Toolchain, SizeCapBytes: *rr.SizeCapBytes, Offline: *rr.Offline},
	}, nil
}

func inRange(v, lo, hi int64) bool { return v >= lo && v <= hi }

// normalizeProtected validates, de-duplicates and sorts the protected path
// patterns so the digest does not depend on how the operator ordered them.
func normalizeProtected(in []string) ([]string, *Refusal) {
	if len(in) > maxProtectedPaths {
		return nil, refuse(ReasonProfileInvalid, "too many protected paths")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, p := range in {
		if !validProtectedPattern(p) {
			return nil, refuse(ReasonProfileInvalid, "a protected path pattern is malformed")
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// validProtectedPattern accepts relative, slash-separated patterns whose
// segments are plain names, a single-segment glob, or a whole-segment "**".
func validProtectedPattern(p string) bool {
	if len(p) > maxPatternLen || !protectedPattern.MatchString(p) || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		if strings.Contains(seg, "**") && seg != "**" {
			return false
		}
		if strings.ContainsFunc(seg, unicode.IsControl) {
			return false
		}
	}
	return true
}

// Digest is the sha256 of the effective profile: the resolved profile as
// parsed (protected paths sorted, harness resolved to its stable id) plus the
// toolchain table row it selects, so a code-table change changes the digest of
// every profile that uses it. It is written into every run.json.
func (p Profile) Digest() string {
	row, _ := LookupToolchain(p.Repo.Toolchain)
	buf, err := json.Marshal(struct {
		Profile   Profile   `json:"profile"`
		Toolchain Toolchain `json:"toolchain"`
		Always    []string  `json:"always_protected"`
	}{p, row, alwaysProtected})
	if err != nil {
		return "" // a struct of strings, ints and bools cannot fail to marshal
	}
	sum := sha256.Sum256(buf)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Validate re-checks a typed profile with the same rules ParseProfiles applies,
// so a Profile built in code (not parsed) cannot carry what a document could
// not.
func (p Profile) Validate() error {
	if !profileNamePattern.MatchString(p.Name) || p.Class != ClassQuarantined || !modelPattern.MatchString(p.Model) ||
		!credRefPattern.MatchString(p.CredentialRef) {
		return refuse(ReasonProfileInvalid, "name, class, model or credential_ref is malformed")
	}
	if _, r := normalizeProtected(p.ProtectedPaths); r != nil {
		return r
	}
	c := p.Caps
	if !inRange(int64(c.MaxWallSeconds), 1, ceilWallSeconds) || !inRange(c.MaxLogBytes, 1, ceilLogBytes) ||
		!inRange(c.MaxWorktreeBytes, 1, ceilWorktreeBytes) || !inRange(c.MaxPatchBytes, 1, ceilPatchBytes) ||
		!inRange(c.MaxReportBytes, 1, ceilReportBytes) || !inRange(int64(c.MaxChangedFiles), 1, ceilChangedFiles) {
		return refuse(ReasonProfileInvalid, "a cap is outside its hard ceiling")
	}
	if _, ok := toolchainTable[p.Repo.Toolchain]; !ok || !inRange(p.Repo.SizeCapBytes, 1, ceilRepoSizeCapByte) {
		return refuse(ReasonProfileInvalid, "repo block is malformed")
	}
	return nil
}
