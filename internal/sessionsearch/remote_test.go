//go:build linux || darwin

package sessionsearch

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestProjectRemoteBoundsAndWithholding(t *testing.T) {
	secret := "act_" + strings.Repeat("z", 32) // Synthetic detector fixture.
	local := Report{Hits: []Hit{{
		ID: testID, Harness: "claude", Title: "visible", State: "running",
		LastActive: time.Now(), Location: "%2", Open: "tmux switch-client -t %2",
		Snippets: []Snippet{
			{Kind: "reply", Text: "needle " + strings.Repeat("x", 300)},
			{Kind: "reply", Text: "needle " + secret},
			{Kind: "prompt", Text: "another"},
			{Kind: "reply", Text: "extra"},
		},
	}}, Partial: true, Unavailable: []string{"claude"}}
	remote := ProjectRemote(local)
	if len(remote.Hits) != 1 || len(remote.Hits[0].Snippets) != 3 || len([]rune(remote.Hits[0].Snippets[0].Text)) != 200 || remote.Hits[0].Snippets[1].Text != withheld || !remote.Coverage.Partial {
		t.Fatalf("unbounded or unsanitized projection: %+v", remote)
	}
	local.Hits[0].Location = "%2; invalid"
	if got := ProjectRemote(local).Hits[0].Location; got != "" {
		t.Fatal("invalid pane target projected")
	}
	local.Hits[0].Open = "tmux switch-client -t %2; invalid"
	if got := ProjectRemote(local).Hits[0].Open; got != "" {
		t.Fatal("unvalidated open action projected")
	}
}

func TestProjectRemoteRefusesUntrustedLabels(t *testing.T) {
	secret := "act_" + strings.Repeat("z", 32) // Synthetic detector fixture.
	local := Report{Hits: []Hit{{
		ID: testID, Harness: "codex", Snippets: []Snippet{
			{Kind: secret, Text: "should not appear"},
			{Kind: "prompt", Text: "visible"},
		},
	}}, Unavailable: []string{"codex", "codex", secret},
		Bounds: []string{"codex: file limit", "codex: file limit", "codex: " + secret}}
	remote := ProjectRemote(local)
	raw, err := json.Marshal(remote)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "should not appear") ||
		!remote.Coverage.Partial || len(remote.Coverage.Unavailable) != 1 ||
		len(remote.Coverage.Bounds) != 1 || len(remote.Hits) != 1 ||
		len(remote.Hits[0].Snippets) != 1 || remote.Hits[0].Snippets[0].Text != "visible" {
		t.Fatalf("untrusted labels crossed wire boundary: %s", raw)
	}
}
