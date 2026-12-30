//go:build !windows

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runComputerUse(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	c := newComputerUseCommand(func() string { return dir })
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func TestComputerUseTargetAddAndCheckRefuseWhileOff(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tok, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runComputerUse(t, dir, "target", "add", "g1", "--address", "192.0.2.10", "--pin", strings.Repeat("ab", 32), "--token-file", tok)
	if err == nil || !strings.Contains(err.Error(), "computer use is off") {
		t.Fatalf("add while off = %v", err)
	}
	if _, err = runComputerUse(t, dir, "target", "check", "g1"); err == nil || !strings.Contains(err.Error(), "computer use is off") {
		t.Fatalf("check while off = %v", err)
	}
	if out, err := runComputerUse(t, dir, "target", "list"); err != nil || !strings.Contains(out, "No targets") {
		t.Fatalf("list while off = %q, %v", out, err)
	}
}

func TestComputerUseAddRefusesMissingTokenFileOnceEnabled(t *testing.T) {
	dir := t.TempDir()
	c := newPermissionComputerUseCommand(func() string { return dir })
	c.SetArgs([]string{"enable"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	add, err := runComputerUse(t, dir, "target", "add", "g1", "--address", "192.0.2.10", "--pin", strings.Repeat("ab", 32), "--token-file", "/nonexistent/tok")
	if err == nil || strings.Contains(add, "added") {
		t.Fatalf("add with a missing token file = %q, %v", add, err)
	}
}
