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
