package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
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

func TestHostProbeRejectsWritableToolAndDirectory(t *testing.T) {
	dir := fixturePath(t, "fixturetool", "fixturetool 1.4.2")
	if _, err := lookExecutable([]string{dir}, "fixturetool"); err != nil {
		t.Fatalf("owned fixture refused: %v", err)
	}
	tool := filepath.Join(dir, "fixturetool")
	if err := os.Chmod(tool, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := lookExecutable([]string{dir}, "fixturetool"); err == nil {
		t.Fatal("group-writable probe tool accepted")
	}
	if err := os.Chmod(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := lookExecutable([]string{dir}, "fixturetool"); err == nil {
		t.Fatal("group-writable probe directory accepted")
	}
}

func TestHostProbeAcceptsTrustedSymlinkAndRejectsWritableLinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink ownership check uses Unix")
	}
	targetDir := fixturePath(t, "fixturetool", "fixturetool 1.4.2")
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "fixturetool")
	target := filepath.Join(targetDir, "fixturetool")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if got, err := lookExecutable([]string{linkDir}, "fixturetool"); err != nil || got != target {
		t.Fatalf("trusted symlink resolved to %q: %v", got, err)
	}
	if err := os.Chmod(linkDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := lookExecutable([]string{linkDir}, "fixturetool"); err == nil {
		t.Fatal("writable link parent accepted")
	}
}

func TestHostProbeAcceptsTrustedSymlinkedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink ownership check uses Unix")
	}
	targetDir := fixturePath(t, "fixturetool", "fixturetool 1.4.2")
	linkDir := t.TempDir()
	if err := os.Symlink(targetDir, filepath.Join(linkDir, "profile")); err != nil {
		t.Fatal(err)
	}
	got, err := lookExecutable([]string{filepath.Join(linkDir, "profile")}, "fixturetool")
	if err != nil || got != filepath.Join(targetDir, "fixturetool") {
		t.Fatalf("trusted profile bin resolved to %q: %v", got, err)
	}
}

func TestEngineProbeEnvKeepsRuntimeSelectionWithoutWorkerSecrets(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "fixture-context")
	t.Setenv("CONTAINER_HOST", "unix:///fixture/socket")
	t.Setenv("WORKER_SECRET", "must-not-pass")
	env := engineProbeEnv("/fixture/bin")
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "DOCKER_CONTEXT=fixture-context") || !strings.Contains(joined, "CONTAINER_HOST=unix:///fixture/socket") {
		t.Fatalf("engine selection missing: %q", env)
	}
	if strings.Contains(joined, "WORKER_SECRET") || strings.Contains(joined, "must-not-pass") {
		t.Fatalf("worker secret leaked into probe: %q", env)
	}
}

func TestHostProbeBoundsOutputEnvironmentAndChildLifetime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	tool := filepath.Join(dir, "fixturetool")
	script := "#!/bin/sh\nprintf '%s' \"$ACETEAM_PROBE_SECRET\"\ni=0\nwhile [ $i -lt 10000 ]; do printf x; i=$((i+1)); done\n/bin/sleep 30 &\nwait\n"
	if err := os.WriteFile(tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACETEAM_PROBE_SECRET", "must-not-inherit")
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := runVersionProbe(ctx, time.Second, dir, tool); err == nil {
		t.Fatal("timed-out child probe succeeded")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("child holding the probe pipe blocked past its deadline")
	}
	// A completed probe returns at most one bounded banner per output stream.
	short := filepath.Join(dir, "shorttool")
	if err := os.WriteFile(short, []byte("#!/bin/sh\nprintf '%s' \"$ACETEAM_PROBE_SECRET\"\ni=0\nwhile [ $i -lt 10000 ]; do printf x; i=$((i+1)); done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runVersionProbe(context.Background(), 5*time.Second, dir, short)
	if err != nil || strings.Contains(out, "must-not-inherit") || len(out) > maxProbeOutput {
		t.Fatalf("unbounded or inherited probe output: len=%d err=%v", len(out), err)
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

func TestImageProbePinsHardenedArgvAndTreatsExit127AsMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture engine uses a shell script")
	}
	dir := t.TempDir()
	record := filepath.Join(dir, "argv")
	envRecord := filepath.Join(dir, "engine-env")
	engine := filepath.Join(dir, "fixture-engine")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + record + "'\nprintf '%s|%s|%s' \"$DOCKER_CONTEXT\" \"$CONTAINER_HOST\" \"${WORKER_SECRET-unset}\" > '" + envRecord + "'\nexit 127\n"
	if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_CONTEXT", "fixture-context")
	t.Setenv("CONTAINER_HOST", "unix:///fixture/socket")
	t.Setenv("WORKER_SECRET", "must-not-pass")
	manifest := Manifest{Tools: []Tool{{Name: "fixturetool", Constraint: ">=1.4"}}}
	resolver := NewImageResolver(ImageResolverConfig{Image: "fixture-image:1", Probe: ImageProbe("fixture-engine")})
	report, err := Check(context.Background(), &manifest, resolver)
	if err != nil {
		t.Fatalf("check refused a clean not-found exit: %v", err)
	}
	diff := report.Diff()
	if len(diff) != 1 || diff[0].Tool != "fixturetool" || diff[0].Status != StatusMissing {
		t.Fatalf("exit 127 did not produce a missing finding: %+v", diff)
	}
	if report.Satisfied || !strings.HasPrefix(report.Refusal(), ReasonToolchainUnsatisfied) {
		t.Fatalf("exit 127 did not refuse with the toolchain reason: %q", report.Refusal())
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	want := imageProbeArgs("fixturetool", "fixture-image:1")
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("probe argv = %q; want %q", argv, want)
	}
	engineEnv, err := os.ReadFile(envRecord)
	if err != nil || string(engineEnv) != "fixture-context|unix:///fixture/socket|unset" {
		t.Fatalf("engine selection or secret boundary changed: %q: %v", engineEnv, err)
	}
	joined := " " + strings.Join(argv, " ") + " "
	for _, flag := range []string{"--network none", "--cap-drop ALL", "--security-opt no-new-privileges", "--read-only", "--pull never", "--pids-limit"} {
		if !strings.Contains(joined, " "+flag) {
			t.Fatalf("probe argv lost isolation flag %q: %q", flag, argv)
		}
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
