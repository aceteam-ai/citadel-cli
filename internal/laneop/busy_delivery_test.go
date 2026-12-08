package laneop

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestBusyHarnessRefusesBeforeTypingAndRetainsOffer(t *testing.T) {
	f := newFakeTmux()
	f.panes["%7"].busy = true
	s, audit := newService(t, f)
	req := request(sentinel)
	got := s.Send(context.Background(), req)
	if got.Status != StatusRejected || got.Reason != "harness_busy" {
		t.Fatalf("busy delivery: %+v", got)
	}
	for _, command := range f.commands() {
		if slices.Contains([]string{"load-buffer", "paste-buffer", "send-keys"}, command) {
			t.Fatalf("busy delivery typed: %v", f.commands())
		}
	}
	if len(*audit) != 1 || !strings.Contains((*audit)[0], "reason=harness_busy") || strings.Contains((*audit)[0], sentinel) {
		t.Fatalf("audit: %q", *audit)
	}
	// Becoming idle does not authorize replaying an already refused offer,
	// including after the worker has restarted.
	f.panes["%7"].busy = false
	again := &Service{Exec: f.exec, Ledger: NewLedger(s.Ledger.dir), Now: s.Now, Sleep: s.Sleep, HarnessKind: s.HarnessKind}
	before := len(f.calls)
	got = again.Send(context.Background(), req)
	if got.Status != StatusRejected || got.Reason != "harness_busy" || !got.Replayed || len(f.calls) != before {
		t.Fatalf("refused offer replay: %+v, calls=%v", got, f.commands()[before:])
	}
	// A separately authorized offer can still use an idle pane.
	req.OfferID = "offer-2"
	if got := again.Send(context.Background(), req); got.Status != StatusSubmitted {
		t.Fatalf("new idle offer: %+v", got)
	}
}

func TestHarnessBecomingBusyAfterPasteNeverSubmitsOrRetries(t *testing.T) {
	f := newFakeTmux()
	f.onPaste = func(f *fakeTmux) { f.panes["%7"].busy = true }
	s, _ := newService(t, f)
	req := request(sentinel)
	got := s.Send(context.Background(), req)
	if got.Status != StatusUnknown {
		t.Fatalf("post-paste busy result: %+v", got)
	}
	if !slices.Contains(f.commands(), "paste-buffer") || slices.Contains(f.commands(), "send-keys") || len(f.panes["%7"].submits) != 0 {
		t.Fatalf("post-paste commands: %v", f.commands())
	}
	if f.panes["%7"].draft != sentinel {
		t.Fatal("uncertain paste was altered")
	}
	// A timeout or later idle screen is not proof that another submission is
	// safe. The durable unknown record prevents a second paste and Enter.
	f.panes["%7"].busy = false
	again := &Service{Exec: f.exec, Ledger: NewLedger(s.Ledger.dir), Now: s.Now, Sleep: s.Sleep, HarnessKind: s.HarnessKind}
	before := len(f.calls)
	got = again.Send(context.Background(), req)
	if got.Status != StatusUnknown || !got.Replayed || len(f.calls) != before {
		t.Fatalf("uncertain offer replay: %+v, calls=%v", got, f.commands()[before:])
	}
}

func TestBusyScreenRetainsHumanRefusalPrecedence(t *testing.T) {
	for _, dialog := range []bool{false, true} {
		name, reason := "draft", ReasonHumanDraftPending
		if dialog {
			name, reason = "dialog", ReasonHumanPromptOpen
		}
		t.Run(name, func(t *testing.T) {
			f := newFakeTmux()
			f.panes["%7"].busy = true
			if dialog {
				f.panes["%7"].screen = "esc to interrupt\nDo you want to proceed?\n ❯ 1. Yes\n"
			} else {
				f.panes["%7"].draft = "human draft"
			}
			s, _ := newService(t, f)
			got := s.Send(context.Background(), request(sentinel))
			if got.Status != StatusRejected || got.Reason != reason || slices.Contains(f.commands(), "paste-buffer") {
				t.Fatalf("%s: %+v, calls=%v", name, got, f.commands())
			}
		})
	}
}
