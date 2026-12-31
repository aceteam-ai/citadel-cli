package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func consoleCall(text string, at time.Time) map[string]any {
	return map[string]any{"method": "Runtime.consoleAPICalled", "params": map[string]any{
		"type": "log", "timestamp": float64(at.UnixMicro()) / 1000,
		"args": []any{map[string]any{"type": "string", "value": text}},
	}}
}

func waitConsole(t *testing.T, s *cobrowseSession, want ...string) {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got = nil
		for _, e := range s.console.read(0, 0).Entries {
			got = append(got, e.Text)
		}
		if len(got) >= len(want) {
			break
		}
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("console = %q, want %q", got, want)
	}
}

// One page, one browser: a reconnect replays old events, a human's turn is
// never captured, an oversized message does not end the capture, and stopping
// the session drops the buffer.
func TestConsoleCaptureLifecycle(t *testing.T) {
	f := startTrackCDP(t, "B1", [2]string{"a", "http://app.test/"})
	s := &cobrowseSession{id: "con", state: SessionRunning, proc: &cobrowseProc{debugPort: f.port, browserID: "B1", exited: make(chan struct{})}}
	chooserReconnectDelay.Store(int64(25 * time.Millisecond))
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); s.watchConsole(f.port, stop) }()
	t.Cleanup(func() {
		close(stop)
		<-done
		chooserReconnectDelay.Store(int64(time.Second))
	})
	push := f.pushChan("a" + consolePush)
	base := time.Now()
	push <- consoleCall("one", base)
	waitConsole(t, s, "one")
	push <- consoleCall(strings.Repeat("x", maxConsoleMessageBytes), base.Add(time.Millisecond))
	push <- consoleCall("two", base.Add(2*time.Millisecond))
	waitConsole(t, s, "one", "a console message was too large to capture", "two")

	s.mu.Lock()
	s.explicitHandoff = true
	s.mu.Unlock()
	push <- consoleCall("human", time.Now())
	time.Sleep(200 * time.Millisecond)
	m := newCobrowseSessionManager(t.TempDir(), 1)
	m.sessions[s.id] = s
	if _, err := m.ConsoleRead(s.id, 0, 0); err != ErrHandedOff {
		t.Fatalf("read during a handoff = %v", err)
	}
	s.mu.Lock()
	s.console.dropUntilNow() // what Resume does
	s.explicitHandoff = false
	s.mu.Unlock()

	// The browser replays everything to a new connection.
	f.mu.Lock()
	conns := len(f.conns["a"+consolePush])
	for _, c := range f.conns["a"+consolePush] {
		_ = c.Close()
	}
	f.mu.Unlock()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		f.mu.Lock()
		n := len(f.conns["a"+consolePush])
		f.mu.Unlock()
		if n > conns {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the capture did not reconnect")
		}
	}
	// The dead connection's writer may still take an event, so replay twice.
	for range 2 {
		push <- consoleCall("one", base)
	}
	time.Sleep(200 * time.Millisecond)
	s.console.add(ConsoleEntry{Text: "human replay"}, float64(base.UnixMilli()))
	waitConsole(t, s, "one", "a console message was too large to capture", "two")

	s.stopChooserWatch()
	waitConsole(t, s)
}

// An object that comes without its preview gets it from the page, entries keep
// their order meanwhile, and a missing answer does not hide them.
func TestConsoleFetchesMissingPreviews(t *testing.T) {
	f := startTrackCDP(t, "B1", [2]string{"a", "http://app.test/"})
	s := &cobrowseSession{id: "con", state: SessionRunning, proc: &cobrowseProc{debugPort: f.port, browserID: "B1", exited: make(chan struct{})}}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); s.watchConsole(f.port, stop) }()
	t.Cleanup(func() { close(stop); <-done })
	push := f.pushChan("a" + consolePush)
	base := time.Now()
	object := func(at time.Time) map[string]any {
		ev := consoleCall("bad", at)
		params := ev["params"].(map[string]any)
		params["args"] = append(params["args"].([]any), map[string]any{"type": "object", "description": "Object", "objectId": "o1"})
		return ev
	}
	push <- object(base)
	push <- consoleCall("after", base.Add(time.Millisecond))
	push <- map[string]any{"id": consoleLogEnable + 1, "result": map[string]any{"result": map[string]any{
		"type": "object", "description": "Object", "preview": map[string]any{"properties": []any{map[string]any{"name": "code", "value": "7"}}},
	}}}
	waitConsole(t, s, "bad {code: 7}", "after")
	push <- object(base.Add(2 * time.Millisecond)) // never answered
	push <- consoleCall("last", base.Add(3*time.Millisecond))
	waitConsole(t, s, "bad {code: 7}", "after", "bad Object", "last")
}

// Recording follows the main document, whatever the page list said when the
// page was chosen.
func TestConsoleRecordsOnlyAdmittedDocuments(t *testing.T) {
	f := startTrackCDP(t, "B1", [2]string{"a", "http://ok.test/"})
	t.Cleanup(func() { dropTargetSet(f.port) })
	targetSetFor(f.port).configure("con", func(ctx context.Context, raw string) error {
		if strings.Contains(raw, "bad.test") {
			return errors.New("refused")
		}
		return schemePolicy(ctx, raw)
	}, nil)
	s := &cobrowseSession{id: "con", state: SessionRunning, tracking: true, proc: &cobrowseProc{debugPort: f.port, browserID: "B1", exited: make(chan struct{})}}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); s.watchConsole(f.port, stop) }()
	t.Cleanup(func() { close(stop); <-done })
	push := f.pushChan("a" + consolePush)
	at := time.Now()
	say := func(text string) {
		at = at.Add(time.Millisecond)
		push <- consoleCall(text, at)
	}
	visit := func(frame map[string]any) {
		push <- map[string]any{"method": "Page.frameNavigated", "params": map[string]any{"frame": frame}}
	}
	say("first")
	for _, address := range []string{"http://bad.test/", "chrome://signin/", "data:text/html,x", "http://ok.test/" + strings.Repeat("x", maxConsoleMessageBytes)} {
		visit(map[string]any{"id": "a", "url": address})
		say("refused")
		// Neither a subframe nor its long address speaks for the page.
		visit(map[string]any{"id": "sub", "parentId": "a", "url": "http://ok.test/"})
		say("refused")
	}
	visit(map[string]any{"id": "a", "url": "chrome-error://chromewebdata/", "unreachableUrl": "http://bad.test/"})
	say("refused")
	visit(map[string]any{"id": "a", "url": "http://ok.test/two"})
	visit(map[string]any{"id": "sub", "parentId": "a", "url": "http://ok.test/" + strings.Repeat("x", maxConsoleMessageBytes)})
	say("last")
	waitConsole(t, s, "first", "last")
}

// A page that closes while its address is judged must not leave a refusal
// behind for the other pages of that site.
func TestAbandonedVerdictIsNotRemembered(t *testing.T) {
	set := newTargetSet()
	ctx, cancel := context.WithCancel(t.Context())
	set.configure("con", func(ctx context.Context, _ string) error { cancel(); return ctx.Err() }, nil)
	if err := set.admits(ctx, "http://ok.test/"); err == nil {
		t.Fatal("an abandoned verdict admitted the page")
	}
	set.configure("con", func(context.Context, string) error { return nil }, nil)
	if err := set.admits(t.Context(), "http://ok.test/"); err != nil {
		t.Fatalf("later verdict = %v", err)
	}
}

// Captured text never reaches the status, the registry record or the log, from
// the first event to the end of the session.
func TestConsoleStaysOutOfStatusRecordAndLog(t *testing.T) {
	const secret = "console-sentinel-text"
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })

	f := startTrackCDP(t, "B1", [2]string{"a", "http://app.test/"})
	dir := t.TempDir()
	m := newCobrowseSessionManager(dir, 1)
	s := &cobrowseSession{id: "cb-0123456789abcdef", state: SessionRunning, regDir: filepath.Join(dir, "registry"), profile: filepath.Join(dir, "p"), proc: &cobrowseProc{debugPort: f.port, browserID: "B1", exited: make(chan struct{})}}
	m.sessions[s.id] = s
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); s.watchConsole(f.port, stop) }()
	end := sync.OnceFunc(func() { close(stop); <-done })
	t.Cleanup(end)

	push := f.pushChan("a" + consolePush)
	push <- consoleCall(secret, time.Now())
	waitConsole(t, s, secret)
	page, err := m.ConsoleRead(s.id, 0, 0)
	if err != nil || len(page.Entries) != 1 || page.Entries[0].Text != secret {
		t.Fatalf("console_read = %+v, %v", page, err)
	}
	st, _ := s.statusBase()
	if st.ConsoleCapture != ConsoleCaptureV1 {
		t.Fatalf("console_capture = %q", st.ConsoleCapture)
	}
	raw, err := json.Marshal(st)
	if err != nil || strings.Contains(string(raw), secret) {
		t.Fatalf("status leaks the console: %v", err)
	}
	if adoptionSupported {
		s.persistRecord()
		rec, err := os.ReadFile(recordFile(s.regDir, s.id))
		if err != nil {
			t.Fatalf("no record was written: %v; log: %s", err, logged.String())
		}
		if strings.Contains(string(rec), secret) {
			t.Error("the registry record holds console text")
		}
	}
	end()
	s.stopChooserWatch()
	log.SetOutput(prev)
	if strings.Contains(logged.String(), secret) {
		t.Error("the log holds console text")
	}
}
