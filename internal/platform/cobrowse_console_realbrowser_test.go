package platform

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// runConsoleRealBrowser is the shared real-browser scenario (citadel-cli#2659):
// a console.error, an uncaught exception and a browser log entry, then the
// console of the next page after a navigation.
func runConsoleRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, "<!doctype html><title>one</title>\n<script>\nconsole.error('bad thing', {code: 7});\nsetTimeout(() => { throw new Error('boom') }, 0);\n</script><img src=\"/missing.png\">")
		case "/two":
			fmt.Fprint(w, `<!doctype html><title>two</title><script>console.log('second page')</script>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	st, err := m.StartSession(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	if st.ConsoleCapture != ConsoleCaptureV1 {
		t.Fatalf("console_capture = %q", st.ConsoleCapture)
	}
	var page ConsolePage
	find := func(level, text string) ConsoleEntry {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if page, err = m.ConsoleRead(st.ID, 0, 0); err != nil {
				t.Fatal(err)
			}
			for _, e := range page.Entries {
				if e.Level == level && strings.Contains(e.Text, text) {
					return e
				}
			}
		}
		t.Fatalf("no %s entry with %q in %+v", level, text, page.Entries)
		return ConsoleEntry{}
	}
	if e := find("error", "bad thing {code: 7}"); e.URL != srv.URL+"/" || e.Line != 3 {
		t.Errorf("console.error at %s:%d", e.URL, e.Line)
	}
	if e := find("error", "Uncaught Error: boom"); e.URL != srv.URL+"/" || e.Line != 4 {
		t.Errorf("exception at %s:%d", e.URL, e.Line)
	}
	if e := find("error", "404"); e.URL != srv.URL+"/missing.png" {
		t.Errorf("log entry for %s", e.URL)
	}
	// A capture that attaches after the page printed gets the same text, though
	// the browser replays old events without object previews.
	m.mu.Lock()
	live := m.sessions[st.ID]
	m.mu.Unlock()
	live.mu.Lock()
	late := &cobrowseSession{id: live.id, proc: live.proc}
	live.mu.Unlock()
	port := late.proc.debugPort
	targets, err := late.consoleTargets(t.Context(), port)
	if err != nil || len(targets) == 0 {
		t.Fatalf("targets = %+v, %v", targets, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		late.followConsole(ctx, port, targets[0].WebSocketDebuggerURL, &consoleCursor{})
	}()
	replayed := func() bool {
		for _, e := range late.console.read(0, 0).Entries {
			if e.Text == "bad thing {code: 7}" {
				return true
			}
		}
		return false
	}
	for deadline := time.Now().Add(20 * time.Second); !replayed() && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	if !replayed() {
		t.Errorf("late capture = %+v", late.console.read(0, 0).Entries)
	}
	next := page.NextSeq
	if _, err := m.Navigate(st.ID, srv.URL+"/two"); err != nil {
		t.Fatal(err)
	}
	if e := find("log", "second page"); e.Seq < next {
		t.Errorf("seq %d is before %d", e.Seq, next)
	}
	seen := map[string]int{}
	for i, e := range page.Entries {
		seen[e.Text]++
		if i > 0 && e.Seq != page.Entries[i-1].Seq+1 {
			t.Errorf("seq %d follows %d", e.Seq, page.Entries[i-1].Seq)
		}
	}
	if seen["bad thing {code: 7}"] != 1 || seen["second page"] != 1 {
		t.Errorf("entries were repeated: %v", seen)
	}
}

// runConsoleRefusedPageRealBrowser follows a page from an allowed address to a
// refused one and back: what the refused page printed is never readable.
func runConsoleRefusedPageRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	const marker = "refused-page-marker"
	var refused string
	printed := make(chan struct{}, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/", "/back":
			fmt.Fprintf(w, `<!doctype html><title>ok</title><script>console.log('allowed %s')</script><a id="go" href="%s">go</a>`, r.URL.Path, refused)
		case "/refused":
			fmt.Fprintf(w, `<!doctype html><title>no</title><script>console.log('%s'); fetch('/printed'); setTimeout(() => { throw new Error('%s') }, 0); setInterval(() => console.log('%s'), 50)</script><img src="/%s.png">`, marker, marker, marker, marker)
		case "/printed":
			printed <- struct{}{}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	// The same server under another host name.
	refused = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/refused"
	m.EnableTargetTracking(func(_ context.Context, raw string) error {
		if strings.HasPrefix(raw, "http://localhost:") {
			return errors.New("refused by the test policy")
		}
		return nil
	}, nil)
	st, err := m.StartSession(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	wait := func(text string) {
		t.Helper()
		var page ConsolePage
		var err error
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if page, err = m.ConsoleRead(st.ID, 0, 0); err != nil {
				continue
			}
			for _, e := range page.Entries {
				if e.Text == text {
					return
				}
			}
		}
		t.Fatalf("no entry %q in %+v, %v", text, page.Entries, err)
	}
	wait("allowed /")
	if _, err := m.Click(st.ID, "#go", nil, nil); err != nil {
		t.Logf("click: %v", err) // the page may already be refused
	}
	select {
	case <-printed:
	case <-time.After(30 * time.Second):
		t.Fatal("the refused page did not load")
	}
	time.Sleep(1500 * time.Millisecond) // more than one pass of the watcher
	if _, err := m.ConsoleRead(st.ID, 0, 0); !errors.Is(err, ErrPageRefused) {
		t.Fatalf("read on the refused page = %v", err)
	}

	// A new connection to the refused page replays what it printed.
	m.mu.Lock()
	live := m.sessions[st.ID]
	m.mu.Unlock()
	live.mu.Lock()
	late := &cobrowseSession{id: live.id, proc: live.proc, tracking: true}
	live.mu.Unlock()
	tg, ok := targetSetFor(late.proc.debugPort).refusedTarget()
	if !ok {
		t.Fatal("no refused page")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	late.followConsole(ctx, late.proc.debugPort, tg.WebSocketDebuggerURL, &consoleCursor{})
	if p := late.console.read(0, 0); len(p.Entries) != 0 {
		t.Errorf("a new connection captured the refused page: %+v", p.Entries[0])
	}

	if _, err := m.Navigate(st.ID, srv.URL+"/back"); err != nil {
		t.Fatal(err)
	}
	wait("allowed /back")
	page, err := m.ConsoleRead(st.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range page.Entries {
		if strings.Contains(e.Text+e.URL, marker) || strings.Contains(e.URL, "localhost") {
			t.Errorf("console_read returned the refused page's entry %+v", e)
		}
	}
}
