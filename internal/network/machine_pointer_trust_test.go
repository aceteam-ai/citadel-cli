package network

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// overrideMachineDirACL swaps the per-OS machine dir ACL check for a test.
func overrideMachineDirACL(t *testing.T, acl func(string) error) {
	t.Helper()
	prev := checkMachineDirACL
	checkMachineDirACL = acl
	t.Cleanup(func() { checkMachineDirACL = prev })
}

// TestUntrustedMachineStatePointerIsIgnored: a state-dir pointer in a machine
// config dir that fails the ACL rule (on Windows, a %ProgramData%\Citadel
// another user created) never steers node state.
func TestUntrustedMachineStatePointerIsIgnored(t *testing.T) {
	machine := filepath.Join(t.TempDir(), "Citadel")
	planted := t.TempDir()
	prev := globalConfigDirForState
	globalConfigDirForState = func() string { return machine }
	t.Cleanup(func() { globalConfigDirForState = prev })

	// Missing machine dir: nothing to read, and the ACL is not consulted.
	overrideMachineDirACL(t, func(string) error { return errors.New("acl must not be read") })
	if got := readTrustedMachineStatePointer(); got != "" {
		t.Fatalf("missing dir yielded %q", got)
	}

	if err := os.MkdirAll(machine, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(machine, machineStatePointerFile), []byte(planted+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	overrideMachineDirACL(t, func(string) error { return errors.New("writable by a non-administrator") })
	if got := readTrustedMachineStatePointer(); got != "" {
		t.Fatalf("untrusted pointer was used: %q", got)
	}

	overrideMachineDirACL(t, func(string) error { return nil })
	if got := readTrustedMachineStatePointer(); got != planted {
		t.Fatalf("trusted pointer = %q, want %q", got, planted)
	}
}

// TestUntrustedMachineConfigYAMLIsNotACandidate: the machine-wide config.yaml
// follows the same trust rule as the pointer.
func TestUntrustedMachineConfigYAMLIsNotACandidate(t *testing.T) {
	node, machine := t.TempDir(), t.TempDir()
	restore, err := OverrideStateDirectoriesForTesting(node, machine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := restore(); err != nil {
			t.Error(err)
		}
	})

	overrideMachineDirACL(t, func(string) error { return errors.New("owned by a non-administrator") })
	if got := machineConfigYAMLCandidate(); got != "" {
		t.Fatalf("untrusted machine config.yaml offered: %q", got)
	}
	overrideMachineDirACL(t, func(string) error { return nil })
	if got := machineConfigYAMLCandidate(); got != filepath.Join(machine, "config.yaml") {
		t.Fatalf("trusted machine config.yaml = %q", got)
	}
}
