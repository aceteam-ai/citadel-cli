package cmd

import (
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

func aceAgents(states map[string]agentsprobe.AuthState) []agentsprobe.VendorAgent {
	var agents []agentsprobe.VendorAgent
	for _, name := range []string{"claude", "codex", "gemini", "opencode"} {
		state, installed := states[name]
		agent := agentsprobe.VendorAgent{Name: name, Installed: installed}
		if installed {
			agent.Authed = state
		}
		agents = append(agents, agent)
	}
	return agents
}

func TestSelectAceHarnessDefault(t *testing.T) {
	authed, no, unknown := agentsprobe.AuthStateAuthed, agentsprobe.AuthStateNo, agentsprobe.AuthStateUnknown
	cases := []struct {
		name   string
		states map[string]agentsprobe.AuthState
		want   string
		note   string
	}{
		{"only claude signed in", map[string]agentsprobe.AuthState{"claude": authed}, "claude", "signed-in harness"},
		{"only codex signed in", map[string]agentsprobe.AuthState{"codex": authed, "claude": no}, "codex", "signed-in harness"},
		{"both signed in prefers claude and names codex", map[string]agentsprobe.AuthState{"claude": authed, "codex": authed}, "claude", "also signed in: codex"},
		{"verified login beats unverified", map[string]agentsprobe.AuthState{"claude": unknown, "codex": authed, "opencode": unknown}, "codex", "signed-in harness"},
		{"gemini is not an Ace harness", map[string]agentsprobe.AuthState{"gemini": authed}, "", ""},
		{"nothing signed in", map[string]agentsprobe.AuthState{"claude": no, "codex": no, "opencode": unknown}, "", ""},
		{"nothing installed", map[string]agentsprobe.AuthState{}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, note, err := selectAceHarness(aceAgents(tc.states), "")
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "no signed-in supported harness") {
					t.Fatalf("want refusal, got %+v %v", got, err)
				}
				return
			}
			if err != nil || got.Flag != tc.want || !strings.Contains(note, tc.note) || !strings.Contains(note, tc.want) {
				t.Fatalf("got %+v %q %v", got, note, err)
			}
		})
	}
}

func TestSelectAceHarnessExplicitOverridesDefault(t *testing.T) {
	authed, no, unknown := agentsprobe.AuthStateAuthed, agentsprobe.AuthStateNo, agentsprobe.AuthStateUnknown
	both := aceAgents(map[string]agentsprobe.AuthState{"claude": authed, "codex": authed, "opencode": unknown})
	if got, note, err := selectAceHarness(both, "codex"); err != nil || got.Flag != "codex" || !strings.Contains(note, "--harness") {
		t.Fatalf("explicit codex: %+v %q %v", got, note, err)
	}
	// opencode's sign-in is never verifiable; an explicit choice still runs it.
	if got, note, err := selectAceHarness(both, "opencode"); err != nil || got.Declared != "other" || got.Binary != "opencode" || !strings.Contains(note, "could not be verified") {
		t.Fatalf("explicit opencode: %+v %q %v", got, note, err)
	}
	refusals := []struct {
		agents   []agentsprobe.VendorAgent
		explicit string
		want     string
	}{
		{both, "gemini", "unsupported harness"},
		{both, "Claude", "unsupported harness"},
		{aceAgents(map[string]agentsprobe.AuthState{"claude": authed}), "codex", "not installed"},
		{aceAgents(map[string]agentsprobe.AuthState{"claude": authed, "codex": no}), "codex", "not signed in"},
	}
	for _, r := range refusals {
		if _, _, err := selectAceHarness(r.agents, r.explicit); err == nil || !strings.Contains(err.Error(), r.want) {
			t.Fatalf("%s: got %v, want %q", r.explicit, err, r.want)
		}
	}
}

func TestAceDeclarationIsValidAndCarriesNoSecret(t *testing.T) {
	for _, h := range aceHarnesses {
		entry, err := aceDeclaration(h, "/home/fixture")
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := declaredsession.DecodeConfig([]byte("sessions:\n  - " + strings.ReplaceAll(strings.TrimSpace(string(entry)), "\n", "\n    ") + "\n"))
		if err != nil {
			t.Fatalf("%s: %v\n%s", h.Flag, err, entry)
		}
		d, ok := snapshot.Lookup("ace")
		if !ok || d.Harness != h.Declared || len(d.Command) != 1 || d.Command[0] != h.Binary || !d.AceTeam.Register {
			t.Fatalf("%s: %+v", h.Flag, d)
		}
		if len(d.Env) != 1 || d.Env["ACETEAM_SESSION_NAME"] != "ace" || d.EnvFile != "" {
			t.Fatalf("%s env: %+v %q", h.Flag, d.Env, d.EnvFile)
		}
		if back, ok := aceHarnessOfDeclaration(d); !ok || back != h {
			t.Fatalf("%s round trip: %+v", h.Flag, back)
		}
		lower := strings.ToLower(string(entry))
		for _, word := range []string{"key", "token", "secret", "password"} {
			if strings.Contains(lower, word) {
				t.Fatalf("%s declaration mentions %q:\n%s", h.Flag, word, entry)
			}
		}
	}
}
