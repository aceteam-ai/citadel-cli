package laneop

import (
	"context"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// The binary name pinned for a Qwen Code lane is the registry's, so the
// registry stays the one place that says how the harness is launched.
func TestHarnessKindsMatchRegistry(t *testing.T) {
	reg, err := harnessregistry.Default()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := reg.Lookup("qwen")
	if !ok {
		t.Fatal("registry has no qwen entry")
	}
	names := harnessExecutables["qwen"]
	if len(names) != 1 || names[0] != entry.Binary {
		t.Fatalf("pinned qwen executables %v, registry binary %q", names, entry.Binary)
	}
}

// paneAnswers answers the one tmux query the fake does not model.
func paneAnswers(f *fakeTmux, panePID string) Exec {
	return func(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
		if len(args) == 5 && args[0] == "display-message" && args[3] == "%7" && args[4] == "#{pane_pid}" {
			return []byte(panePID + "\n"), nil
		}
		return f.exec(ctx, stdin, args...)
	}
}

func TestVerifyBindingQwen(t *testing.T) {
	ctx := context.Background()
	asked := []string{}
	service := func(accept bool) *Service {
		return &Service{
			Exec: paneAnswers(newFakeTmux(), "4321"),
			HarnessInTree: func(_ context.Context, root int, harness string) bool {
				asked = append(asked, harness)
				return accept && root == 4321
			},
		}
	}
	t.Run("a qwen process in the pane binds", func(t *testing.T) {
		proof, err := service(true).VerifyBinding(ctx, "%7", "qwen")
		if err != nil || proof.PanePID != "4321" || proof.SessionID != "$2" {
			t.Fatalf("proof=%+v err=%v", proof, err)
		}
		if asked[len(asked)-1] != "qwen" {
			t.Fatalf("the process check was asked about %v, not qwen", asked)
		}
	})
	t.Run("a pane without the qwen process is refused", func(t *testing.T) {
		_, err := service(false).VerifyBinding(ctx, "%7", "qwen")
		if r, ok := err.(*Refusal); !ok || r.Reason != "harness_mismatch" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("a missing process check refuses", func(t *testing.T) {
		s := service(true)
		s.HarnessInTree = nil
		if _, err := s.VerifyBinding(ctx, "%7", "qwen"); err == nil {
			t.Fatal("bound without a process check")
		}
	})
	t.Run("existing harnesses still bind", func(t *testing.T) {
		for _, harness := range []string{"codex", "claude-code", "opencode"} {
			if _, err := service(true).VerifyBinding(ctx, "%7", harness); err != nil {
				t.Fatalf("%s: %v", harness, err)
			}
		}
	})
	t.Run("unknown harnesses are refused before any process check", func(t *testing.T) {
		before := len(asked)
		for _, harness := range []string{"", "gemini", "Qwen", "qwen-code", "qwen ", "claude", "ace", "opencode-ai", "OpenCode", "opencode2", "opencode "} {
			_, err := service(true).VerifyBinding(ctx, "%7", harness)
			if r, ok := err.(*Refusal); !ok || r.Reason != "invalid_harness" {
				t.Fatalf("%q: err=%v", harness, err)
			}
		}
		if len(asked) != before {
			t.Fatalf("the process check ran for an unknown harness: %v", asked[before:])
		}
	})
}

func TestBindTicketHarnessTypes(t *testing.T) {
	issue := func(harness string) error {
		facts := sampleBindFacts()
		facts.HarnessType = harness
		_, err := (&BindTickets{}).Issue(facts, func() bool { return true }, func(context.Context) bool { return true })
		return err
	}
	for _, harness := range []string{"codex", "claude-code", "qwen", "opencode"} {
		if err := issue(harness); err != nil {
			t.Fatalf("%s refused: %v", harness, err)
		}
	}
	for _, harness := range []string{"", "gemini", "qwen-code", "Qwen", "claude", "opencode-ai", "OpenCode", "opencode2"} {
		if err := issue(harness); err == nil {
			t.Fatalf("%q accepted", harness)
		}
	}
}

// ReadScreen has no Qwen Code fixtures from a live terminal; every screen here
// is synthetic and their wording is a guess. They pin only that a send into a
// screen the recognizer cannot prove is an empty input box (or that shows a
// draft) refuses and types nothing. They do not establish how a real Qwen Code
// input box reads.
func TestQwenSendRefusesWhatItCannotRecognize(t *testing.T) {
	const placeholderBox = "╭──────────────────────────────────────────────╮\n" +
		"│ > Type your message or @path/to/file         │\n" +
		"╰──────────────────────────────────────────────╯\n"
	cases := []struct {
		name   string
		screen string
		reason string
	}{
		// A box showing text reads as a draft.
		{"box showing placeholder-like text", placeholderBox, ReasonHumanDraftPending},
		{"tool confirmation with no input box", "Apply this change?\n● 1. Yes, allow once\n  2. Modify with external editor\n  3. No (esc)\n", ReasonUnknownScreen},
		{"startup banner", "  Qwen Code (v0.29.2)\n  Tips for getting started:\n  1. Ask questions, edit files, or run commands.\n", ReasonUnknownScreen},
		{"shell prompt after qwen exited", "user@host:~/src$ ", ReasonUnknownScreen},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeTmux()
			f.panes["%7"].screen = tc.screen
			s, _ := newService(t, f)
			got := s.Send(context.Background(), request(sentinel))
			if got.Status != StatusRejected || got.Reason != tc.reason {
				t.Fatalf("got %+v, want rejected %s", got, tc.reason)
			}
			for _, cmd := range f.commands() {
				if cmd == "load-buffer" || cmd == "paste-buffer" || cmd == "send-keys" {
					t.Fatalf("typed into an unrecognized Qwen screen: %v", f.commands())
				}
			}
		})
	}
	if screen := ReadScreen(placeholderBox); screen.Kind != ScreenPrompt || !strings.Contains(screen.Draft, "Type your message") {
		t.Fatalf("placeholder box read as %+v", screen)
	}
}
