package laneinventory

import (
	"context"
	"strings"
	"testing"
)

const piThreadFixture = "019a8f2c-1234-7567-8abc-0123456789ab"
const piOtherFixture = "019a8f2c-9999-7567-8abc-0123456789ab"

func TestInventoryPiThreadFromArgv(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		thread string
	}{
		{[]string{"pi", "--session", piThreadFixture}, piThreadFixture},
		{[]string{"pi", "--session-id", piThreadFixture}, piThreadFixture},
		{[]string{"/home/u/.local/bin/pi", "--session", piThreadFixture}, piThreadFixture},
		{[]string{"node", "/usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js", "--session", piThreadFixture}, piThreadFixture},
		{[]string{"pi", "-p", "--session", piThreadFixture}, piThreadFixture},
		{[]string{"pi", "--model", "m", "--session", piThreadFixture, "fix it"}, piThreadFixture},
		{[]string{"pi", "--session", piThreadFixture, "--name", "run"}, piThreadFixture},
		{[]string{"pi", "--session", piOtherFixture, "--session", piThreadFixture}, piThreadFixture},
		// pi's parser takes a value only as the next argument: there is no "=" form.
		{[]string{"pi", "--session=" + piThreadFixture}, ""},
		{[]string{"pi", "--session-id=" + piThreadFixture}, ""},
		{[]string{"pi", "-s", piThreadFixture}, ""},
		// The last --session wins, and one with no value binds nothing.
		{[]string{"pi", "--session", piThreadFixture, "--session", "not-an-id"}, ""},
		{[]string{"pi", "--session", piThreadFixture, "--session"}, ""},
		// Both flags together, or either with --continue or --resume, is an error in pi.
		{[]string{"pi", "--session", piThreadFixture, "--session-id", piOtherFixture}, ""},
		{[]string{"pi", "--session-id", piThreadFixture, "--continue"}, ""},
		{[]string{"pi", "--session", piThreadFixture, "-c"}, ""},
		{[]string{"pi", "--session", piThreadFixture, "--resume"}, ""},
		{[]string{"pi", "-r", "--session-id", piThreadFixture}, ""},
		// A fork continues into a new session: the id on argv is the parent.
		{[]string{"pi", "--fork", piThreadFixture}, ""},
		{[]string{"pi", "--session-id", piOtherFixture, "--fork", piThreadFixture}, ""},
		{[]string{"pi", "--fork", piThreadFixture, "--session-id", piOtherFixture}, ""},
		// --continue and --resume open the newest or a picked session and name none.
		{[]string{"pi", "--continue"}, ""},
		{[]string{"pi", "-c"}, ""},
		{[]string{"pi", "--resume"}, ""},
		{[]string{"pi"}, ""},
		{[]string{"pi", "-p", "hello"}, ""},
		// A session that is not kept, and a store the reader does not open.
		{[]string{"pi", "--no-session", "--session-id", piThreadFixture}, ""},
		{[]string{"pi", "--session-dir", "/elsewhere", "--session", piThreadFixture}, ""},
		{[]string{"pi", "--agent-dir", "/elsewhere", "--session", piThreadFixture}, ""},
		{[]string{"pi", "--session", piThreadFixture, "--agent-dir", "/elsewhere"}, ""},
		// pi strips --agent-dir before parsing, so --model below takes --session
		// as its value and the id is a message; any spelling binds nothing.
		{[]string{"pi", "--model", "--agent-dir", "/x", "--session", piThreadFixture}, ""},
		{[]string{"pi", "--agent-dir=/x", "--session", piThreadFixture}, ""},
		{[]string{"pi", "--session", piThreadFixture, "--", "--agent-dir", "/x"}, ""},
		// A subcommand opens no session, and a leading bare word is not told
		// apart from one.
		{[]string{"pi", "install", "--session", piThreadFixture}, ""},
		{[]string{"pi", "remove", "--session-id", piThreadFixture}, ""},
		{[]string{"pi", "fix it", "--session", piThreadFixture}, ""},
		{[]string{"node", "/usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js", "install", "--session", piThreadFixture}, ""},
		// A file argument first is not a subcommand.
		{[]string{"pi", "@notes.md", "--session", piThreadFixture}, piThreadFixture},
		// A value that happens to read like an option is a value, and so is anything after "--".
		{[]string{"pi", "--system-prompt", "--session", piThreadFixture}, ""},
		{[]string{"pi", "--append-system-prompt", "--session-id", piThreadFixture}, ""},
		{[]string{"pi", "--name", "--session", piThreadFixture}, ""},
		{[]string{"pi", "--", "--session", piThreadFixture}, ""},
		{[]string{"pi", "-p", "---session", piThreadFixture}, ""},
		// Anything that is not a full lowercase UUID is not a thread: an id prefix, a
		// path, a custom id, an upper case id, an opaque secret.
		{[]string{"pi", "--session", piThreadFixture[:8]}, ""},
		{[]string{"pi", "--session", "/home/u/.pi/agent/sessions/--w--/2026-12-01T10-00-00-000Z_" + piThreadFixture + ".jsonl"}, ""},
		{[]string{"pi", "--session-id", "my-custom-id"}, ""},
		{[]string{"pi", "--session", strings.ToUpper(piThreadFixture)}, ""},
		{[]string{"pi", "--session", "planted-opaque-secret"}, ""},
		{[]string{"pi", "--session", piThreadFixture + "x"}, ""},
		{[]string{"pi", "--Session", piThreadFixture}, ""},
		{[]string{"pi", "-p", "resume " + piThreadFixture}, ""},
		{[]string{"pi", "--session"}, ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			h, id := Detect(tc.args)
			if h != "pi" || id != tc.thread {
				t.Fatalf("got %q/%q", h, id)
			}
		})
	}
	// Only pi itself and the package's launcher script are the harness. Another
	// node script that shares the name is not, and neither is prose or a neighbour.
	for _, args := range [][]string{
		{"node", "/home/u/project/bin/pi", "--session", piThreadFixture},
		{"node", "/home/u/pi.js", "--session", piThreadFixture},
		{"node", "/home/u/project/cli.js", "--session", piThreadFixture},
		{"node", "/usr/lib/node_modules/@earendil-works/other-package/dist/bundle/cli.js", "--session", piThreadFixture},
		{"bash", "-c", "pi --session " + piThreadFixture},
		{"pi-helper", "--session", piThreadFixture},
		{"pip", "--session", piThreadFixture},
		{"pidof", "--session", piThreadFixture},
	} {
		if h, id := Detect(args); h != "other" || id != "" {
			t.Fatalf("%v: %q/%q", args, h, id)
		}
	}
	// The flags are pi's own: another harness ignores them.
	if h, id := Detect([]string{"codex", "--session", piThreadFixture}); h != "codex" || id != "" {
		t.Fatalf("codex got %q/%q", h, id)
	}
	if h, id := Detect([]string{"opencode", "--session", piThreadFixture}); h != "opencode" || id != "" {
		t.Fatalf("opencode got %q/%q", h, id)
	}
}

// TestArgvSecretsPiSessionExemptionIsPiOnly pins the scrub exemption for a pi
// session id: only when the detected harness is pi, and only in the separate
// argument form pi actually parses.
func TestArgvSecretsPiSessionExemptionIsPiOnly(t *testing.T) {
	for _, argv := range [][]string{
		{"pi", "--session", piThreadFixture},
		{"node", "/usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js", "--model", "m", "--session", piThreadFixture},
	} {
		if got := argvSecrets(argv); len(got) != 0 {
			t.Fatalf("%v: pi session id treated as a secret: %v", argv, got)
		}
	}
	for _, argv := range [][]string{
		// The "=" form is not pi's, so its value is scrubbed.
		{"pi", "--session=" + piThreadFixture},
		// Another program's --session value is scrubbed even when it is a UUID.
		{"tool", "--session", piThreadFixture},
		{"codex", "--session", piThreadFixture},
		{"node", "/home/u/project/bin/pi", "--session", piThreadFixture},
		{"bash", "-c", "true", "--session", piThreadFixture},
	} {
		got := argvSecrets(argv)
		if len(got) != 1 || got[0] != piThreadFixture {
			t.Fatalf("%v: value not scrubbed: %v", argv, got)
		}
	}
	// A non-UUID pi --session value stays a secret.
	if got := argvSecrets([]string{"pi", "--session", "planted-opaque-secret"}); len(got) != 1 {
		t.Fatalf("opaque pi session value not scrubbed: %v", got)
	}
}

func TestNormalizeThreadIDForPi(t *testing.T) {
	for _, tc := range []struct{ id, want string }{
		{piThreadFixture, piThreadFixture},
		{strings.ToUpper(piThreadFixture), piThreadFixture},
		{"my-custom-id", ""},
		{ocThread, ""},
		{"", ""},
	} {
		if got := NormalizeThreadID("pi", tc.id); got != tc.want {
			t.Fatalf("%q: got %q want %q", tc.id, got, tc.want)
		}
	}
	if !TranscriptHarness("pi") || !argvOnlyHarness("pi") || argvOnlyHarness("qwen") {
		t.Fatal("harness sets")
	}
}

func piCollector(argv []string, asked *[]string, fds *int) Collector {
	c := opencodeCollector(argv, asked, fds)
	inner := c.Deps.Transcript
	c.Deps.Transcript = func(ctx context.Context, harness, id string) (Transcript, error) {
		t, err := inner(ctx, harness, id)
		t.AdapterVersion = "pi/1"
		return t, err
	}
	return c
}

// A pi lane whose argv names a session gets a thread and a transcript summary
// from the summary seam, through the whole collect and encode path: the value
// after --session is not scrubbed as a credential.
func TestInventoryPiLaneHasThreadAndTranscript(t *testing.T) {
	for _, argv := range [][]string{
		{"pi", "--session", piThreadFixture},
		{"pi", "--session-id", piThreadFixture},
		{"node", "/usr/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js", "--session", piThreadFixture},
	} {
		var asked []string
		var fds int
		r, err := piCollector(argv, &asked, &fds).Collect(context.Background())
		if err != nil || len(r.Panes) != 1 {
			t.Fatalf("collect: %v", err)
		}
		p := r.Panes[0]
		if p.Harness != "pi" || p.ThreadID != piThreadFixture || p.PIDThreads[101] != piThreadFixture || p.Transcript == nil || !p.Transcript.Available {
			t.Fatalf("%v: pane %+v", argv, p)
		}
		raw, err := Encode(r)
		if err != nil || !strings.Contains(string(raw), `"thread_id":"`+piThreadFixture+`"`) || !strings.Contains(string(raw), `"harness":"pi"`) || !strings.Contains(string(raw), `"adapter_version":"pi/1"`) {
			t.Fatalf("%v: encode: %v %s", argv, err, raw)
		}
		if strings.Join(asked, ",") != "pi:"+piThreadFixture {
			t.Fatalf("asked %v", asked)
		}
		if fds != 0 {
			t.Fatalf("descriptors were consulted %d times for a harness that keeps no session file open", fds)
		}
	}
	// A value after some other sensitive-looking option is still scrubbed.
	var asked []string
	var fds int
	r, err := piCollector([]string{"pi", "--api-key", "planted-opaque-secret", "--session", piThreadFixture}, &asked, &fds).Collect(context.Background())
	raw, _ := Encode(r)
	if err != nil || strings.Contains(string(raw), "planted-opaque-secret") || !strings.Contains(string(raw), piThreadFixture) {
		t.Fatalf("secret handling: %v %s", err, raw)
	}
	// The command line pi leaves visible on Linux under Node is just "pi": the
	// harness is known and no session is.
	for _, argv := range [][]string{{"pi"}, {"pi", "--continue"}, {"pi", "--session", piThreadFixture, "--fork"}, {"pi", "--fork", piThreadFixture}} {
		asked = nil
		r, err = piCollector(argv, &asked, &fds).Collect(context.Background())
		if err != nil || r.Panes[0].Harness != "pi" || r.Panes[0].ThreadID != "" || r.Panes[0].Transcript != nil || len(asked) != 0 || fds != 0 {
			t.Fatalf("%v: unbound pi lane: %+v %v asked=%v fds=%d", argv, r.Panes[0], err, asked, fds)
		}
	}
}

func TestPiDescriptorsNameNoSession(t *testing.T) {
	proc, home := fakeThreadFDs(t, "<HOME>/.pi/agent/sessions/--work-app--/2026-12-01T10-00-00-000Z_"+piThreadFixture+".jsonl")
	if id, err := nativeThreadID(context.Background(), 1000, Process{PID: 11}, home, proc, "pi", nil); id != "" || err != nil {
		t.Fatalf("native lookup for pi: %q %v", id, err)
	}
	if got := threadFromPath(home, "pi", home+"/.pi/agent/sessions/--work-app--/2026-12-01T10-00-00-000Z_"+piThreadFixture+".jsonl"); got != "" {
		t.Fatalf("path projected %q", got)
	}
}
