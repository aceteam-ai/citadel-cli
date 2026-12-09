// Tests for the #2067 workspace-env follow-ups in cmd/:
//   - the worker exports its resolved --workspace into CITADEL_WORKSPACE so
//     every compose path (status collector, llamacpp model swap) sees the same
//     absolute workspace the file-operation handlers use (flag parity);
//   - read-only health probes resolve the workspace with NO side effects: no
//     MkdirAll, no stderr warning.
package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unresolvableWorkspace returns a CITADEL_WORKSPACE value nested under a
// regular FILE, so resolveWorkspaceDir's MkdirAll fails and workspace
// resolution yields "" (aceteam-ai/citadel-cli#2067 fail-closed setups).
func unresolvableWorkspace(t *testing.T) string {
	t.Helper()
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(blocker, "workspace")
}

// withCleanWorkspaceFlag runs fn with the --workspace flag var and
// CITADEL_WORKSPACE restored afterwards.
func withCleanWorkspaceFlag(t *testing.T, fn func()) {
	t.Helper()
	origFlag := workWorkspaceDir
	origEnv, hadEnv := os.LookupEnv("CITADEL_WORKSPACE")
	workWorkspaceDir = ""
	defer func() {
		workWorkspaceDir = origFlag
		if hadEnv {
			os.Setenv("CITADEL_WORKSPACE", origEnv)
		} else {
			os.Unsetenv("CITADEL_WORKSPACE")
		}
	}()
	fn()
}

// TestExportWorkspaceEnvPublishesAbsoluteFlagWorkspace: a relative --workspace
// value must be exported as an ABSOLUTE CITADEL_WORKSPACE, so downstream env
// readers (status collector's composeWorkspaceEnv, llamacpp_inference) pass the
// same resolved workspace the worker's file-operation handlers use.
func TestExportWorkspaceEnvPublishesAbsoluteFlagWorkspace(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		os.Unsetenv("CITADEL_WORKSPACE")
		rel := "ws-rel-2067"
		workWorkspaceDir = rel
		exportWorkspaceEnv()
		want, err := filepath.Abs(rel)
		if err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv("CITADEL_WORKSPACE"); got != want {
			t.Errorf("CITADEL_WORKSPACE = %q, want absolute %q", got, want)
		}
	})
}

// TestExportWorkspaceEnvKeepsExistingEnvWithoutFlag: with no --workspace flag,
// an operator-set CITADEL_WORKSPACE must survive untouched.
func TestExportWorkspaceEnvKeepsExistingEnvWithoutFlag(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		t.Setenv("CITADEL_WORKSPACE", "/operator/workspace")
		exportWorkspaceEnv()
		if got := os.Getenv("CITADEL_WORKSPACE"); got != "/operator/workspace" {
			t.Errorf("CITADEL_WORKSPACE = %q, want the operator value untouched", got)
		}
	})
}

// TestWorkspaceDirPathAbsCreatesNothing: the side-effect-free resolver used by
// read-only probes returns the absolute workspace path without creating
// anything on disk.
func TestWorkspaceDirPathAbsCreatesNothing(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		missing := filepath.Join(t.TempDir(), "ws", "nested")
		t.Setenv("CITADEL_WORKSPACE", missing)
		got := workspaceDirPathAbs()
		if got != missing {
			t.Errorf("workspaceDirPathAbs() = %q, want %q", got, missing)
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatal("workspaceDirPathAbs created the workspace directory (side effect on a read path)")
		}
	})
}

// TestBridgeComposeProbeEnvCreatesNothing: the bridge PROBE env builder (the
// `compose ps` container checks only) must not create the workspace directory
// nor warn (aceteam-ai/citadel-cli#2067).
func TestBridgeComposeProbeEnvCreatesNothing(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		missing := filepath.Join(t.TempDir(), "ws")
		t.Setenv("CITADEL_WORKSPACE", missing)
		env := bridgeComposeProbeEnv()
		found := false
		for _, kv := range env {
			if kv == "CITADEL_WORKSPACE="+missing {
				found = true
			}
		}
		if !found {
			t.Errorf("bridgeComposeProbeEnv did not export the resolved workspace: %v", env)
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatal("bridgeComposeProbeEnv created the workspace directory (side effect on a read path)")
		}
	})
}

// TestBridgeComposeUpRefusesUnresolvableWorkspace: bridgeComposeUp must refuse
// a compose up when the workspace cannot be resolved, WITHOUT invoking the
// compose runner at all (aceteam-ai/citadel-cli#2067).
func TestBridgeComposeUpRefusesUnresolvableWorkspace(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		t.Setenv("CITADEL_WORKSPACE", unresolvableWorkspace(t))
		orig := runBridgeCompose
		called := false
		runBridgeCompose = func(ctx context.Context, args ...string) ([]byte, error) {
			called = true
			return nil, nil
		}
		defer func() { runBridgeCompose = orig }()
		if err := bridgeComposeUp(context.Background(), "citadel-services", "x.yml", "x.env"); err == nil {
			t.Fatal("bridgeComposeUp must refuse an unresolvable workspace (#2067)")
		}
		if called {
			t.Fatal("runBridgeCompose must not be called when the workspace is unresolvable")
		}
	})
}

// TestRequireWorkspaceForComposeUp pins the fail-closed guard itself: a
// workspace whose directory cannot be created is refused; a resolvable one
// passes (aceteam-ai/citadel-cli#2067).
func TestRequireWorkspaceForComposeUp(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		t.Setenv("CITADEL_WORKSPACE", unresolvableWorkspace(t))
		if err := requireWorkspaceForComposeUp(); err == nil {
			t.Fatal("requireWorkspaceForComposeUp must refuse an unresolvable workspace (#2067)")
		}
		t.Setenv("CITADEL_WORKSPACE", t.TempDir())
		if err := requireWorkspaceForComposeUp(); err != nil {
			t.Fatalf("a resolvable workspace must pass: %v", err)
		}
	})
}

// TestComposeUpDetachedUncheckedRefusesUnresolvableWorkspace is the
// guard-level check for the module-update up: with an unresolvable workspace
// the function returns the #2067 refusal BEFORE any compose invocation or
// legacy-project cleanup (the latter is an engine call). Stubbing the cleanup
// seam lets us prove it was skipped; the test fails if the guard is moved back
// below the removal.
func TestComposeUpDetachedUncheckedRefusesUnresolvableWorkspace(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		composePath := filepath.Join(t.TempDir(), "services", "meeting.yml")
		if err := os.MkdirAll(filepath.Dir(composePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(composePath, []byte("services: {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CITADEL_WORKSPACE", unresolvableWorkspace(t))
		orig := removeLegacyCitadelProjectFn
		called := false
		removeLegacyCitadelProjectFn = func(string) { called = true }
		defer func() { removeLegacyCitadelProjectFn = orig }()
		err := composeUpDetachedUnchecked("meeting", composePath)
		if err == nil {
			t.Fatal("composeUpDetachedUnchecked must refuse an unresolvable workspace (#2067)")
		}
		if !strings.Contains(err.Error(), "refusing to run compose") {
			t.Fatalf("expected the #2067 workspace refusal before any compose invocation, got: %v", err)
		}
		if called {
			t.Fatal("legacy-project cleanup (an engine call) must not run when the workspace is unresolvable")
		}
	})
}

// TestComposeEnvProbeCreatesNothing: the read-only compose probe env matches
// composeEnv's contract (workspace + host ports) without the mkdir side effect.
func TestComposeEnvProbeCreatesNothing(t *testing.T) {
	withCleanWorkspaceFlag(t, func() {
		missing := filepath.Join(t.TempDir(), "ws")
		t.Setenv("CITADEL_WORKSPACE", missing)
		env := composeEnvProbe()
		found := false
		for _, kv := range env {
			if strings.HasPrefix(kv, "CITADEL_WORKSPACE=") && kv != "CITADEL_WORKSPACE="+missing {
				t.Errorf("composeEnvProbe injected a different workspace: %q", kv)
			}
			if kv == "CITADEL_WORKSPACE="+missing {
				found = true
			}
		}
		if !found {
			t.Errorf("composeEnvProbe did not export the resolved workspace: %v", env)
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatal("composeEnvProbe created the workspace directory (side effect on a read path)")
		}
	})
}
