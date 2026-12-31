//go:build linux

package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWithExternalLaunchersBlocked(t *testing.T) {
	session := t.TempDir()
	// A restored profile's stale copy is replaced, not trusted.
	stale := filepath.Join(session, noExternalDirName)
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "xdg-open"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	env, err := withExternalLaunchersBlocked([]string{"HOME=/h", "PATH=/usr/bin:/bin"}, session)
	if err != nil {
		t.Fatal(err)
	}
	if len(env) != 2 || env[0] != "HOME=/h" || env[1] != "PATH="+stale+":/usr/bin:/bin" {
		t.Fatalf("env = %q", env)
	}
	for _, name := range externalLaunchers {
		target, err := filepath.EvalSymlinks(filepath.Join(stale, name))
		if err != nil || filepath.Base(target) != "false" {
			t.Fatalf("%s resolves to %q, %v", name, target, err)
		}
	}
	if fi, err := os.Stat(stale); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("launcher dir mode: %v, %v", fi, err)
	}

	env, err = withExternalLaunchersBlocked([]string{"HOME=/h"}, session)
	if err != nil {
		t.Fatal(err)
	}
	if last := env[len(env)-1]; !strings.HasPrefix(last, "PATH="+stale+":") || !strings.HasSuffix(last, ":/usr/bin:/bin") {
		t.Fatalf("unset PATH = %q", last)
	}
}

func TestLinuxEnablesEffectGuardWithItsNativeProof(t *testing.T) {
	// TestCobrowseRealBrowserExternalProtocolBlocked is the proof; flipping
	// this off again must be deliberate.
	if !externalProtocolLaunchProven() {
		t.Fatal("Linux effect guard is refused although its blocked-launch fixture exists")
	}
}
