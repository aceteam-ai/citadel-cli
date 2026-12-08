//go:build !windows

package agentsprobe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeBinary(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestProbeBinaryRunsOnlyVersionOnAFakeBinary(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "args")
	writeFakeBinary(t, dir, "fakeharness", `echo "$@" > `+marker+`; echo "fakeharness 3.4.5"`)
	res, err := ProbeBinary(context.Background(), "fakeharness", Options{PathEnv: dir})
	if err != nil || !res.Installed || res.Version != "3.4.5" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	got, _ := os.ReadFile(marker)
	if strings.TrimSpace(string(got)) != "--version" {
		t.Fatalf("binary ran with %q, want only --version", got)
	}
}

// The command ProbeBinary builds for a root caller must carry the drop: this is
// the same buildVersionCmd the vendor probe uses, fed by OptionsForUID.
func TestRootProbeOptionsProduceADroppedCommand(t *testing.T) {
	t.Setenv("HARNESS_PROBE_SENTINEL", "must-not-leak")
	opts, err := OptionsForUID(0, func() (Target, error) {
		return Target{Username: "owner", UID: 4321, GID: 8765, HomeDir: "/home/owner", PathEnv: "/home/owner/bin"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := buildVersionCmd(context.Background(), "/home/owner/bin/opencode", opts)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil ||
		cmd.SysProcAttr.Credential.Uid != 4321 || cmd.SysProcAttr.Credential.Gid != 8765 {
		t.Fatalf("no privilege drop on the command: %+v", cmd.SysProcAttr)
	}
	if !cmd.SysProcAttr.Setpgid || cmd.Cancel == nil {
		t.Error("process-group kill is not installed")
	}
	if strings.Contains(strings.Join(cmd.Env, "\n"), "HARNESS_PROBE_SENTINEL") {
		t.Errorf("worker environment leaked into the child: %v", cmd.Env)
	}
	if cmd.Dir != "/home/owner" {
		t.Errorf("cmd.Dir = %q", cmd.Dir)
	}
}

func TestProbeBinaryRefusesUnsafeBinaryAsRootWithoutDrop(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil { // writable by others whoever owns it
		t.Fatal(err)
	}
	ran := filepath.Join(dir, "ran")
	writeFakeBinary(t, dir, "fakeroot", `touch `+ran+`; echo "fakeroot 1.2.3"`)
	old := geteuid
	geteuid = func() int { return 0 }
	defer func() { geteuid = old }()

	res, err := ProbeBinary(context.Background(), "fakeroot", Options{PathEnv: dir})
	if err != nil || !res.Installed || res.Version != "" || !strings.Contains(res.VersionError, "refused") {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if strings.Contains(res.VersionError, dir) {
		t.Error("refusal text names a path")
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the binary was executed as root")
	}

	// The same binary is probed normally for a non-root caller, and for a root
	// caller that drops privileges.
	geteuid = func() int { return 1000 }
	if res, _ := ProbeBinary(context.Background(), "fakeroot", Options{PathEnv: dir}); res.Version != "1.2.3" {
		t.Fatalf("non-root probe = %+v", res)
	}
}

func TestResolveForRootExecAcceptsRootOwnedSystemBinary(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("owner check is only meaningful for the file's real owner")
	}
	if _, r := resolveForRootExec("/bin/sh"); r != "" {
		t.Skipf("/bin/sh is not root-owned and private on this host: %s", r)
	}
	tmp := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(tmp, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, r := resolveForRootExec(tmp); r == "" {
		t.Error("a binary owned by a non-root user must be refused for root")
	}
}

// rootOwnedBinary returns a resolved, root-owned, non-writable system binary,
// or skips the test.
func rootOwnedBinary(t *testing.T) string {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("owner check is only meaningful for the file's real owner")
	}
	resolved, r := resolveForRootExec("/bin/sh")
	if r != "" {
		t.Skipf("no root-owned private binary on this host: %s", r)
	}
	return resolved
}

func asRoot(t *testing.T) {
	t.Helper()
	old := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = old })
}

func capturePath(t *testing.T) *string {
	t.Helper()
	var got string
	old := probeExec
	probeExec = func(_ context.Context, path string, _ Options) (string, string) {
		got = path
		return "9.9.9", ""
	}
	t.Cleanup(func() { probeExec = old })
	return &got
}

// A link in a user-writable directory that points at a root-owned binary passes
// the root check on its target, and the probe then runs the resolved target, not
// the link: the link's directory is never part of what root executes.
func TestProbeBinaryAsRootExecsTheResolvedPathOnly(t *testing.T) {
	target := rootOwnedBinary(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linkedharness")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	asRoot(t)
	got := capturePath(t)

	res, err := ProbeBinary(context.Background(), "linkedharness", Options{PathEnv: dir})
	if err != nil || !res.Installed || res.Version != "9.9.9" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if *got != target {
		t.Fatalf("executed %q, want the resolved path %q", *got, target)
	}
	if strings.HasPrefix(*got, dir) {
		t.Fatalf("executed a path under the writable link directory: %q", *got)
	}
}

// A link whose target is not root-owned is refused and nothing runs.
func TestProbeBinaryAsRootRefusesLinkToUserOwnedTarget(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "real", "echo x")
	link := filepath.Join(dir, "linkedharness")
	if err := os.Symlink(filepath.Join(dir, "real"), link); err != nil {
		t.Fatal(err)
	}
	asRoot(t)
	got := capturePath(t)
	res, _ := ProbeBinary(context.Background(), "linkedharness", Options{PathEnv: dir})
	if !strings.Contains(res.VersionError, "refused") || *got != "" {
		t.Fatalf("res=%+v executed=%q", res, *got)
	}
}

// Non-root callers (and root that drops) still exec the path the lookup found.
func TestProbeBinaryNonRootExecsTheLookupPath(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "plain", "echo x")
	link := filepath.Join(dir, "linkedharness")
	if err := os.Symlink(filepath.Join(dir, "plain"), link); err != nil {
		t.Fatal(err)
	}
	got := capturePath(t)
	if _, err := ProbeBinary(context.Background(), "linkedharness", Options{PathEnv: dir}); err != nil {
		t.Fatal(err)
	}
	if *got != link {
		t.Fatalf("executed %q, want %q", *got, link)
	}
}

func TestProbeBinarySkipsRelativePathEntries(t *testing.T) {
	dir := t.TempDir()
	writeFakeBinary(t, dir, "relharness", `echo "relharness 1.2.3"`)
	t.Chdir(filepath.Dir(dir))
	rel := filepath.Base(dir)

	// Only relative entries: nothing is found, with an explicit PATH or the process PATH.
	for name, opts := range map[string]Options{
		"explicit relative":     {PathEnv: rel},
		"dot":                   {PathEnv: "."},
		"empty entry":           {PathEnv: ":"},
		"relative before empty": {PathEnv: rel + string(os.PathListSeparator) + "./" + rel},
	} {
		res, err := ProbeBinary(context.Background(), "relharness", opts)
		if err != nil || res.Installed {
			t.Errorf("%s: res=%+v err=%v, want not installed", name, res, err)
		}
	}
	t.Setenv("PATH", rel)
	if res, _ := ProbeBinary(context.Background(), "relharness", Options{}); res.Installed {
		t.Error("process PATH relative entry was searched")
	}

	// An absolute entry later in the list is still found, and via an absolute path.
	got := capturePath(t)
	res, _ := ProbeBinary(context.Background(), "relharness", Options{PathEnv: rel + string(os.PathListSeparator) + dir})
	if !res.Installed || !filepath.IsAbs(*got) || *got != filepath.Join(dir, "relharness") {
		t.Fatalf("res=%+v executed=%q", res, *got)
	}
}

// fakeOwners makes statOwner report the given (uid, mode) per path and a
// root-owned 0755 entry for everything else.
func fakeOwners(t *testing.T, owners map[string][2]uint32) {
	t.Helper()
	old := statOwner
	statOwner = func(p string) (uint32, os.FileMode, error) {
		if o, ok := owners[p]; ok {
			return o[0], os.FileMode(o[1]), nil
		}
		return 0, 0o755, nil
	}
	t.Cleanup(func() { statOwner = old })
}

func resolvedTempFile(t *testing.T) (string, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "bin")
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, file
}

// Each predicate of the root check refuses on its own: only one thing is wrong
// in each case, and the control case with nothing wrong passes.
func TestResolveForRootExecEachPredicateRefusesAlone(t *testing.T) {
	dir, file := resolvedTempFile(t)
	parent := filepath.Dir(dir)

	fakeOwners(t, nil)
	if got, r := resolveForRootExec(file); r != "" || got != file {
		t.Fatalf("control: got=%q reason=%q", got, r)
	}
	cases := map[string]map[string][2]uint32{
		"file owned by another uid in a private dir": {file: {1000, 0o755}},
		"file group-writable":                        {file: {0, 0o775}},
		"file world-writable":                        {file: {0, 0o757}},
		"parent dir owned by another uid":            {dir: {1000, 0o755}},
		"parent dir group-writable":                  {dir: {0, 0o775}},
		"grandparent group-writable":                 {parent: {0, 0o775}},
		"grandparent owned by another uid":           {parent: {1000, 0o755}},
	}
	for name, owners := range cases {
		fakeOwners(t, owners)
		if _, r := resolveForRootExec(file); r == "" {
			t.Errorf("%s: accepted", name)
		}
	}
	fakeOwners(t, nil)
	statOwner = func(string) (uint32, os.FileMode, error) { return 0, 0, errNoOwner }
	if _, r := resolveForRootExec(file); r == "" {
		t.Error("a stat failure must refuse")
	}
}
