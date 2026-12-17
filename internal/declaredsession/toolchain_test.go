package declaredsession

import (
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
)

const pinnedCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

const toolchainFixture = "sessions:\n" +
	"  - name: automated-citadel\n" +
	"    harness: codex\n" +
	"    command: [harness, exec, literal]\n" +
	"    cwd: /tmp\n" +
	"    toolchain:\n" +
	"      tools:\n" +
	"        - tool: fixturetool\n" +
	"          constraint: '>=1.4, <2.0'\n" +
	"      flake:\n" +
	"        repo: example-org/example-repo\n" +
	"        commit: " + pinnedCommit + "\n" +
	"        attr: default\n"

func TestConfigDecodesToolchainManifest(t *testing.T) {
	snapshot, err := DecodeConfig([]byte(toolchainFixture))
	if err != nil {
		t.Fatalf("toolchain declaration refused: %v", err)
	}
	declaration, _ := snapshot.Lookup("automated-citadel")
	if declaration.Toolchain == nil || len(declaration.Toolchain.Tools) != 1 {
		t.Fatalf("toolchain manifest lost: %+v", declaration.Toolchain)
	}
	tool := declaration.Toolchain.Tools[0]
	if tool.Name != "fixturetool" || tool.Constraint != ">=1.4, <2.0" {
		t.Fatalf("tool requirement lost: %+v", tool)
	}
	if declaration.Toolchain.Flake == nil || declaration.Toolchain.Flake.Commit != pinnedCommit {
		t.Fatalf("pinned flake lost: %+v", declaration.Toolchain.Flake)
	}
	// A declaration without a toolchain keeps its own revision, and an edit to
	// the toolchain block changes the revision of this declaration only.
	plain, err := DecodeConfig([]byte(fixtureConfig))
	if err != nil || plain.Sessions[0].Toolchain != nil {
		t.Fatalf("declaration without a toolchain changed: %v", err)
	}
	edited := strings.Replace(toolchainFixture, ">=1.4, <2.0", ">=1.5, <2.0", 1)
	other, err := DecodeConfig([]byte(edited))
	if err != nil || other.Sessions[0].Revision == declaration.Revision || other.FileRevision == snapshot.FileRevision {
		t.Fatalf("toolchain edit did not change only this declaration's revision: %v", err)
	}
}

func TestConfigRefusesUnsafeToolchainManifests(t *testing.T) {
	for _, raw := range []string{
		strings.Replace(toolchainFixture, "constraint: '>=1.4, <2.0'", "constraint: latest", 1),
		strings.Replace(toolchainFixture, "tool: fixturetool", "tool: ../escape", 1),
		strings.Replace(toolchainFixture, "commit: "+pinnedCommit, "commit: main", 1),
		strings.Replace(toolchainFixture, "        attr: default\n", "        attr: default\n        version: 1\n", 1),
		strings.Replace(toolchainFixture, "    toolchain:\n", "    toolchains:\n", 1),
		strings.Replace(toolchainFixture, "- tool: fixturetool\n          constraint: '>=1.4, <2.0'\n", "", 1),
	} {
		if _, err := DecodeConfig([]byte(raw)); err == nil {
			t.Fatalf("unsafe toolchain manifest accepted:\n%s", raw)
		}
	}
}

func TestContainerRuntimeBinaryUsesTheNodeRuntimeSelection(t *testing.T) {
	previous := selectContainerRuntime
	t.Cleanup(func() { selectContainerRuntime = previous })

	selectContainerRuntime = func() catalog.ContainerRuntime {
		return catalog.ContainerRuntime{EngineBin: "/fixture/bin/podman"}
	}
	binary, err := containerRuntimeBinary()
	if err != nil || binary != "/fixture/bin/podman" {
		t.Fatalf("containerRuntimeBinary() = %q, %v; want the selected engine", binary, err)
	}

	selectContainerRuntime = func() catalog.ContainerRuntime { return catalog.ContainerRuntime{} }
	if _, err := containerRuntimeBinary(); err == nil {
		t.Fatal("an empty runtime selection was accepted")
	}
}
