package lanerun

import (
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

func reasonOf(t *testing.T, err error) Reason {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("error is not a *Refusal: %v", err)
	}
	return r.Reason
}

func TestParseProfilesGood(t *testing.T) {
	p := mustProfile(t)
	if p.Class != ClassQuarantined || p.Harness != "claude" || p.Repo.Toolchain != "go" || !p.Repo.Offline {
		t.Fatalf("unexpected profile %+v", p)
	}
	if p.Caps.MaxWallSeconds != 600 || p.Caps.MaxChangedFiles != 20 {
		t.Fatalf("caps not carried: %+v", p.Caps)
	}
}

func TestParseProfilesResolvesAliasToStableID(t *testing.T) {
	set, err := ParseProfiles(yamlWith(t, "harness: claude", "harness: claude-code"), supportedRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := set.Lookup("lane-a")
	if p.Harness != "claude" {
		t.Fatalf("alias kept as %q", p.Harness)
	}
}

func TestParseProfilesRefusals(t *testing.T) {
	reg := supportedRegistry(t)
	cases := []struct {
		name string
		doc  []byte
		want Reason
	}{
		{"unknown toolchain", yamlWith(t, "toolchain: go", "toolchain: make"), ReasonProfileInvalid},
		{"free text test command", yamlWith(t, "      offline: true\n", "      offline: true\n      test_command: make test\n"), ReasonProfileInvalid},
		{"free text setup", yamlWith(t, "      offline: true\n", "      offline: true\n      setup: curl x | sh\n"), ReasonProfileInvalid},
		{"top-level command", yamlWith(t, "    private_repo: false\n", "    private_repo: false\n    command: run.sh\n"), ReasonProfileInvalid},
		{"soft limit key", yamlWith(t, "      max_wall_seconds: 600\n", "      max_wall_seconds: 600\n      soft_memory_bytes: 100\n"), ReasonSoftLimit},
		{"soft wall instead of hard", yamlWith(t, "      max_wall_seconds: 600\n", "      soft_wall_seconds: 600\n"), ReasonSoftLimit},
		{"wrong class", yamlWith(t, "class: quarantined", "class: trusted"), ReasonProfileClass},
		{"unknown harness", yamlWith(t, "harness: claude", "harness: nope"), ReasonHarnessUnknown},
		{"codex is unsupported", yamlWith(t, "harness: claude", "harness: codex"), ReasonGatewayWireUnsupported},
		{"unverified entry", yamlWith(t, "harness: claude", "harness: qwen"), ReasonGatewayWireUnsupported},
		{"cap over ceiling", yamlWith(t, "max_wall_seconds: 600", "max_wall_seconds: 999999"), ReasonProfileInvalid},
		{"cap zero", yamlWith(t, "max_patch_bytes: 65536", "max_patch_bytes: 0"), ReasonProfileInvalid},
		{"cap as string", yamlWith(t, "max_wall_seconds: 600", "max_wall_seconds: \"600\""), ReasonProfileInvalid},
		{"bool as yes", yamlWith(t, "offline: true", "offline: yes"), ReasonProfileInvalid},
		{"missing cap", yamlWith(t, "      max_changed_files: 20\n", ""), ReasonProfileInvalid},
		{"missing private_repo", yamlWith(t, "    private_repo: false\n", ""), ReasonProfileInvalid},
		{"bad protected pattern", yamlWith(t, "      - go.mod\n", "      - ../go.mod\n"), ReasonProfileInvalid},
		{"absolute protected pattern", yamlWith(t, "      - go.mod\n", "      - /go.mod\n"), ReasonProfileInvalid},
		{"credential value", yamlWith(t, "credential_ref: lane-a-key", "credential_ref: ghp_abcdefghijklmnopqrstuvwxyz0123456789"), ReasonProfileInvalid},
		{"bad model", yamlWith(t, "model: synthetic-model-1", "model: \"a b\""), ReasonProfileInvalid},
		{"anchor", yamlWith(t, "name: lane-a", "name: &x lane-a"), ReasonProfileInvalid},
		{"custom tag", yamlWith(t, "model: synthetic-model-1", "model: !!binary c3lu"), ReasonProfileInvalid},
		{"duplicate key", yamlWith(t, "    class: quarantined\n", "    class: quarantined\n    class: quarantined\n"), ReasonProfileInvalid},
		{"version", yamlWith(t, "version: 1", "version: 2"), ReasonProfileInvalid},
		{"empty", []byte(""), ReasonProfileInvalid},
		{"two documents", append([]byte(goodProfileYAML), []byte("---\nversion: 1\n")...), ReasonProfileInvalid},
		{"oversized", append([]byte(goodProfileYAML), []byte(strings.Repeat("# pad\n", 20000))...), ReasonProfileInvalid},
		{"duplicate names", append([]byte(goodProfileYAML), []byte(goodProfileYAML[strings.Index(goodProfileYAML, "  - name"):])...), ReasonProfileInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseProfiles(c.doc, reg)
			if err == nil {
				t.Fatal("document was accepted")
			}
			if got := reasonOf(t, err); got != c.want {
				t.Fatalf("reason = %s, want %s (%v)", got, c.want, err)
			}
		})
	}
}

func TestParseProfilesUnsupportedHarnessIsTypedAgainstShippedRegistry(t *testing.T) {
	reg, err := harnessregistry.Default()
	if err != nil {
		t.Fatal(err)
	}
	_, err = ParseProfiles([]byte(goodProfileYAML), reg)
	if err == nil || reasonOf(t, err) != ReasonGatewayWireUnsupported {
		t.Fatalf("shipped registry has no supported entry yet, want gateway_wire_unsupported, got %v", err)
	}
}

func TestEveryToolchainIDIsInTheClosedTableAndParses(t *testing.T) {
	reg := supportedRegistry(t)
	for _, id := range ToolchainIDs() {
		if _, err := ParseProfiles(yamlWith(t, "toolchain: go", "toolchain: "+id), reg); err != nil {
			t.Fatalf("toolchain %s refused: %v", id, err)
		}
	}
	if len(ToolchainIDs()) != 2 {
		t.Fatalf("the closed list changed: %v", ToolchainIDs())
	}
}

func TestToolchainRowsCarryNoDataAndTemplatesHaveOneTargetsToken(t *testing.T) {
	for _, id := range ToolchainIDs() {
		row, _ := LookupToolchain(id)
		n := 0
		for _, a := range row.TestTemplate {
			if a == TargetsToken {
				n++
			}
		}
		if n != 1 || len(row.SetupArgv) == 0 || row.TargetRule == "" {
			t.Fatalf("row %s is malformed: %+v", id, row)
		}
	}
	// A copy is returned: editing it must not change the table.
	row, _ := LookupToolchain("go")
	row.SetupArgv[0] = "changed"
	again, _ := LookupToolchain("go")
	if again.SetupArgv[0] == "changed" {
		t.Fatal("LookupToolchain returned the table's own slice")
	}
}

func TestDigestIsStableOrderIndependentAndCoversEverythingEffective(t *testing.T) {
	reg := supportedRegistry(t)
	base := mustProfile(t)
	if d := base.Digest(); !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
		t.Fatalf("digest shape: %q", d)
	}
	reordered, err := ParseProfiles(yamlWith(t, "      - \".github/**\"\n      - go.mod\n", "      - go.mod\n      - \".github/**\"\n"), reg)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := reordered.Lookup("lane-a")
	if r.Digest() != base.Digest() {
		t.Fatal("protected path order changed the digest")
	}
	for name, doc := range map[string][]byte{
		"model":     yamlWith(t, "synthetic-model-1", "synthetic-model-2"),
		"cap":       yamlWith(t, "max_changed_files: 20", "max_changed_files: 21"),
		"toolchain": yamlWith(t, "toolchain: go", "toolchain: python_uv"),
		"private":   yamlWith(t, "private_repo: false", "private_repo: true"),
		"path":      yamlWith(t, "      - go.mod\n", "      - go.work\n"),
	} {
		set, err := ParseProfiles(doc, reg)
		if err != nil {
			t.Fatal(name, err)
		}
		p, _ := set.Lookup("lane-a")
		if p.Digest() == base.Digest() {
			t.Fatalf("changing %s did not change the digest", name)
		}
	}
}

func TestDigestCoversTheToolchainRow(t *testing.T) {
	p := mustProfile(t)
	before := p.Digest()
	row := toolchainTable["go"]
	changed := row
	changed.TestTemplate = []string{"go", "test", TargetsToken}
	toolchainTable["go"] = changed
	defer func() { toolchainTable["go"] = row }()
	if p.Digest() == before {
		t.Fatal("a toolchain table change did not change the profile digest")
	}
}

func TestLookupRefusesUnknownAndReturnsCopies(t *testing.T) {
	set, _ := ParseProfiles([]byte(goodProfileYAML), supportedRegistry(t))
	if _, err := set.Lookup("missing"); err == nil || reasonOf(t, err) != ReasonProfileUnknown {
		t.Fatalf("unknown profile: %v", err)
	}
	p, _ := set.Lookup("lane-a")
	p.ProtectedPaths[0] = "changed"
	q, _ := set.Lookup("lane-a")
	if q.ProtectedPaths[0] == "changed" {
		t.Fatal("Lookup returned the set's own slice")
	}
}
