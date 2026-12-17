package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/toolchain"
	"github.com/spf13/cobra"
)

func declaredToolchainRoot(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	root := &cobra.Command{Use: "fixture", PersistentPreRun: func(*cobra.Command, []string) {}}
	root.AddCommand(newDeclaredSessionsCommand(func(string) (declaredLifecycle, func() error, error) {
		t.Fatal("the toolchain verbs must not open the session lifecycle")
		return nil, nil, nil
	}))
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	return root, &output
}

func TestDeclaredToolchainVerbsExistAndValidateArguments(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	root, _ := declaredToolchainRoot(t)
	for _, path := range [][]string{{"sessions", "toolchain", "check"}, {"sessions", "toolchain", "ensure"}} {
		found, _, err := root.Find(path)
		if err != nil || found == nil || !strings.HasSuffix(found.Name(), path[len(path)-1]) {
			t.Fatalf("toolchain verb %v is not wired: %v", path, err)
		}
	}
	// A name that is not a declared session name is refused before any store is
	// opened, and an unknown ensure mode is refused before anything runs.
	root.SetArgs([]string{"sessions", "toolchain", "check", "Bad/Name"})
	if err := root.Execute(); err == nil {
		t.Fatal("invalid session name accepted")
	}
	root.SetArgs([]string{"sessions", "toolchain", "ensure", "fixture", "--mode", "upgrade"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("unknown ensure mode not refused: %v", err)
	}
}

func TestDeclaredToolchainPreflightSkipsDeclarationsWithoutAManifest(t *testing.T) {
	if err := declaredToolchainPreflight(context.Background(), declaredsession.Declaration{Name: "fixture"}); err != nil {
		t.Fatalf("declaration without a manifest was refused: %v", err)
	}
}

// TestDeclaredToolchainCheckReportsDiffForAbsentTool is the operator-facing
// regression: an absent tool produces a non-zero result and a diff naming it.
func TestDeclaredToolchainCheckReportsDiffForAbsentTool(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("declared session storage is Linux")
	}
	t.Setenv("CITADEL_NODE_DIR", "")
	dir := declaredCommandTempDir(t)
	raw := "sessions:\n" +
		"  - name: fixture\n" +
		"    harness: codex\n" +
		"    command: [harness, exec, literal]\n" +
		"    cwd: /tmp\n" +
		"    toolchain:\n" +
		"      tools:\n" +
		"        - tool: citadel-absent-fixture-tool\n" +
		"          constraint: '>=1.0'\n"
	if err := os.WriteFile(filepath.Join(dir, "sessions.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	root, output := declaredToolchainRoot(t)
	root.SetArgs([]string{"sessions", "toolchain", "check", "fixture", "--node-config-dir", dir})
	err := root.Execute()
	if !errors.Is(err, declaredsession.ErrToolchainUnsatisfied) {
		t.Fatalf("absent tool did not refuse: %v", err)
	}
	if !strings.Contains(output.String(), string(toolchain.StatusMissing)) || !strings.Contains(output.String(), "citadel-absent-fixture-tool") {
		t.Fatalf("report did not carry the diff: %s", output.String())
	}
}
