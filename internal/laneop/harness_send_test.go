package laneop

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func typedCommands(f *fakeTmux) []string {
	var typed []string
	for _, command := range f.commands() {
		if slices.Contains([]string{"load-buffer", "paste-buffer", "send-keys"}, command) {
			typed = append(typed, command)
		}
	}
	return typed
}

func TestQwenSendRefusesBeforeTypingOrLedgerWrite(t *testing.T) {
	f := newFakeTmux()
	s, audit := newService(t, f)
	s.HarnessKind = fixedKind("qwen")
	got := s.Send(context.Background(), request(sentinel))
	if got.Status != StatusRejected || got.Reason != ReasonHarnessSendUnsupported || got.Replayed {
		t.Fatalf("qwen send: %+v", got)
	}
	// Only the read-only pane lookups run before the refusal.
	if typed := typedCommands(f); len(typed) != 0 || len(f.stdins) != 0 || len(f.panes["%7"].submits) != 0 {
		t.Fatalf("a refused qwen send typed: %v", f.commands())
	}
	if _, err := os.Stat(filepath.Join(s.Ledger.dir, LedgerFileName)); !os.IsNotExist(err) {
		t.Fatalf("a refused qwen send wrote the ledger: %v", err)
	}
	if len(*audit) != 1 {
		t.Fatalf("audit %q", *audit)
	}
	// The same offer is not poisoned: once the node names a reviewed harness
	// it is sent rather than replayed as a refusal.
	s.HarnessKind = fixedKind("codex")
	if got := s.Send(context.Background(), request(sentinel)); got.Status != StatusSubmitted || got.Replayed {
		t.Fatalf("offer after refusal: %+v", got)
	}
}

func TestSendRefusesAHarnessTheNodeCannotIdentify(t *testing.T) {
	for name, hook := range map[string]func(context.Context, BoundIdentity) string{
		"nil hook":     nil,
		"no kind":      fixedKind(""),
		"unknown kind": fixedKind("gemini"),
	} {
		f := newFakeTmux()
		s, _ := newService(t, f)
		s.HarnessKind = hook
		want := ReasonHarnessUnverified
		if name == "unknown kind" {
			want = ReasonHarnessSendUnsupported
		}
		if got := s.Send(context.Background(), request(sentinel)); got.Status != StatusRejected || got.Reason != want {
			t.Fatalf("%s: %+v", name, got)
		}
		if typed := typedCommands(f); len(typed) != 0 {
			t.Fatalf("%s typed: %v", name, f.commands())
		}
	}
}

func TestSendProceedsForCodexAndClaudeCode(t *testing.T) {
	for _, kind := range []string{"codex", "claude-code"} {
		f := newFakeTmux()
		s, _ := newService(t, f)
		s.HarnessKind = fixedKind(kind)
		if got := s.Send(context.Background(), request(sentinel)); got.Status != StatusSubmitted {
			t.Fatalf("%s: %+v", kind, got)
		}
		if p := f.panes["%7"]; len(p.submits) != 1 || p.submits[0] != sentinel {
			t.Fatalf("%s submits %q", kind, p.submits)
		}
	}
}

func TestQwenCaptureStillWorks(t *testing.T) {
	f := newFakeTmux()
	s, _ := newService(t, f)
	s.HarnessKind = fixedKind("qwen")
	if _, err := s.Capture(context.Background(), "%7", MaxCaptureBytes); err != nil {
		t.Fatalf("qwen capture: %v", err)
	}
}

// An exec keeps the pid and start time, so the kind is read again right before
// the paste: a process that stops being a reviewed harness is never typed into.
func TestSendRechecksHarnessKindBeforePaste(t *testing.T) {
	f := newFakeTmux()
	s, _ := newService(t, f)
	reads := 0
	s.HarnessKind = func(context.Context, BoundIdentity) string {
		reads++
		if reads == 1 {
			return "codex"
		}
		return "qwen"
	}
	got := s.Send(context.Background(), request(sentinel))
	if got.Status != StatusRejected || got.Reason != ReasonHarnessSendUnsupported {
		t.Fatalf("send after kind change: %+v", got)
	}
	if slices.Contains(f.commands(), "paste-buffer") || slices.Contains(f.commands(), "send-keys") || len(f.panes["%7"].submits) != 0 {
		t.Fatalf("typed into a process that is no longer reviewed: %v", f.commands())
	}
	// Unlike the first check, this refusal comes after the ledger Reserve, so it
	// is a recorded rejection that the same offer replays.
	s.HarnessKind = fixedKind("codex")
	if again := s.Send(context.Background(), request(sentinel)); again.Status != StatusRejected || again.Reason != ReasonHarnessSendUnsupported || !again.Replayed {
		t.Fatalf("the pre-paste refusal was not recorded: %+v", again)
	}
}
