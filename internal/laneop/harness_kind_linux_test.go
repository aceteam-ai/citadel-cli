//go:build linux

package laneop

import (
	"context"
	"strconv"
	"testing"
)

func TestHarnessKindResolverOnRealProcessTree(t *testing.T) {
	requireProofEnvironment(t)
	ctx := context.Background()
	fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
	identity, ok := procIdentityAt(fx.harness)
	if !ok {
		t.Fatal("no harness identity")
	}
	bound := BoundIdentity{TmuxServerPID: "4242", HarnessPID: strconv.Itoa(fx.harness), HarnessStart: identity.start}
	pinned := fx.targets["codex"]
	other := otherInstall(t, pinned[0])

	for _, kind := range []string{"qwen", "codex", "claude-code"} {
		if got := newHarnessKindResolver(map[string][]installedHarness{kind: pinned})(ctx, bound); got != kind {
			t.Fatalf("pinned as %s, resolved %q", kind, got)
		}
	}
	t.Run("a process that matches no pinned install has no kind", func(t *testing.T) {
		if got := newHarnessKindResolver(map[string][]installedHarness{"qwen": {other}})(ctx, bound); got != "" {
			t.Fatalf("a different executable resolved as %q", got)
		}
		if got := newHarnessKindResolver(map[string][]installedHarness{"qwen": nil})(ctx, bound); got != "" {
			t.Fatalf("an uninstalled kind resolved as %q", got)
		}
	})
	t.Run("a process matching two kinds has no kind", func(t *testing.T) {
		both := map[string][]installedHarness{"qwen": pinned, "codex": pinned}
		if got := newHarnessKindResolver(both)(ctx, bound); got != "" {
			t.Fatalf("ambiguous process resolved as %q", got)
		}
	})
	t.Run("a stale or malformed identity has no kind", func(t *testing.T) {
		resolve := newHarnessKindResolver(map[string][]installedHarness{"qwen": pinned})
		restarted := bound
		restarted.HarnessStart = "1" + bound.HarnessStart
		malformed := bound
		malformed.HarnessPID = "0"
		for name, id := range map[string]BoundIdentity{"restarted": restarted, "malformed": malformed, "zero": {}} {
			if got := resolve(ctx, id); got != "" {
				t.Fatalf("%s identity resolved as %q", name, got)
			}
		}
	})
}
