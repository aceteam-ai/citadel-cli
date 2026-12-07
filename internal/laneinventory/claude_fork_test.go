package laneinventory

import (
	"fmt"
	"testing"
)

// Claude Code's option parser is case-sensitive and takes no camelCase
// spellings, so only the documented names are listed here.
func TestDetectClaudeForkSessionBindsNoSession(t *testing.T) {
	const other = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	for _, tc := range []struct {
		args   []string
		thread string
	}{
		// A fork continues into a new session: the id on argv is the parent.
		{[]string{"claude", "--resume", threadFixture, "--fork-session"}, ""},
		{[]string{"claude", "--fork-session", "--resume", threadFixture}, ""},
		{[]string{"claude", "--resume=" + threadFixture, "--fork-session"}, ""},
		{[]string{"claude", "--fork-session", "--resume=" + threadFixture}, ""},
		{[]string{"claude", "-r", threadFixture, "--fork-session"}, ""},
		{[]string{"claude", "--fork-session", "-r", threadFixture}, ""},
		{[]string{"claude", "--session-id", threadFixture, "--fork-session"}, ""},
		{[]string{"claude", "--session-id=" + threadFixture, "--fork-session"}, ""},
		{[]string{"claude", "--resume", threadFixture, "--session-id", other, "--fork-session"}, ""},
		// A value on the flag is not valid Claude Code usage; it must still not bind.
		{[]string{"claude", "--resume", threadFixture, "--fork-session=true"}, ""},
		{[]string{"claude", "--resume", threadFixture, "--fork-session=false"}, ""},
		{[]string{"claude", "--resume", threadFixture, "--fork-session="}, ""},
		{[]string{"node", "/pkg/@anthropic-ai/claude-code/cli.js", "--resume", threadFixture, "--fork-session"}, ""},
		// Without the flag, binding is unchanged.
		{[]string{"claude", "--resume", threadFixture}, threadFixture},
		{[]string{"claude", "--resume=" + threadFixture}, threadFixture},
		{[]string{"claude", "--session-id", threadFixture}, threadFixture},
		{[]string{"claude", "--session-id=" + threadFixture}, threadFixture},
		{[]string{"claude", "--resume", threadFixture, "--continue"}, threadFixture},
		// Other names that merely start like the flag are not it.
		{[]string{"claude", "--resume", threadFixture, "--fork-sessions"}, threadFixture},
		{[]string{"claude", "--resume", threadFixture, "--fork"}, threadFixture},
		// Not a camelCase parser: this spelling is an unknown option, not the flag.
		{[]string{"claude", "--resume", threadFixture, "--forkSession"}, threadFixture},
	} {
		t.Run(fmt.Sprint(tc.args), func(t *testing.T) {
			h, id := Detect(tc.args)
			if h != "claude" || id != tc.thread {
				t.Fatalf("got %q/%q, want claude/%q", h, id, tc.thread)
			}
		})
	}
}
