//go:build linux

package laneop

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPinnedTargetsIncludeQwen(t *testing.T) {
	var asked []string
	pinned := pinnedTargets(func(name string, _ uint32) (installedHarness, bool) {
		asked = append(asked, name)
		return installedHarness{path: "/pinned/" + name}, name == "qwen"
	})
	if len(pinned["qwen"]) != 1 || pinned["qwen"][0].path != "/pinned/qwen" {
		t.Fatalf("qwen not pinned: %+v (asked %v)", pinned, asked)
	}
	if len(pinned["codex"]) != 0 || len(pinned["claude-code"]) != 0 {
		t.Fatalf("an uninstalled harness was pinned: %+v", pinned)
	}
	if got := pinnedTargets(func(string, uint32) (installedHarness, bool) { return installedHarness{}, false }); len(got["qwen"]) != 0 {
		t.Fatalf("pinned a harness that is not installed: %+v", got)
	}
}

// otherInstall is a different executable of the same size: a look-alike that
// is pinned as the harness while the pane runs another file.
func otherInstall(t *testing.T, like installedHarness) installedHarness {
	t.Helper()
	body, err := os.ReadFile(like.path)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "qwen")
	if err := os.WriteFile(path, body, 0700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return installedHarness{path: path, info: info}
}

func TestQwenLaneProofAndRecheckOnRealProcessTree(t *testing.T) {
	requireProofEnvironment(t)
	ctx := context.Background()
	fx := startPaneFixture(t, fixtureOptions{paneLabel: "lane-a"})
	pane := tmuxPane{id: "%7", pid: strconv.Itoa(fx.root), session: "$2"}
	qwen := map[string][]installedHarness{"qwen": fx.targets["codex"]}

	t.Run("proof names qwen and a ticket accepts it", func(t *testing.T) {
		facts, err := newBindProver(scriptedTmux("4242", pane), qwen)(ctx, fx.leaf)
		if err != nil || facts.HarnessType != "qwen" || facts.Label != "lane-a" || facts.HarnessPID != strconv.Itoa(fx.harness) {
			t.Fatalf("facts=%+v err=%v", facts, err)
		}
		ticket, err := (&BindTickets{}).Issue(facts, func() bool { return true }, func(context.Context) bool { return true })
		if err != nil || ticket == "" {
			t.Fatalf("ticket refused: %v", err)
		}
	})
	t.Run("the process in the pane is not the pinned qwen", func(t *testing.T) {
		wrong := map[string][]installedHarness{"qwen": {otherInstall(t, fx.targets["codex"][0])}}
		if facts, err := newBindProver(scriptedTmux("4242", pane), wrong)(ctx, fx.leaf); err == nil || facts != (BindFacts{}) {
			t.Fatalf("a different executable bound as qwen: %+v", facts)
		}
	})
	t.Run("qwen is not installed", func(t *testing.T) {
		if _, err := newBindProver(scriptedTmux("4242", pane), map[string][]installedHarness{"qwen": nil})(ctx, fx.leaf); err == nil {
			t.Fatal("bound with no pinned qwen")
		}
	})

	t.Run("process check per harness", func(t *testing.T) {
		verify := newHarnessVerifier(qwen)
		if !verify(ctx, fx.root, "qwen") {
			t.Fatal("pinned qwen under the pane root refused")
		}
		for _, harness := range []string{"codex", "claude-code", "qwen-code", "gemini", ""} {
			if verify(ctx, fx.root, harness) {
				t.Fatalf("%q accepted by a verifier that only pinned qwen", harness)
			}
		}
		wrong := newHarnessVerifier(map[string][]installedHarness{"qwen": {otherInstall(t, fx.targets["codex"][0])}})
		if wrong(ctx, fx.root, "qwen") {
			t.Fatal("a different executable verified as qwen")
		}
	})

	// The pinned qwen is running, but it is the leaf's parent: the pane root
	// named here does not contain it.
	t.Run("the pinned qwen is outside the pane", func(t *testing.T) {
		if newHarnessVerifier(qwen)(ctx, fx.leaf, "qwen") {
			t.Fatal("a qwen process outside the pane root verified")
		}
		elsewhere := tmuxPane{id: "%7", pid: strconv.Itoa(fx.leaf), session: "$2"}
		s := &Service{Exec: scriptedTmux("4242", elsewhere), HarnessInTree: newHarnessVerifier(qwen)}
		if _, err := s.VerifyBinding(ctx, "%7", "qwen"); err == nil {
			t.Fatal("bound a pane that does not contain the qwen process")
		}
		if facts, err := newBindProver(scriptedTmux("4242", elsewhere), qwen)(ctx, fx.leaf); err == nil || facts != (BindFacts{}) {
			t.Fatalf("proved a lane whose pane root is below the qwen process: %+v", facts)
		}
	})

	t.Run("verify binding with the real process check", func(t *testing.T) {
		s := &Service{Exec: scriptedTmux("4242", pane), HarnessInTree: newHarnessVerifier(qwen)}
		proof, err := s.VerifyBinding(ctx, "%7", "qwen")
		if err != nil || proof.PanePID != pane.pid || proof.SessionID != "$2" {
			t.Fatalf("proof=%+v err=%v", proof, err)
		}
		s.HarnessInTree = newHarnessVerifier(map[string][]installedHarness{"qwen": {otherInstall(t, fx.targets["codex"][0])}})
		if _, err := s.VerifyBinding(ctx, "%7", "qwen"); err == nil {
			t.Fatal("bound a pane running a different executable")
		}
		s.HarnessInTree = newHarnessVerifier(qwen)
		if _, err := s.VerifyBinding(ctx, "%7", "codex"); err == nil {
			t.Fatal("a qwen process bound as codex")
		}
	})

	t.Run("bound process recheck covers the qwen lane", func(t *testing.T) {
		identity, ok := procIdentityAt(fx.harness)
		if !ok {
			t.Fatal("no harness identity")
		}
		bound := BoundIdentity{TmuxServerPID: "4242", HarnessPID: strconv.Itoa(fx.harness), HarnessStart: identity.start}
		recheck := NewBoundProcessRechecker(scriptedTmux("4242", pane))
		if !recheck(ctx, pane.pid, bound) {
			t.Fatal("live qwen lane refused")
		}
		for name, mutate := range map[string]func(*BoundIdentity){
			"restarted harness": func(b *BoundIdentity) { b.HarnessStart = "1" + b.HarnessStart },
			"other tmux server": func(b *BoundIdentity) { b.TmuxServerPID = "4243" },
			"other process":     func(b *BoundIdentity) { b.HarnessPID = strconv.Itoa(os.Getpid()) },
		} {
			changed := bound
			mutate(&changed)
			if recheck(ctx, pane.pid, changed) {
				t.Fatalf("%s accepted", name)
			}
		}
		if recheck(ctx, strconv.Itoa(fx.leaf), bound) {
			t.Fatal("a harness that is not under the pane root accepted")
		}
	})
}
