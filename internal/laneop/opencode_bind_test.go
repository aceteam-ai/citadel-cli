package laneop

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// The binary name pinned for an opencode lane is the registry's, so the
// registry stays the one place that says how the harness is launched.
func TestOpencodeExecutableMatchesRegistry(t *testing.T) {
	reg, err := harnessregistry.Default()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := reg.Lookup("opencode")
	if !ok {
		t.Fatal("registry has no opencode entry")
	}
	names := harnessExecutables["opencode"]
	if len(names) != 1 || names[0] != entry.Binary {
		t.Fatalf("pinned opencode executables %v, registry binary %q", names, entry.Binary)
	}
}

func TestVerifyBindingOpencode(t *testing.T) {
	ctx := context.Background()
	var asked []string
	service := func(accept bool) *Service {
		return &Service{
			Exec: paneAnswers(newFakeTmux(), "4321"),
			HarnessInTree: func(_ context.Context, root int, harness string) bool {
				asked = append(asked, harness)
				return accept && root == 4321
			},
		}
	}
	t.Run("an opencode process in the pane binds", func(t *testing.T) {
		proof, err := service(true).VerifyBinding(ctx, "%7", "opencode")
		if err != nil || proof.PanePID != "4321" || proof.SessionID != "$2" {
			t.Fatalf("proof=%+v err=%v", proof, err)
		}
		if asked[len(asked)-1] != "opencode" {
			t.Fatalf("the process check was asked about %v, not opencode", asked)
		}
	})
	t.Run("a pane without the opencode process is refused", func(t *testing.T) {
		_, err := service(false).VerifyBinding(ctx, "%7", "opencode")
		if r, ok := err.(*Refusal); !ok || r.Reason != "harness_mismatch" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("a missing process check refuses", func(t *testing.T) {
		s := service(true)
		s.HarnessInTree = nil
		if _, err := s.VerifyBinding(ctx, "%7", "opencode"); err == nil {
			t.Fatal("bound without a process check")
		}
	})
}

// opencode has no reviewed screen recognizer, so a send refuses before it
// types anything or writes the ledger. Capture is unaffected.
func TestOpencodeSendRefusesBeforeTypingOrLedgerWrite(t *testing.T) {
	f := newFakeTmux()
	s, audit := newService(t, f)
	s.HarnessKind = fixedKind("opencode")
	got := s.Send(context.Background(), request(sentinel))
	if got.Status != StatusRejected || got.Reason != ReasonHarnessSendUnsupported || got.Replayed {
		t.Fatalf("opencode send: %+v", got)
	}
	if typed := typedCommands(f); len(typed) != 0 || len(f.stdins) != 0 || len(f.panes["%7"].submits) != 0 {
		t.Fatalf("a refused opencode send typed: %v", f.commands())
	}
	if _, err := os.Stat(filepath.Join(s.Ledger.dir, LedgerFileName)); !os.IsNotExist(err) {
		t.Fatalf("a refused opencode send wrote the ledger: %v", err)
	}
	if len(*audit) != 1 {
		t.Fatalf("audit %q", *audit)
	}
	if sendableHarnesses["opencode"] {
		t.Fatal("opencode is sendable without a reviewed screen recognizer")
	}
}

func TestOpencodeCaptureStillWorks(t *testing.T) {
	f := newFakeTmux()
	s, _ := newService(t, f)
	s.HarnessKind = fixedKind("opencode")
	if _, err := s.Capture(context.Background(), "%7", MaxCaptureBytes); err != nil {
		t.Fatalf("opencode capture: %v", err)
	}
}

// The kind is read again right before the paste, so a process that becomes an
// opencode after the first check is never typed into.
func TestSendRechecksOpencodeKindBeforePaste(t *testing.T) {
	f := newFakeTmux()
	s, _ := newService(t, f)
	reads := 0
	s.HarnessKind = func(context.Context, BoundIdentity) string {
		reads++
		if reads == 1 {
			return "codex"
		}
		return "opencode"
	}
	got := s.Send(context.Background(), request(sentinel))
	if got.Status != StatusRejected || got.Reason != ReasonHarnessSendUnsupported {
		t.Fatalf("send after kind change: %+v", got)
	}
	if slices.Contains(f.commands(), "paste-buffer") || slices.Contains(f.commands(), "send-keys") || len(f.panes["%7"].submits) != 0 {
		t.Fatalf("typed into an opencode pane: %v", f.commands())
	}
}

// Kinds that are not a lane harness are still refused at the send gate and at
// binding, whatever else changed.
func TestUnknownHarnessKindsAreStillRefused(t *testing.T) {
	for _, kind := range []string{"gemini", "opencode-ai", "OpenCode", "opencode2", "pi", "ace"} {
		f := newFakeTmux()
		s, _ := newService(t, f)
		s.HarnessKind = fixedKind(kind)
		got := s.Send(context.Background(), request(sentinel))
		if got.Status != StatusRejected || got.Reason != ReasonHarnessSendUnsupported || len(typedCommands(f)) != 0 {
			t.Fatalf("%s: %+v", kind, got)
		}
		if supportedHarness(kind) {
			t.Fatalf("%q is a supported harness", kind)
		}
	}
}
