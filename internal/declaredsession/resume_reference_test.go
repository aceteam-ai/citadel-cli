package declaredsession

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// memResumes is an in-memory resume.json. Every fixture here is a fake: no
// harness, PTY, socket or service manager is started.
type memResumes struct {
	ref    *ResumeReference
	writes int
	fail   bool
}

func (m *memResumes) ReadResume() (ResumeReference, bool, error) {
	if m.ref == nil {
		return ResumeReference{}, false, nil
	}
	return *m.ref, true, nil
}

func (m *memResumes) WriteResume(ref ResumeReference) error {
	if m.fail {
		return ErrUnavailable
	}
	copied := ref
	m.ref, m.writes = &copied, m.writes+1
	return nil
}

// transcripts is a fake transcript store keyed by cwd then id.
type transcripts map[string]map[string]bool

func (t transcripts) present(_ string, cwd, id string) bool { return t[cwd][id] }

func (t transcripts) add(cwd, id string) {
	if t[cwd] == nil {
		t[cwd] = map[string]bool{}
	}
	t[cwd][id] = true
}

func claudeHolder(t *testing.T, name, cwd string, store *memResumes, files transcripts) (*holder, *[]string) {
	t.Helper()
	h, _ := holderFixture()
	h.declaration.Name, h.state.Name = name, name
	h.declaration.Harness, h.declaration.Cwd = resumeHarnessClaude, cwd
	h.declaration.Command = []string{"claude", "--name", name}
	h.state.ChildGeneration = 0 // a holder started after a reboot
	h.resumes, h.transcript = store, files.present
	h.environment = SpawnSpec{Env: []string{"HOME=/home/test", "PATH=/bin"}}
	argv := &[]string{}
	h.spawn = func(_ Declaration, args, _ []string, _ uint64) (holderChild, error) {
		*argv = append([]string(nil), args...)
		return newFakeChild(), nil
	}
	return h, argv
}

func startAndStop(t *testing.T, h *holder) {
	t.Helper()
	if err := h.startChild(); err != nil {
		t.Fatal(err)
	}
	h.terminal.stop()
	h.readCancel()
	<-h.readDone
}

func TestRebootedHolderResumesTheSameConversation(t *testing.T) {
	store, files := &memResumes{}, transcripts{}
	first, argv := claudeHolder(t, "bizdev", "/home/test", store, files)
	startAndStop(t, first)
	if store.ref == nil || store.ref.Source != "holder" || !validResumeID(store.ref.ID) {
		t.Fatalf("first start recorded no reference: %#v", store.ref)
	}
	id := store.ref.ID
	if !reflect.DeepEqual(*argv, []string{"/bin/claude", "--name", "bizdev", "--session-id", id}) || first.state.ResumeID != id || first.state.ResumeStatus != "" {
		t.Fatalf("first start argv %q state %#v", *argv, first.state)
	}
	files.add("/home/test", id) // the harness wrote its transcript

	rebooted, argv := claudeHolder(t, "bizdev", "/home/test", store, files)
	startAndStop(t, rebooted)
	if !reflect.DeepEqual(*argv, []string{"/bin/claude", "--name", "bizdev", "--resume", id}) {
		t.Fatalf("rebooted holder did not resume %s: %q", id, *argv)
	}
	if rebooted.state.ResumeID != id || rebooted.state.ResumeStatus != ResumeStatusResumed || store.ref.ID != id || store.writes != 1 {
		t.Fatalf("resume state %#v record %#v writes %d", rebooted.state, store.ref, store.writes)
	}
}

func TestMissingTranscriptFallsBackWithResumeUnavailable(t *testing.T) {
	old := "11111111-2222-4333-8444-555555555555"
	store := &memResumes{ref: &ResumeReference{Version: 1, Name: "bizdev", Harness: resumeHarnessClaude, ID: old, Source: "holder", RecordedAt: time.Now()}}
	files := transcripts{}
	files.add("/home/other", old) // same id under another cwd is not this session's transcript
	files.add("/home/test", "99999999-2222-4333-8444-555555555555")
	h, argv := claudeHolder(t, "bizdev", "/home/test", store, files)
	startAndStop(t, h)
	if h.state.ResumeStatus != ResumeStatusUnavailable || h.state.ResumeID == old || store.ref.ID == old {
		t.Fatalf("state %#v record %#v", h.state, store.ref)
	}
	for _, arg := range *argv {
		if arg == "--resume" || arg == old || strings.HasPrefix(arg, "99999999") {
			t.Fatalf("fallback resumed a session: %q", *argv)
		}
	}
	if !reflect.DeepEqual((*argv)[:3], []string{"/bin/claude", "--name", "bizdev"}) || (*argv)[3] != "--session-id" || (*argv)[4] != store.ref.ID {
		t.Fatalf("fallback is not the plain declared command: %q", *argv)
	}
}

func TestConcurrentSessionsOfOneHarnessEachResumeTheirOwnID(t *testing.T) {
	files := transcripts{}
	stores := map[string]*memResumes{"alpha": {}, "beta": {}}
	ids := map[string]string{}
	for _, name := range []string{"alpha", "beta"} {
		h, _ := claudeHolder(t, name, "/home/test", stores[name], files) // one shared cwd
		startAndStop(t, h)
		ids[name] = stores[name].ref.ID
		files.add("/home/test", ids[name])
	}
	if ids["alpha"] == ids["beta"] {
		t.Fatal("two sessions share one conversation id")
	}
	// Resume in the opposite order: recency must not decide which id is used.
	for _, name := range []string{"beta", "alpha"} {
		h, argv := claudeHolder(t, name, "/home/test", stores[name], files)
		startAndStop(t, h)
		if (*argv)[len(*argv)-1] != ids[name] || (*argv)[len(*argv)-2] != "--resume" || h.state.ResumeID != ids[name] {
			t.Fatalf("%s resumed %q, want %s", name, *argv, ids[name])
		}
	}
}

func TestCrashRestartInsideHolderResumesToo(t *testing.T) {
	store, files := &memResumes{}, transcripts{}
	h, argv := claudeHolder(t, "bizdev", "/home/test", store, files)
	startAndStop(t, h)
	id := store.ref.ID
	files.add("/home/test", id)
	h.child = nil // the child exited; the holder respawns the next generation
	startAndStop(t, h)
	if (*argv)[len(*argv)-1] != id || h.state.ChildGeneration != 2 {
		t.Fatalf("restart argv %q", *argv)
	}
}

func TestUnwritableReferenceRefusesTheSpawn(t *testing.T) {
	store, files := &memResumes{fail: true}, transcripts{}
	h, argv := claudeHolder(t, "bizdev", "/home/test", store, files)
	if err := h.startChild(); err == nil || len(*argv) != 0 || h.child != nil {
		t.Fatal("spawned under an id that is not durable")
	}
}

func TestResumePlanLeavesOtherDeclarationsAlone(t *testing.T) {
	pinned := "11111111-2222-4333-8444-555555555555"
	base := defaultDeclaration()
	base.Name, base.Harness, base.Cwd = "x", resumeHarnessClaude, "/w"
	in := resumeInputs{transcript: func(string) bool { return true }, newID: newResumeID, now: time.Now()}
	for name, mutate := range map[string]func(*Declaration){
		"other harness":   func(d *Declaration) { d.Harness, d.Command = "codex", []string{"codex"} },
		"command_restart": func(d *Declaration) { d.Command, d.CommandRestart = []string{"claude"}, []string{"claude", "-c"} },
		"continue":        func(d *Declaration) { d.Command = []string{"claude", "--continue"} },
		"resume":          func(d *Declaration) { d.Command = []string{"claude", "-r", pinned} },
		"print":           func(d *Declaration) { d.Command = []string{"claude", "-p", "hi"} },
		"bad pin":         func(d *Declaration) { d.Command = []string{"claude", "--session-id", "not-a-uuid"} },
		"wrapper":         func(d *Declaration) { d.Command = []string{"sh", "-c", "claude"} },
		"end of flags":    func(d *Declaration) { d.Command = []string{"claude", "--", "hi"} },
		"container":       func(d *Declaration) { d.Command, d.Runtime = []string{"claude"}, &RuntimeSpec{Kind: "container"} },
	} {
		d := base
		mutate(&d)
		if _, managed, err := planClaudeResume(d, in); managed || err != nil {
			t.Fatalf("%s: node took over conversation choice", name)
		}
	}
	d := base
	d.Command = []string{"claude", "--session-id=" + pinned, "--name", "x"}
	plan, managed, err := planClaudeResume(d, in)
	if !managed || err != nil || !reflect.DeepEqual(plan.argv, []string{"claude", "--name", "x", "--resume", pinned}) || plan.ref.Source != "declared" {
		t.Fatalf("pinned id: %#v", plan)
	}
	in.transcript = func(string) bool { return false }
	plan, _, _ = planClaudeResume(d, in)
	if !reflect.DeepEqual(plan.argv, d.Command) || plan.status != "" || plan.ref.ID != pinned {
		t.Fatalf("first start of a pinned id: %#v", plan)
	}
}

func TestClaudeTranscriptPresentChecksOnlyTheExactPath(t *testing.T) {
	root := t.TempDir()
	id := "11111111-2222-4333-8444-555555555555"
	cwd := "/home/test/work.dir"
	dir := filepath.Join(root, "projects", "-home-test-work-dir")
	if os.MkdirAll(dir, 0o700) != nil || os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte("{}\n"), 0o600) != nil {
		t.Fatal("fixture")
	}
	if !claudeTranscriptPresent(root, cwd, id) {
		t.Fatal("transcript not found")
	}
	if claudeTranscriptPresent(root, "/home/test/other", id) || claudeTranscriptPresent(root, cwd, "11111111-2222-4333-8444-555555555556") || claudeTranscriptPresent(root, cwd, "../x") {
		t.Fatal("matched a path that is not this session's transcript")
	}
	link := "22222222-2222-4333-8444-555555555555"
	if os.Symlink(filepath.Join(dir, id+".jsonl"), filepath.Join(dir, link+".jsonl")) == nil && claudeTranscriptPresent(root, cwd, link) {
		t.Fatal("followed a symlinked transcript")
	}
}

func TestResumeFollowsTheDeclaredConfigDir(t *testing.T) {
	const id = "11111111-2222-4333-8444-555555555555"
	config := t.TempDir()
	dir := filepath.Join(config, "projects", "-home-test")
	if os.MkdirAll(dir, 0o700) != nil || os.WriteFile(filepath.Join(dir, id+".jsonl"), nil, 0o600) != nil {
		t.Fatal("fixture")
	}
	store := &memResumes{ref: &ResumeReference{Version: 1, Name: "bizdev", Harness: resumeHarnessClaude, ID: id, Source: "holder", RecordedAt: time.Now()}}
	h, argv := claudeHolder(t, "bizdev", "/home/test", store, nil)
	h.transcript = nil // the production check
	h.environment.Env = append(h.environment.Env, "CLAUDE_CONFIG_DIR="+config)
	startAndStop(t, h)
	if (*argv)[len(*argv)-1] != id || h.state.ResumeStatus != ResumeStatusResumed {
		t.Fatalf("declared config directory ignored: %q", *argv)
	}
}
