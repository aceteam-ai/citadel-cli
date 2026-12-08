package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestManifestValidateRejectsUnsafeToolAndFlakeShapes(t *testing.T) {
	valid := Manifest{Tools: []Tool{{Name: "fixturetool", Constraint: ">=1.4"}}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid manifest refused: %v", err)
	}
	for _, manifest := range []Manifest{
		{Tools: []Tool{{Name: "../escape", Constraint: ">=1.4"}}},
		{Tools: []Tool{{Name: "fixturetool", Constraint: ""}}},
		{Tools: []Tool{{Name: "fixturetool", Constraint: "latest"}}},
		{Tools: []Tool{{Name: "", Constraint: "*"}}},
		{Tools: make([]Tool, MaxTools+1)},
		{Tools: []Tool{{Name: "fixturetool", Constraint: "*"}}, Flake: &Flake{Repo: "example-org/example-repo", Commit: "main"}},
		{Tools: []Tool{{Name: "fixturetool", Constraint: "*"}}, Flake: &Flake{Repo: "org/repo/extra", Commit: strings.Repeat("a", 40)}},
		{Tools: []Tool{{Name: "fixturetool", Constraint: "*"}}, Flake: &Flake{Repo: "example-org/example-repo", Commit: strings.Repeat("a", 40), Attr: "#default"}},
		{Tools: nil, Flake: &Flake{Repo: "example-org/example-repo", Commit: strings.Repeat("a", 40)}},
	} {
		if err := manifest.Validate(); err == nil {
			t.Fatalf("manifest %+v accepted", manifest)
		}
	}
}

func TestManifestValidateRejectsUnknownYAMLKeys(t *testing.T) {
	raw := "tools:\n  - tool: fixturetool\n    constraint: '>=1.4'\n    version: 1.4\n"
	if _, err := DecodeManifest([]byte(raw)); err == nil {
		t.Fatal("manifest with an undeclared key decoded")
	}
	ok := "tools:\n  - tool: fixturetool\n    constraint: '>=1.4'\nflake:\n  repo: example-org/example-repo\n  commit: " + strings.Repeat("a", 40) + "\n  attr: default\n"
	manifest, err := DecodeManifest([]byte(ok))
	if err != nil {
		t.Fatalf("valid manifest refused: %v", err)
	}
	if manifest.Flake == nil || manifest.Flake.Commit != strings.Repeat("a", 40) || manifest.Flake.Attr != "default" {
		t.Fatalf("flake not decoded: %+v", manifest.Flake)
	}
}

func TestPinnedRefRequiresCommitNotBranch(t *testing.T) {
	flake := Flake{Repo: "example-org/example-repo", Commit: strings.Repeat("a", 40), Attr: "devShell"}
	ref, attr, err := PinnedRef(flake)
	if err != nil || ref != "github:example-org/example-repo/"+strings.Repeat("a", 40) || attr != "devShell" {
		t.Fatalf("PinnedRef() = %q, %q, %v", ref, attr, err)
	}
	blank := flake
	blank.Attr = ""
	if _, attr, err := PinnedRef(blank); err != nil || attr != "default" {
		t.Fatalf("default attribute lost: %q %v", attr, err)
	}
	for _, unpinned := range []Flake{
		{Repo: "example-org/example-repo", Commit: "main"},
		{Repo: "example-org/example-repo", Commit: strings.Repeat("a", 7)},
		{Repo: "example-org/example-repo"},
		{Repo: "", Commit: strings.Repeat("a", 40)},
	} {
		if _, _, err := PinnedRef(unpinned); !errors.Is(err, ErrUnpinnedFlake) {
			t.Fatalf("unpinned flake %+v accepted: %v", unpinned, err)
		}
	}
}

// fixturePath writes one executable stub into a temporary directory and
// returns that directory as a PATH entry.
func fixturePath(t *testing.T, name, output string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture PATH stubs use a shell script")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' '" + output + "'\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCheckSatisfiedAgainstFixturePath(t *testing.T) {
	dir := fixturePath(t, "fixturetool", "fixturetool 1.4.2")
	resolver := NewHostResolver(HostResolverConfig{PATH: []string{dir}})
	manifest := Manifest{Tools: []Tool{{Name: "fixturetool", Constraint: ">=1.4, <2.0"}}}
	report, err := Check(context.Background(), &manifest, resolver)
	if err != nil {
		t.Fatalf("check refused: %v", err)
	}
	if !report.Satisfied || report.Runtime != "host" || len(report.Diff()) != 0 {
		t.Fatalf("satisfied runtime reported as unsatisfied: %+v", report)
	}
}

func TestCheckReportsMissingAndVersionDiff(t *testing.T) {
	dir := fixturePath(t, "fixturetool", "fixturetool 0.9.1")
	resolver := NewHostResolver(HostResolverConfig{PATH: []string{dir}})
	manifest := Manifest{Tools: []Tool{
		{Name: "fixturetool", Constraint: ">=1.4"},
		{Name: "absenttool", Constraint: "*"},
	}}
	report, err := Check(context.Background(), &manifest, resolver)
	if err != nil {
		t.Fatalf("check refused: %v", err)
	}
	if report.Satisfied {
		t.Fatal("unsatisfied runtime reported as satisfied")
	}
	diff := report.Diff()
	if len(diff) != 2 {
		t.Fatalf("diff did not carry both findings: %+v", diff)
	}
	var wrongVersion, missing bool
	for _, finding := range diff {
		switch finding.Tool {
		case "fixturetool":
			wrongVersion = finding.Status == StatusVersionMismatch && finding.Found == "0.9.1" && finding.Constraint == ">=1.4"
		case "absenttool":
			missing = finding.Status == StatusMissing
		}
	}
	if !wrongVersion || !missing {
		t.Fatalf("diff did not classify the tool states: %+v", diff)
	}
}

func TestCheckAgainstFixtureImageManifest(t *testing.T) {
	manifest := Manifest{Tools: []Tool{
		{Name: "fixturetool", Constraint: "^1.4"},
		{Name: "othertool", Constraint: ">=3"},
		{Name: "absenttool", Constraint: "*"},
	}}
	resolver := NewImageResolver(ImageResolverConfig{
		Image:    "fixture-image:1",
		Manifest: map[string]string{"fixturetool": "1.4.2", "othertool": "2.0.0"},
	})
	report, err := Check(context.Background(), &manifest, resolver)
	if err != nil {
		t.Fatalf("check refused: %v", err)
	}
	if report.Runtime != "image" || report.Satisfied {
		t.Fatalf("fixture image manifest reported satisfied: %+v", report)
	}
	states := map[string]Status{}
	for _, finding := range report.Findings {
		states[finding.Tool] = finding.Status
	}
	if states["fixturetool"] != StatusSatisfied || states["othertool"] != StatusVersionMismatch || states["absenttool"] != StatusMissing {
		t.Fatalf("fixture image states wrong: %+v", states)
	}
	// The satisfied finding must still be reported, so an operator can see what
	// the image already provides.
	if len(report.Findings) != 3 {
		t.Fatalf("report dropped a finding: %+v", report.Findings)
	}
}

func TestCheckUsesImageProbeWhenManifestHasNoEntry(t *testing.T) {
	calls := 0
	resolver := NewImageResolver(ImageResolverConfig{
		Image: "fixture-image:1",
		Probe: func(_ context.Context, image, tool string) (string, bool, error) {
			calls++
			if image == "" || tool != "fixturetool" {
				t.Fatalf("probe called with %q, %q", image, tool)
			}
			return "fixturetool 1.4.2", true, nil
		},
	})
	manifest := Manifest{Tools: []Tool{{Name: "fixturetool", Constraint: ">=1.4"}}}
	report, err := Check(context.Background(), &manifest, resolver)
	if err != nil || !report.Satisfied || calls != 1 {
		t.Fatalf("probe-backed check failed: %+v %v calls=%d", report, err, calls)
	}
}

func TestCheckRefusesUnusableManifestAndResolverFailure(t *testing.T) {
	if _, err := Check(context.Background(), nil, NewHostResolver(HostResolverConfig{})); err == nil {
		t.Fatal("nil manifest accepted")
	}
	resolver := NewImageResolver(ImageResolverConfig{Image: "fixture", Probe: func(context.Context, string, string) (string, bool, error) {
		return "", false, errors.New("fixture runtime unavailable")
	}})
	manifest := Manifest{Tools: []Tool{{Name: "fixturetool", Constraint: "*"}}}
	if _, err := Check(context.Background(), &manifest, resolver); !errors.Is(err, ErrResolver) {
		t.Fatalf("resolver failure not wrapped: %v", err)
	}
	if _, err := Check(context.Background(), &manifest, nil); err == nil {
		t.Fatal("nil resolver accepted")
	}
}
