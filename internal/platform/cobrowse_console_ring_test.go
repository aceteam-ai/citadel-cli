package platform

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func fillRing(r *consoleRing, n int) {
	for i := 1; i <= n; i++ {
		r.add(ConsoleEntry{Text: fmt.Sprint(i)}, float64(i))
	}
}

func TestConsoleRingEvictsTheOldest(t *testing.T) {
	var r consoleRing
	fillRing(&r, MaxConsoleEntries+7)
	p := r.read(0, 0)
	if len(p.Entries) != MaxConsoleEntries || p.Entries[0].Seq != 8 || p.Entries[0].Text != "8" {
		t.Fatalf("got %d entries starting at %+v", len(p.Entries), p.Entries[0])
	}
	if last := p.Entries[len(p.Entries)-1].Seq; last != MaxConsoleEntries+7 || p.NextSeq != last+1 {
		t.Fatalf("last = %d, next = %d", last, p.NextSeq)
	}
	r.close()
	r.add(ConsoleEntry{Text: "late"}, 1e15)
	if p := r.read(0, 0); len(p.Entries) != 0 {
		t.Fatalf("a closed ring still holds %d entries", len(p.Entries))
	}
}

func TestConsoleRingPages(t *testing.T) {
	var r consoleRing
	if p := r.read(0, 0); p.Entries == nil || len(p.Entries) != 0 || p.NextSeq != 1 {
		t.Fatalf("empty ring = %+v", p)
	}
	fillRing(&r, 5)
	var got []string
	since := uint64(0)
	for range 4 {
		p := r.read(since, 2)
		for _, e := range p.Entries {
			got = append(got, e.Text)
		}
		since = p.NextSeq
	}
	if strings.Join(got, ",") != "1,2,3,4,5" || since != 6 {
		t.Fatalf("paged %v, next %d", got, since)
	}
	if p := r.read(6, 0); len(p.Entries) != 0 || p.NextSeq != 6 {
		t.Fatalf("read at the end = %+v", p)
	}
	// A position from before a worker restart lies beyond the new ring.
	if p := r.read(400, 0); len(p.Entries) != 5 || p.NextSeq != 6 {
		t.Fatalf("read beyond the ring = %+v", p)
	}
}

func TestConsoleTextIsBounded(t *testing.T) {
	var r consoleRing
	r.add(ConsoleEntry{Text: strings.Repeat("é", MaxConsoleTextBytes), URL: "http://x/" + strings.Repeat("u", 3*maxConsoleURLBytes)}, 1)
	r.add(ConsoleEntry{Text: strings.Repeat("a", MaxConsoleTextBytes)}, 2)
	got := r.read(0, 0).Entries
	if n := len(got[0].Text); n > MaxConsoleTextBytes || n < MaxConsoleTextBytes-4 || !utf8.ValidString(got[0].Text) || !strings.HasSuffix(got[0].Text, "…") {
		t.Fatalf("long text is %d bytes, valid %v", n, utf8.ValidString(got[0].Text))
	}
	r.add(ConsoleEntry{URL: "http://x/a?token=console-secret&q=1"}, 3)
	if u := r.read(3, 0).Entries[0].URL; strings.Contains(u, "console-secret") || !strings.HasSuffix(u, "&q=1") {
		t.Fatalf("url = %q", u)
	}
	if len(got[0].URL) > maxConsoleURLBytes {
		t.Fatalf("url is %d bytes", len(got[0].URL))
	}
	if len(got[1].Text) != MaxConsoleTextBytes || strings.HasSuffix(got[1].Text, "…") {
		t.Fatal("text at the bound was cut")
	}
}

func TestParseConsoleEvent(t *testing.T) {
	for _, tc := range []struct {
		name, raw, level, text, url string
		line                        int
	}{
		{"console", `{"method":"Runtime.consoleAPICalled","params":{"type":"error","timestamp":1000,"args":[{"type":"string","value":"a"},{"type":"number","value":2,"description":"2"},{"type":"undefined"},{"type":"object","description":"Object","preview":{"properties":[{"name":"k","value":"v"}]}},{"type":"object","subtype":"array","description":"Array(1)","preview":{"overflow":true,"properties":[{"name":"0","value":"9"}]}}],"stackTrace":{"callFrames":[{"url":"http://x/a.js","lineNumber":4}]}}}`,
			"error", "a 2 undefined {k: v} [9, …]", "http://x/a.js", 5},
		{"exception", `{"method":"Runtime.exceptionThrown","params":{"timestamp":1000,"exceptionDetails":{"text":"Uncaught","url":"http://x/b.js","lineNumber":0,"exception":{"type":"object","subtype":"error","description":"Error: boom\n    at b.js:1"}}}}`,
			"error", "Uncaught Error: boom\n    at b.js:1", "http://x/b.js", 1},
		{"log", `{"method":"Log.entryAdded","params":{"entry":{"level":"verbose","text":"slow","timestamp":1000,"url":"http://x/c"}}}`,
			"debug", "slow", "http://x/c", 0},
	} {
		e, at, ok := parseConsoleEvent([]byte(tc.raw))
		if !ok || at != 1000 || e.Level != tc.level || e.Text != tc.text || e.URL != tc.url || e.Line != tc.line || e.Time != "1970-01-01T00:00:01.000Z" {
			t.Errorf("%s: ok=%v at=%v %+v", tc.name, ok, at, e)
		}
	}
	for _, raw := range []string{`{"id":1,"result":{}}`, `{"method":"Runtime.executionContextCreated","params":{}}`, `{"method":"Runtime.consoleAPICalled","params":{"type":"endGroup"}}`, `nope`} {
		if _, _, ok := parseConsoleEvent([]byte(raw)); ok {
			t.Errorf("%s was taken for a console line", raw)
		}
	}
}
