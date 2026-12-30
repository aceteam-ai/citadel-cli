package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceIndexDefaultsOn(t *testing.T) {
	if LoadWorkspaceIndexFrom(t.TempDir(), "").Disabled {
		t.Fatal("no file must mean the workspace is indexed")
	}
}

func TestWorkspaceIndexRoundTripAndPrecedence(t *testing.T) {
	primary, legacy := t.TempDir(), t.TempDir()
	if err := SaveWorkspaceIndex(legacy, &WorkspaceIndex{Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if !LoadWorkspaceIndexFrom(primary, legacy).Disabled {
		t.Fatal("legacy opt-out must be read when the primary has none")
	}
	if err := SaveWorkspaceIndex(primary, &WorkspaceIndex{Disabled: false}); err != nil {
		t.Fatal(err)
	}
	if LoadWorkspaceIndexFrom(primary, legacy).Disabled {
		t.Fatal("the primary dir must win over the legacy dir")
	}
}

func TestWorkspaceIndexDamagedFileCountsAsOff(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, workspaceIndexFile), []byte("disabled: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !LoadWorkspaceIndexFrom(dir).Disabled {
		t.Fatal("an unparseable opt-out file must not index")
	}
}
