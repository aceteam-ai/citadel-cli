package laneinventory

import (
	"context"
	"strings"
	"testing"
)

const ocThread = "ses_0123456789abcdefABCDEFGHIJ"
const ocOther = "ses_ZYXWVUTSRQponmlkjihgfedcba"

func TestInventoryOpencodeThreadFromArgv(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		thread string
	}{
		{[]string{"opencode", "--session", ocThread}, ocThread},
		{[]string{"opencode", "-s", ocThread}, ocThread},
		{[]string{"opencode", "--session=" + ocThread}, ocThread},
		{[]string{"opencode", "-s=" + ocThread}, ocThread},
		{[]string{"/home/u/.opencode/bin/opencode", "-s", ocThread, "/work"}, ocThread},
		{[]string{"opencode", "run", "--session", ocThread, "fix it"}, ocThread},
		{[]string{"node", "/usr/lib/node_modules/opencode-ai/bin/opencode", "--session", ocThread}, ocThread},
		{[]string{"opencode", "--session", ocOther, "-s", ocThread}, ocThread},
		// The id is case sensitive: it is returned exactly as given.
		{[]string{"opencode", "-s", strings.ToLower(ocThread)}, strings.ToLower(ocThread)},
		// A fork continues into a new session: the id on argv is the parent.
		{[]string{"opencode", "--session", ocThread, "--fork"}, ""},
		{[]string{"opencode", "--fork", "-s", ocThread}, ""},
		{[]string{"opencode", "--session=" + ocThread, "--fork=true"}, ""},
		{[]string{"opencode", "--session", ocThread, "--no-fork"}, ""},
		// --continue opens the newest session and names none.
		{[]string{"opencode", "--continue"}, ""},
		{[]string{"opencode", "-c"}, ""},
		{[]string{"opencode"}, ""},
		{[]string{"opencode", "/work/project"}, ""},
		// Anything that is not an exact session id is not a thread.
		{[]string{"opencode", "--session", "planted-opaque-secret"}, ""},
		{[]string{"opencode", "--session", "msg_0123456789abcdefABCDEFGHIJ"}, ""},
		{[]string{"opencode", "--session", ocThread + "x/../y"}, ""},
		{[]string{"opencode", "--session"}, ""},
		{[]string{"opencode", "-s"}, ""},
		{[]string{"opencode", "--Session", ocThread}, ""},
		{[]string{"opencode", "--sessionID", ocThread}, ""},
		{[]string{"opencode", "-sses_0123456789abcdefABCDEFGHIJ"}, ""},
		{[]string{"opencode", "-p", "resume " + ocThread}, ""},
		{[]string{"opencode", "run", "message " + ocThread}, ""},
		{[]string{"opencode", "--session", "ses_short"}, ""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			h, id := Detect(tc.args)
			if h != "opencode" || id != tc.thread {
				t.Fatalf("got %q/%q", h, id)
			}
		})
	}
	// Only the package's launcher script is the harness; another node script
	// that shares the name is not, and neither is prose.
	for _, args := range [][]string{
		{"node", "/home/u/project/bin/opencode", "--session", ocThread},
		{"node", "/home/u/opencode.js", "-s", ocThread},
		{"bash", "-c", "opencode --session " + ocThread},
		{"opencode-helper", "--session", ocThread},
		{"opencodex", "--session", ocThread},
	} {
		if h, id := Detect(args); h != "other" || id != "" {
			t.Fatalf("%v: %q/%q", args, h, id)
		}
	}
	// The flags are opencode's own: another harness ignores them.
	if h, id := Detect([]string{"codex", "--session", ocThread}); h != "codex" || id != "" {
		t.Fatalf("codex got %q/%q", h, id)
	}
	if h, id := Detect([]string{"qwen", "-s", ocThread}); h != "qwen" || id != "" {
		t.Fatalf("qwen got %q/%q", h, id)
	}
	// And a UUID is not an opencode session.
	if h, id := Detect([]string{"opencode", "--session", threadFixture}); h != "opencode" || id != "" {
		t.Fatalf("uuid bound for opencode: %q/%q", h, id)
	}
}

func TestNormalizeThreadIDPerHarness(t *testing.T) {
	for _, tc := range []struct{ harness, id, want string }{
		{"opencode", ocThread, ocThread},
		{"opencode", strings.ToLower(ocThread), strings.ToLower(ocThread)},
		{"opencode", threadFixture, ""},
		{"opencode", "", ""},
		{"opencode", "ses_" + strings.Repeat("a", 15), ""},
		{"claude", ocThread, ""},
		{"qwen", ocThread, ""},
		{"codex", strings.ToUpper(threadFixture), strings.ToLower(threadFixture)},
		{"claude", threadFixture, threadFixture},
		{"qwen", "not-an-id", ""},
	} {
		if got := NormalizeThreadID(tc.harness, tc.id); got != tc.want {
			t.Fatalf("%s %q: got %q want %q", tc.harness, tc.id, got, tc.want)
		}
	}
	if !TranscriptHarness("opencode") || TranscriptHarness("ace") || TranscriptHarness("other") {
		t.Fatal("TranscriptHarness")
	}
}

func opencodeCollector(argv []string, asked *[]string, fds *int) Collector {
	return Collector{Deps: Deps{
		UID: 1000,
		Panes: func(context.Context) ([]RawPane, error) {
			return []RawPane{{Session: "lane", Window: "@1", Target: "%1", Command: "bash", Cwd: "/fixture", PID: 100, ServerPID: 9, TTY: "/dev/pts/1"}}, nil
		},
		Processes: func(context.Context) ([]Process, error) {
			return []Process{{PID: 100, Parent: 9, UID: 1000, TTY: "/dev/pts/1"}, {PID: 101, Parent: 100, UID: 1000, TTY: "/dev/pts/1"}}, nil
		},
		Argv: func(_ context.Context, p Process) ([]string, error) {
			if p.PID == 101 {
				return argv, nil
			}
			return []string{"bash"}, nil
		},
		ThreadID: func(context.Context, Process, string) (string, error) {
			*fds++
			return "", nil
		},
		Transcript: func(_ context.Context, harness, id string) (Transcript, error) {
			*asked = append(*asked, harness+":"+id)
			return Transcript{Turns: 3, TurnsExact: true, AdapterVersion: "opencode/1", Digest: "last words"}, nil
		},
	}}
}

func TestInventoryOpencodeLaneHasThreadAndTranscript(t *testing.T) {
	var asked []string
	var fds int
	r, err := opencodeCollector([]string{"opencode", "--session", ocThread}, &asked, &fds).Collect(context.Background())
	if err != nil || len(r.Panes) != 1 {
		t.Fatalf("collect: %v", err)
	}
	p := r.Panes[0]
	if p.Harness != "opencode" || p.ThreadID != ocThread || p.PIDThreads[101] != ocThread || p.Transcript == nil || !p.Transcript.Available {
		t.Fatalf("pane %+v", p)
	}
	raw, err := Encode(r)
	if err != nil || !strings.Contains(string(raw), `"adapter_version":"opencode/1"`) || !strings.Contains(string(raw), `"thread_id":"`+ocThread+`"`) || !strings.Contains(string(raw), `"harness":"opencode"`) {
		t.Fatalf("encode: %v %s", err, raw)
	}
	// The id reaches the summary seam exactly as observed, not lower cased.
	if strings.Join(asked, ",") != "opencode:"+ocThread {
		t.Fatalf("asked %v", asked)
	}
	if fds != 0 {
		t.Fatalf("descriptors were consulted %d times for a harness that holds one database", fds)
	}
	// With no --session there is no thread, no descriptor lookup and no summary.
	asked = nil
	r, err = opencodeCollector([]string{"opencode"}, &asked, &fds).Collect(context.Background())
	if err != nil || r.Panes[0].Harness != "opencode" || r.Panes[0].ThreadID != "" || r.Panes[0].Transcript != nil || len(asked) != 0 || fds != 0 {
		t.Fatalf("unbound opencode lane: %+v %v asked=%v fds=%d", r.Panes[0], err, asked, fds)
	}
	r, err = opencodeCollector([]string{"opencode", "-c"}, &asked, &fds).Collect(context.Background())
	if err != nil || r.Panes[0].ThreadID != "" || len(asked) != 0 {
		t.Fatalf("--continue bound a session: %+v", r.Panes[0])
	}
	r, err = opencodeCollector([]string{"opencode", "--session", ocThread, "--fork"}, &asked, &fds).Collect(context.Background())
	if err != nil || r.Panes[0].ThreadID != "" || len(asked) != 0 {
		t.Fatalf("forked opencode lane bound the parent: %+v", r.Panes[0])
	}
}

func TestEncodeDropsAThreadThatIsNotThisHarnesss(t *testing.T) {
	for _, tc := range []struct{ harness, thread, want string }{
		{"opencode", ocThread, ocThread},
		{"opencode", threadFixture, ""},
		{"qwen", ocThread, ""},
		{"claude", ocThread, ""},
		{"codex", ocThread, ""},
		{"claude", threadFixture, threadFixture},
	} {
		raw, err := Encode(Report{Panes: []Pane{{Target: "%1", Harness: tc.harness, ThreadID: tc.thread}}})
		if err != nil {
			t.Fatal(err)
		}
		has := strings.Contains(string(raw), `"thread_id"`)
		if has != (tc.want != "") || (tc.want != "" && !strings.Contains(string(raw), tc.want)) {
			t.Fatalf("%s %q: %s", tc.harness, tc.thread, raw)
		}
	}
}

func TestOpencodeDescriptorsNameNoSession(t *testing.T) {
	proc, home := fakeThreadFDs(t, "<HOME>/.local/share/opencode/opencode.db", "<HOME>/.local/share/opencode/opencode.db-wal")
	if id, err := readThreadFDs(context.Background(), proc, home, 11, "opencode"); id != "" || err != nil {
		t.Fatalf("a database descriptor named a session: %q %v", id, err)
	}
	if got := threadFromPath(home, "opencode", home+"/.local/share/opencode/opencode.db"); got != "" {
		t.Fatalf("path projected %q", got)
	}
	id, err := nativeThreadID(context.Background(), 1000, Process{PID: 11}, home, proc, "opencode", nil)
	if id != "" || err != nil {
		t.Fatalf("native lookup for opencode: %q %v", id, err)
	}
}

func TestArgvSecretsKeepSessionIDsButScrubOtherSessionValues(t *testing.T) {
	for _, argv := range [][]string{
		{"opencode", "--session", ocThread}, {"opencode", "--session=" + ocThread}, {"opencode", "-s", ocThread},
	} {
		if got := argvSecrets(argv); len(got) != 0 {
			t.Fatalf("%v: session id treated as a secret: %v", argv, got)
		}
	}
	for _, argv := range [][]string{
		{"opencode", "--session", "planted-opaque-secret"}, {"opencode", "--session=planted-opaque-secret"},
		{"tool", "--session", ocThread + "x/y"},
	} {
		if got := argvSecrets(argv); len(got) != 1 {
			t.Fatalf("%v: value not scrubbed: %v", argv, got)
		}
	}
}
