package laneinventory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestInventoryQwenThreadFromArgv(t *testing.T) {
	const other = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, tc := range []struct {
		args   []string
		thread string
	}{
		{[]string{"qwen", "--resume", threadFixture}, threadFixture},
		{[]string{"qwen", "-r", threadFixture}, threadFixture},
		{[]string{"qwen", "--resume=" + threadFixture}, threadFixture},
		{[]string{"qwen", "-r=" + threadFixture}, threadFixture},
		{[]string{"qwen", "--session-id", threadFixture}, threadFixture},
		{[]string{"qwen", "--session-id=" + threadFixture}, threadFixture},
		{[]string{"node", "/usr/lib/node_modules/@qwen-code/qwen-code/cli.js", "--resume", threadFixture}, threadFixture},
		// A fork continues into a new session: the id on argv is the parent.
		{[]string{"qwen", "--resume", threadFixture, "--fork-session"}, ""},
		{[]string{"qwen", "--fork-session", "-r", threadFixture}, ""},
		{[]string{"qwen", "--resume=" + threadFixture, "--fork-session=true"}, ""},
		// yargs also accepts camelCase option names, for the fork flag and the
		// session flags alike.
		{[]string{"qwen", "--resume", threadFixture, "--forkSession"}, ""},
		{[]string{"qwen", "--resume", threadFixture, "--forkSession=true"}, ""},
		{[]string{"qwen", "--resume", threadFixture, "--forkSession=false"}, ""},
		{[]string{"qwen", "--resume", threadFixture, "--fork-session=true"}, ""},
		{[]string{"qwen", "--forkSession", "--resume=" + threadFixture}, ""},
		{[]string{"qwen", "--sessionId", threadFixture}, threadFixture},
		{[]string{"qwen", "--sessionId=" + threadFixture}, threadFixture},
		{[]string{"qwen", "--sessionId", threadFixture, "--forkSession"}, ""},
		{[]string{"qwen", "--Resume", threadFixture}, ""},
		{[]string{"qwen", "--sandboxSessionId", threadFixture}, ""},
		{[]string{"qwen", "--sandbox-session-id", threadFixture}, ""},
		// Anything that is not an exact session id is not a thread.
		{[]string{"qwen", "--resume", "planted-opaque-secret"}, ""},
		{[]string{"qwen", "--resume"}, ""},
		{[]string{"qwen", "--continue"}, ""},
		{[]string{"qwen", "-p", "resume " + threadFixture}, ""},
		{[]string{"qwen", "--resume", threadFixture, "--session-id", other}, other},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			h, id := Detect(tc.args)
			if h != "qwen" || id != tc.thread {
				t.Fatalf("got %q/%q", h, id)
			}
		})
	}
	// The flags are Qwen Code's own. Another harness ignores them.
	if h, id := Detect([]string{"codex", "--session-id", threadFixture}); h != "codex" || id != "" {
		t.Fatalf("codex got %q/%q", h, id)
	}
	if h, id := Detect([]string{"bash", "-c", "qwen --resume " + threadFixture}); h != "other" || id != "" {
		t.Fatalf("prose got %q/%q", h, id)
	}
}

func TestThreadDescriptorQwenPathProjection(t *testing.T) {
	home := filepath.Join(t.TempDir(), "owner")
	chat := filepath.Join(home, ".qwen", "projects", "-work-app", "chats", threadFixture+".jsonl")
	for _, tc := range []struct{ harness, path, want string }{
		{"qwen", chat, threadFixture},
		{"claude", chat, ""}, {"codex", chat, ""},
		{"qwen", strings.Replace(chat, ".jsonl", ".runtime.json", 1), ""},
		{"qwen", chat + " (deleted)", ""},
		{"qwen", strings.Replace(chat, "chats", "other", 1), ""},
		{"qwen", strings.Replace(chat, "chats", "chats/nested", 1), ""},
		{"qwen", filepath.Join(home, ".qwen", "projects", "-work-app", threadFixture+".jsonl"), ""},
		{"qwen", filepath.Join(home, ".qwen", "tmp", "-work-app", "chats", threadFixture+".jsonl"), ""},
		{"qwen", filepath.Join(home, ".qwen", "oauth_creds.json"), ""},
		{"qwen", strings.Replace(chat, threadFixture, "not-an-id", 1), ""},
		{"qwen", strings.Replace(chat, "projects", "projects-extra", 1), ""},
	} {
		if got := threadFromPath(home, tc.harness, tc.path); got != tc.want {
			t.Fatalf("%s projection of %s: got %q, want %q", tc.harness, tc.path, got, tc.want)
		}
	}
	proc, home := fakeThreadFDs(t, "<HOME>/.qwen/projects/-work-app/chats/"+threadFixture+".jsonl", "<HOME>/.qwen/projects/-work-app/chats/"+threadFixture+".runtime.json")
	if id, err := readThreadFDs(context.Background(), proc, home, 11, "qwen"); id != threadFixture || err != nil {
		t.Fatalf("descriptor not projected: %q %v", id, err)
	}
}

// A Qwen lane with a resume id on argv gets a thread and a transcript summary
// from the summary seam; one with none observed gets neither.
func TestInventoryQwenLaneHasThreadAndTranscript(t *testing.T) {
	var asked []string
	build := func(argv []string) Collector {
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
			Transcript: func(_ context.Context, harness, id string) (Transcript, error) {
				asked = append(asked, harness+":"+id)
				return Transcript{Turns: 3, TurnsExact: true, AdapterVersion: "qwen/1", Digest: "last words"}, nil
			},
		}}
	}
	r, err := build([]string{"qwen", "--resume", threadFixture}).Collect(context.Background())
	if err != nil || len(r.Panes) != 1 {
		t.Fatalf("collect: %v", err)
	}
	p := r.Panes[0]
	if p.Harness != "qwen" || p.ThreadID != threadFixture || p.PIDThreads[101] != threadFixture || p.Transcript == nil || !p.Transcript.Available {
		t.Fatalf("pane %+v", p)
	}
	raw, err := Encode(r)
	if err != nil || !strings.Contains(string(raw), `"adapter_version":"qwen/1"`) {
		t.Fatalf("encode: %v %s", err, raw)
	}
	if strings.Join(asked, ",") != "qwen:"+threadFixture {
		t.Fatalf("asked %v", asked)
	}
	asked = nil
	r, err = build([]string{"qwen"}).Collect(context.Background())
	if err != nil || r.Panes[0].ThreadID != "" || r.Panes[0].Transcript != nil || len(asked) != 0 {
		t.Fatalf("unbound qwen lane: %+v %v asked=%v", r.Panes[0], err, asked)
	}
	// A forked resume names the parent, so no thread is bound.
	r, err = build([]string{"qwen", "--resume", threadFixture, "--fork-session"}).Collect(context.Background())
	if err != nil || r.Panes[0].ThreadID != "" || len(asked) != 0 {
		t.Fatalf("forked qwen lane bound the parent: %+v", r.Panes[0])
	}
}
