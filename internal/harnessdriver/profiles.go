package harnessdriver

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const MaxProfileDocumentBytes = 64 << 10

var (
	ErrProfiles       = errors.New("harness_profiles_invalid")
	ErrProfileUnknown = errors.New("harness_profile_unknown")
	profileName       = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
)

// Profile is supplied configuration content, not resolved identity or launch
// permission. No field establishes filesystem containment or native isolation.
// Callers must not log fields individually as generic diagnostics.
type Profile struct {
	Name                   string
	Harness                string
	WorkspaceRoots         []string
	MCPProfile             string
	ApprovalTimeoutSeconds int
	QuotaShown             bool
	OSUser                 string
}

func (Profile) String() string               { return "supplied harness profile (redacted)" }
func (Profile) GoString() string             { return "supplied harness profile (redacted)" }
func (Profile) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

// ProfileSet is immutable after parsing. It has no file reader, owner resolver,
// workspace access, argv builder, permission check or production caller.
type ProfileSet struct {
	profiles map[string]Profile
}

func (*ProfileSet) String() string               { return "supplied harness profiles (redacted)" }
func (*ProfileSet) GoString() string             { return "supplied harness profiles (redacted)" }
func (*ProfileSet) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

type profileDocument struct {
	Version  int `yaml:"version"`
	Profiles []struct {
		Name                   string   `yaml:"name"`
		Harness                string   `yaml:"harness"`
		WorkspaceRoots         []string `yaml:"workspace_roots"`
		MCPProfile             string   `yaml:"mcp_profile"`
		ApprovalTimeoutSeconds int      `yaml:"approval_timeout_seconds"`
		QuotaShown             *bool    `yaml:"quota_shown"`
		OSUser                 string   `yaml:"os_user"`
	} `yaml:"profiles"`
}

// ParseProfiles parses one bounded supplied YAML document atomically. The
// supported candidate subset is Codex with the empty MCP profile. Unknown
// fields, aliases/anchors, custom tags and incomplete profiles are refused.
// Absolute canonical native-style roots are syntactic metadata only: no path
// exists/ownership/symlink/mount check or safe-to-launch assertion is made.
func ParseProfiles(raw []byte) (*ProfileSet, error) {
	if len(raw) == 0 || len(raw) > MaxProfileDocumentBytes || !utf8.Valid(raw) {
		return nil, ErrProfiles
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var node, extra yaml.Node
	if decoder.Decode(&node) != nil || len(node.Content) == 0 || decoder.Decode(&extra) != io.EOF {
		return nil, ErrProfiles
	}
	budget := 2048
	if !profileNode(&node, 0, &budget) {
		return nil, ErrProfiles
	}
	decoder = yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var doc profileDocument
	if decoder.Decode(&doc) != nil || doc.Version != 1 || len(doc.Profiles) < 1 || len(doc.Profiles) > 32 {
		return nil, ErrProfiles
	}
	result := &ProfileSet{profiles: make(map[string]Profile, len(doc.Profiles))}
	for _, supplied := range doc.Profiles {
		if !profileName.MatchString(supplied.Name) || supplied.Harness != "codex" || supplied.MCPProfile != "empty" || supplied.QuotaShown == nil || supplied.ApprovalTimeoutSeconds < 1 || supplied.ApprovalTimeoutSeconds > 3600 || !profileText(supplied.OSUser, 128) || len(supplied.WorkspaceRoots) < 1 || len(supplied.WorkspaceRoots) > 8 {
			return nil, ErrProfiles
		}
		if _, exists := result.profiles[supplied.Name]; exists {
			return nil, ErrProfiles
		}
		seen := make(map[string]bool)
		for _, root := range supplied.WorkspaceRoots {
			if !profileText(root, 4096) || !filepath.IsAbs(root) || filepath.Clean(root) != root || filepath.Dir(root) == root || seen[root] {
				return nil, ErrProfiles
			}
			seen[root] = true
		}
		result.profiles[supplied.Name] = Profile{
			Name: supplied.Name, Harness: supplied.Harness,
			WorkspaceRoots: append([]string(nil), supplied.WorkspaceRoots...),
			MCPProfile:     supplied.MCPProfile, ApprovalTimeoutSeconds: supplied.ApprovalTimeoutSeconds,
			QuotaShown: *supplied.QuotaShown, OSUser: supplied.OSUser,
		}
	}
	return result, nil
}

func profileNode(node *yaml.Node, depth int, budget *int) bool {
	*budget--
	if *budget < 0 || depth > 10 || node.Kind == yaml.AliasNode || node.Anchor != "" {
		return false
	}
	switch node.Tag {
	case "", "!!map", "!!seq", "!!str", "!!bool", "!!int", "!!null":
	default:
		return false
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return false
			}
			// yaml.v3 accepts several scalar coercions for Go fields. Keep the
			// candidate contract explicitly typed rather than relying on them.
			switch key.Value {
			case "version", "approval_timeout_seconds":
				if value.Kind != yaml.ScalarNode || value.Tag != "!!int" {
					return false
				}
			case "quota_shown":
				if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" {
					return false
				}
			case "name", "harness", "mcp_profile", "os_user":
				if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
					return false
				}
			case "profiles", "workspace_roots":
				if value.Kind != yaml.SequenceNode {
					return false
				}
				if key.Value == "workspace_roots" {
					for _, root := range value.Content {
						if root.Kind != yaml.ScalarNode || root.Tag != "!!str" {
							return false
						}
					}
				}
			default:
				return false
			}
		}
	}
	for _, child := range node.Content {
		if !profileNode(child, depth+1, budget) {
			return false
		}
	}
	return true
}

func profileText(value string, maximum int) bool {
	return value != "" && len(value) <= maximum && strings.TrimSpace(value) == value && !strings.ContainsRune(value, unicode.ReplacementChar) && !strings.ContainsFunc(value, unicode.IsControl)
}

// Lookup returns an owned copy. A known profile still needs all future file,
// identity, permission and filesystem checks before any admission or launch.
func (s *ProfileSet) Lookup(name string) (Profile, error) {
	if s == nil || len(s.profiles) == 0 {
		return Profile{}, ErrProfiles
	}
	profile, ok := s.profiles[name]
	if !ok {
		return Profile{}, ErrProfileUnknown
	}
	profile.WorkspaceRoots = append([]string(nil), profile.WorkspaceRoots...)
	return profile, nil
}

// Names returns sorted supplied names as content, not safe diagnostic text.
func (s *ProfileSet) Names() ([]string, error) {
	if s == nil || len(s.profiles) == 0 {
		return nil, ErrProfiles
	}
	names := make([]string, 0, len(s.profiles))
	for name := range s.profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}
