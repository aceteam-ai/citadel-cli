//go:build linux || darwin

package housekeeping

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestGitReadDoesNotInheritCredentialEnvironment(t *testing.T) {
	bin := t.TempDir()
	git := filepath.Join(bin, "git")
	script := `#!/bin/sh
if [ -n "${CITADEL_TEST_SECRET-}" ] || [ -n "${AWS_SECRET_ACCESS_KEY-}" ] ||
   [ -n "${SSH_AUTH_SOCK-}" ] || [ -n "${GIT_TEST_SECRET-}" ] ||
   [ -n "${HOME-}" ]; then
  printf 'leaked\n'
else
  printf 'clean\n'
fi
`
	if err := os.WriteFile(git, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("CITADEL_TEST_SECRET", "synthetic-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-secret")
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "synthetic-socket"))
	t.Setenv("GIT_TEST_SECRET", "synthetic-secret")
	t.Setenv("HOME", t.TempDir())
	got, err := gitRead(context.Background(), t.TempDir(), 32, "status")
	if err != nil || got != "clean\n" {
		t.Fatalf("git child inherited unrelated environment: output=%q err=%v", got, err)
	}
}
