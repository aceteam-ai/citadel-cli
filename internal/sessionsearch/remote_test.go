//go:build linux || darwin

package sessionsearch

import (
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
