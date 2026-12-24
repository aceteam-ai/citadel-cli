package platform

import (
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
