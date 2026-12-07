//go:build linux

package laneop

import (
	"context"
	"os"
	"strconv"
	"testing"
)

func TestPinnedTargetsIncludeOpencode(t *testing.T) {
	var asked []string
	pinned := pinnedTargets(func(name string, _ uint32) (installedHarness, bool) {
		asked = append(asked, name)
		return installedHarness{path: "/pinned/" + name}, name == "opencode"
	})
	if len(pinned["opencode"]) != 1 || pinned["opencode"][0].path != "/pinned/opencode" {
		t.Fatalf("opencode not pinned: %+v (asked %v)", pinned, asked)
	}
	if len(pinned["codex"])+len(pinned["claude-code"])+len(pinned["qwen"]) != 0 {
		t.Fatalf("an uninstalled harness was pinned: %+v", pinned)
	}
	if got := pinnedTargets(func(string, uint32) (installedHarness, bool) { return installedHarness{}, false }); len(got["opencode"]) != 0 {
		t.Fatalf("pinned a harness that is not installed: %+v", got)
	}
}

// The native install shape: the pane runs the pinned executable itself (a curl
// or Homebrew install, or the npm package after its postinstall linked the
// native binary into place).
func TestOpencodeNativeLaneOnRealProcessTree(t *testing.T) {
	requireProofEnvironment(t)
	ctx := context.Background()
	fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
	pane := tmuxPane{id: "%7", pid: strconv.Itoa(fx.root), session: "$2"}
	pinned := map[string][]installedHarness{"opencode": fx.targets["codex"]}

	t.Run("proof names opencode and a ticket accepts it", func(t *testing.T) {
		facts, err := newBindProver(scriptedTmux("4242", pane), pinned)(ctx, fx.leaf)
		if err != nil || facts.HarnessType != "opencode" || facts.Label != "lane-a" || facts.HarnessPID != strconv.Itoa(fx.harness) {
			t.Fatalf("facts=%+v err=%v", facts, err)
		}
		ticket, err := (&BindTickets{}).Issue(facts, func() bool { return true }, func(context.Context) bool { return true })
		if err != nil || ticket == "" {
			t.Fatalf("ticket refused: %v", err)
		}
	})
	t.Run("a different executable in the pane does not bind as opencode", func(t *testing.T) {
		wrong := map[string][]installedHarness{"opencode": {otherInstall(t, fx.targets["codex"][0])}}
		if facts, err := newBindProver(scriptedTmux("4242", pane), wrong)(ctx, fx.leaf); err == nil || facts != (BindFacts{}) {
			t.Fatalf("a look-alike bound as opencode: %+v", facts)
		}
		if newHarnessVerifier(wrong)(ctx, fx.root, "opencode") {
			t.Fatal("a look-alike verified as opencode")
		}
	})
	t.Run("opencode is not installed", func(t *testing.T) {
		if _, err := newBindProver(scriptedTmux("4242", pane), map[string][]installedHarness{"opencode": nil})(ctx, fx.leaf); err == nil {
			t.Fatal("bound with no pinned opencode")
		}
	})
	t.Run("the verifier answers only for the name it pinned", func(t *testing.T) {
		verify := newHarnessVerifier(pinned)
		if !verify(ctx, fx.root, "opencode") {
			t.Fatal("pinned opencode under the pane root refused")
		}
		for _, harness := range []string{"codex", "claude-code", "qwen", "opencode-ai", "OpenCode", ""} {
			if verify(ctx, fx.root, harness) {
				t.Fatalf("%q accepted by a verifier that only pinned opencode", harness)
			}
		}
	})
	t.Run("the kind resolver names it opencode and never another kind", func(t *testing.T) {
		identity, ok := procIdentityAt(fx.harness)
		if !ok {
			t.Fatal("no harness identity")
		}
		bound := BoundIdentity{TmuxServerPID: "4242", HarnessPID: strconv.Itoa(fx.harness), HarnessStart: identity.start}
		if got := testKindResolver(pinned, nil, "").resolve(ctx, bound); got != "opencode" {
			t.Fatalf("resolved %q, want opencode", got)
		}
	})
	t.Run("bound process recheck covers the opencode lane", func(t *testing.T) {
		identity, ok := procIdentityAt(fx.harness)
		if !ok {
			t.Fatal("no harness identity")
		}
		bound := BoundIdentity{TmuxServerPID: "4242", HarnessPID: strconv.Itoa(fx.harness), HarnessStart: identity.start}
		recheck := NewBoundProcessRechecker(scriptedTmux("4242", pane))
		if !recheck(ctx, pane.pid, bound) {
			t.Fatal("live opencode lane refused")
		}
		replaced := bound
		replaced.HarnessPID = strconv.Itoa(os.Getpid())
		if recheck(ctx, pane.pid, replaced) {
			t.Fatal("another process accepted for the opencode lane")
		}
	})
}

// The launcher install shape: a node script (opencode-ai 1.x bin/opencode, 2.x
// opencode.cjs) that spawns the native binary and waits. The identified
// process is the pinned node running that exact script. The native child is
// not pinned, so it is never the harness; another script under the same node,
// or the same script under another node, is refused.
func TestOpencodeLauncherLaneOnRealProcessTree(t *testing.T) {
	uid := uint32(os.Getuid())
	ctx := context.Background()
	const harness = "opencode"

	fx := newInterpreterFixture(t)
	pid := fx.run(t, fx.interpreter)
	target := fx.pin(t, fx.interpreter)
	if !harnessProcessAt("/proc", pid, target, uid) {
		t.Fatal("pinned node running the pinned launcher refused")
	}
	if !newHarnessVerifier(map[string][]installedHarness{harness: {target}})(ctx, os.Getpid(), harness) {
		t.Fatal("verifier refused the pinned launcher")
	}
	other := fx.copyInterpreter(t, "node-other", mustRead(t, fx.interpreter))
	if newHarnessVerifier(map[string][]installedHarness{harness: {fx.pin(t, other)}})(ctx, os.Getpid(), harness) {
		t.Fatal("the launcher verified under another node binary")
	}
	if newHarnessVerifier(map[string][]installedHarness{harness: {target}})(ctx, os.Getpid(), "codex") {
		t.Fatal("an opencode launcher verified as codex")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
