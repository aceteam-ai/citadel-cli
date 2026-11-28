package harnessdriver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

func profileFixture(t *testing.T) []byte {
	t.Helper()
	root, _ := json.Marshal(filepath.Join(t.TempDir(), "workspace"))
	return []byte(fmt.Sprintf(`version: 1
profiles:
  - name: fixture
    harness: codex
    workspace_roots: [%s]
    mcp_profile: empty
    approval_timeout_seconds: 300
    quota_shown: false
    os_user: fixture-user
`, root))
}

func TestProfilesSuppliedContractAndOwnedLookup(t *testing.T) {
	raw := profileFixture(t)
	set, err := ParseProfiles(raw)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := set.Lookup("fixture")
	if err != nil || profile.Name != "fixture" || profile.Harness != "codex" || profile.MCPProfile != "empty" || profile.QuotaShown || profile.ApprovalTimeoutSeconds != 300 || profile.OSUser != "fixture-user" || len(profile.WorkspaceRoots) != 1 {
		t.Fatal("profile fields changed or were defaulted")
	}
	want := profile.WorkspaceRoots[0]
	profile.WorkspaceRoots[0] = "changed"
	for i := range raw {
		raw[i] = '!'
	}
	again, err := set.Lookup("fixture")
	if err != nil || again.WorkspaceRoots[0] != want {
		t.Fatal("lookup aliases supplied data or a prior result")
	}
	names, err := set.Names()
	if err != nil || !reflect.DeepEqual(names, []string{"fixture"}) {
		t.Fatal("names changed")
	}
	names[0] = "changed"
	names, _ = set.Names()
	if names[0] != "fixture" {
		t.Fatal("names alias retained state")
	}
	if _, err = set.Lookup("unknown"); !errors.Is(err, ErrProfileUnknown) {
		t.Fatal("unknown name accepted")
	}
}

func TestProfilesRejectAmbiguousOrUnsupportedInput(t *testing.T) {
	base := string(profileFixture(t))
	for _, raw := range []string{
		"", "null", "[]", "version: 2\nprofiles: []", base + "---\n{}",
		base + "unknown: true\n", strings.Replace(base, "    harness: codex", "    harness: codex\n    argv: [unreviewed]", 1),
		strings.Replace(base, "version: 1", "version: 1\nversion: 1", 1),
		strings.Replace(base, "    harness: codex", "    harness: codex\n    harness: codex", 1),
		strings.Replace(base, "harness: codex", "harness: claude", 1),
		strings.Replace(base, "mcp_profile: empty", "mcp_profile: inherited", 1),
		strings.Replace(base, "quota_shown: false", "quota_shown: null", 1),
		strings.Replace(base, "    quota_shown: false\n", "", 1),
		strings.Replace(base, "quota_shown: false", `quota_shown: "false"`, 1),
		strings.Replace(base, "quota_shown: false", "quota_shown: yes", 1),
		strings.Replace(base, "os_user: fixture-user", "os_user: 123", 1),
		strings.Replace(base, "name: fixture", "name: true", 1),
		strings.Replace(base, "approval_timeout_seconds: 300", "approval_timeout_seconds: 0", 1),
		strings.Replace(base, "approval_timeout_seconds: 300", "approval_timeout_seconds: 3601", 1),
		strings.Replace(base, "os_user: fixture-user", `os_user: ""`, 1),
		strings.Replace(base, "name: fixture", "name: Fixture", 1),
		strings.Replace(base, "name: fixture", "name: ../fixture", 1),
		strings.Replace(base, "harness: codex", "harness: !custom codex", 1),
		strings.Replace(base, "name: fixture", "name: &name fixture", 1),
		"version: 1\nprofiles: &p [*p]\n",
		base + strings.Repeat(" ", MaxProfileDocumentBytes),
		string([]byte{0xff, 0xfe}),
	} {
		if set, err := ParseProfiles([]byte(raw)); !errors.Is(err, ErrProfiles) || set != nil {
			t.Fatal("invalid document returned a profile or nonfinite error")
		}
	}
}

func TestProfilesRequireBoundedCanonicalNativeRoots(t *testing.T) {
	base := string(profileFixture(t))
	start := strings.Index(base, "workspace_roots: [") + len("workspace_roots: [")
	end := start + strings.Index(base[start:], "]")
	root := filepath.Join(t.TempDir(), "workspace")
	volumeRoot := filepath.VolumeName(root) + string(filepath.Separator)
	for _, roots := range [][]string{
		nil, {}, {"relative"}, {volumeRoot}, {root, root},
		{root + string(filepath.Separator) + ".."}, {root + string(filepath.Separator)},
		{root + "\x00"}, {strings.Repeat("x", 4097)},
	} {
		encoded, _ := json.Marshal(roots)
		raw := base[:start-1] + string(encoded) + base[end+1:]
		if set, err := ParseProfiles([]byte(raw)); err == nil || set != nil {
			t.Fatal("invalid root metadata accepted")
		}
	}
	for count, valid := range map[int]bool{8: true, 9: false} {
		roots := make([]string, count)
		for i := range roots {
			roots[i] = filepath.Join(root, fmt.Sprint(i))
		}
		encoded, _ := json.Marshal(roots)
		_, err := ParseProfiles([]byte(base[:start-1] + string(encoded) + base[end+1:]))
		if (err == nil) != valid {
			t.Fatal("root-count boundary changed")
		}
	}
}

func TestProfilesAtomicDuplicatesLimitsAndSortedNames(t *testing.T) {
	base := string(profileFixture(t))
	entry := base[strings.Index(base, "  - name:"):]
	for _, count := range []int{2, 32, 33} {
		raw := "version: 1\nprofiles:\n"
		for i := count - 1; i >= 0; i-- {
			raw += strings.Replace(entry, "name: fixture", fmt.Sprintf("name: fixture-%02d", i), 1)
		}
		set, err := ParseProfiles([]byte(raw))
		if count == 33 {
			if err == nil || set != nil {
				t.Fatal("profile limit accepted or returned partial state")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		names, _ := set.Names()
		if len(names) != count || names[0] != "fixture-00" {
			t.Fatal("profile names not sorted")
		}
	}
	if set, err := ParseProfiles([]byte(base + entry)); err == nil || set != nil {
		t.Fatal("duplicate name returned partial state")
	}
}

func TestProfilesDiagnosticsOmitSuppliedDetailsAndAreConcurrent(t *testing.T) {
	set, err := ParseProfiles(profileFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	profile, _ := set.Lookup("fixture")
	for _, value := range []any{set, profile} {
		encoded, err := json.Marshal(value)
		if err != nil || !bytes.Equal(encoded, []byte("{}")) {
			t.Fatal("profile details serialized as diagnostics")
		}
		for _, formatted := range []string{fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value)} {
			if strings.Contains(formatted, "fixture") || strings.Contains(formatted, "workspace") {
				t.Fatal("profile details exposed in formatting")
			}
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			profile, err := set.Lookup("fixture")
			if err != nil {
				t.Error(err)
				return
			}
			profile.WorkspaceRoots[0] = "changed"
			_, _ = set.Names()
		}()
	}
	wg.Wait()
	var zero ProfileSet
	for _, invalid := range []*ProfileSet{nil, &zero} {
		if _, err := invalid.Lookup("fixture"); !errors.Is(err, ErrProfiles) {
			t.Fatal("zero set accepted")
		}
		if _, err := invalid.Names(); !errors.Is(err, ErrProfiles) {
			t.Fatal("zero set names accepted")
		}
	}
}

func TestProfilesRequiredFieldsScalarAndDocumentBounds(t *testing.T) {
	base := string(profileFixture(t))
	for _, line := range strings.Split(strings.TrimSuffix(base, "\n"), "\n") {
		if strings.Contains(line, "profiles:") || strings.Contains(line, "- name:") {
			continue // Remaining required fields and version must not default.
		}
		if set, err := ParseProfiles([]byte(strings.Replace(base, line+"\n", "", 1))); err == nil || set != nil {
			t.Fatal("missing required field defaulted")
		}
	}
	for _, tc := range []struct {
		old, value string
		valid      bool
	}{
		{"name: fixture", "name: " + strings.Repeat("a", 64), true},
		{"name: fixture", "name: " + strings.Repeat("a", 65), false},
		{"os_user: fixture-user", "os_user: " + strings.Repeat("a", 128), true},
		{"os_user: fixture-user", "os_user: " + strings.Repeat("a", 129), false},
		{"os_user: fixture-user", `os_user: " fixture-user"`, false},
		{"os_user: fixture-user", `os_user: "fixture\nuser"`, false},
		{"os_user: fixture-user", `os_user: "fixture\ufffduser"`, false},
		{"approval_timeout_seconds: 300", "approval_timeout_seconds: 1", true},
		{"approval_timeout_seconds: 300", "approval_timeout_seconds: 3600", true},
		{"approval_timeout_seconds: 300", `approval_timeout_seconds: "300"`, false},
		{"quota_shown: false", "quota_shown: true", true},
	} {
		set, err := ParseProfiles([]byte(strings.Replace(base, tc.old, tc.value, 1)))
		if (err == nil) != tc.valid || (!tc.valid && set != nil) {
			t.Fatal("scalar boundary changed")
		}
		if err == nil && tc.value == "quota_shown: true" {
			profile, _ := set.Lookup("fixture")
			if !profile.QuotaShown {
				t.Fatal("true quota setting lost")
			}
		}
	}
	for _, size := range []int{MaxProfileDocumentBytes, MaxProfileDocumentBytes + 1} {
		raw := append([]byte(base), bytes.Repeat([]byte{' '}, size-len(base))...)
		_, err := ParseProfiles(raw)
		if (err == nil) != (size == MaxProfileDocumentBytes) {
			t.Fatal("document byte boundary changed")
		}
	}
}

func TestProfilesNodeWalkLimits(t *testing.T) {
	leaf := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "fixture"}
	node := leaf
	for i := 0; i < 12; i++ {
		node = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{node}}
	}
	budget := 2048
	if profileNode(node, 0, &budget) {
		t.Fatal("deep node walk accepted")
	}
	wide := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for i := 0; i < 2048; i++ {
		wide.Content = append(wide.Content, leaf)
	}
	budget = 2048
	if profileNode(wide, 0, &budget) {
		t.Fatal("node budget exceeded")
	}
}
