// The bounded in-memory buffer for a co-browse session's console
// (citadel-cli#2659). Its text is page content: it is never logged and never
// put in the registry record.
package platform

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// MaxConsoleEntries is the ring size, and the most one read returns.
	MaxConsoleEntries = 500
	// MaxConsoleTextBytes and maxConsoleURLBytes bound one entry.
	MaxConsoleTextBytes = 4096
	maxConsoleURLBytes  = 2048
)

// ConsoleEntry is one console line. Line is 1-based, 0 when unknown.
type ConsoleEntry struct {
	Seq   uint64 `json:"seq"`
	Level string `json:"level"`
	Text  string `json:"text"`
	URL   string `json:"url"`
	Line  int    `json:"line"`
	Time  string `json:"time"`
}

// ConsolePage is one console_read result. NextSeq is the since_seq of the next
// read.
type ConsolePage struct {
	Entries []ConsoleEntry `json:"entries"`
	NextSeq uint64         `json:"next_seq"`
}

// consoleRing keeps the newest MaxConsoleEntries. Sequence numbers start at 1
// and never repeat within one ring.
type consoleRing struct {
	mu      sync.Mutex
	entries []ConsoleEntry
	last    uint64
	closed  bool
	// floor is the browser time (ms) up to which events are dropped: a new
	// connection replays old events, a human's turn included.
	floor float64
}

// dropUntilNow keeps everything printed so far out of the ring, however late
// it is delivered. Entries already recorded stay.
func (r *consoleRing) dropUntilNow() {
	r.mu.Lock()
	r.floor = float64(time.Now().UnixMicro()) / 1000
	r.mu.Unlock()
}

// add records e, printed at browser time at (ms).
func (r *consoleRing) add(e ConsoleEntry, at float64) {
	e.Text = clipUTF8(e.Text, MaxConsoleTextBytes)
	if e.URL != "" {
		// The same rule as the network capture: no secret-named query values.
		e.URL = clipUTF8(redactCapturedURL(e.URL), maxConsoleURLBytes)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || at <= r.floor {
		return
	}
	r.last++
	e.Seq = r.last
	if len(r.entries) == MaxConsoleEntries {
		copy(r.entries, r.entries[1:])
		r.entries[MaxConsoleEntries-1] = e
		return
	}
	r.entries = append(r.entries, e)
}

// read returns up to limit entries whose seq is at least since, oldest first.
// A since beyond the ring comes from before a worker restart, which starts a
// new ring, so it reads from the oldest entry instead of missing the new ones.
func (r *consoleRing) read(since uint64, limit int) ConsolePage {
	if limit <= 0 || limit > MaxConsoleEntries {
		limit = MaxConsoleEntries
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if since > r.last+1 {
		since = 0
	}
	out := ConsolePage{Entries: []ConsoleEntry{}, NextSeq: r.last + 1}
	for _, e := range r.entries {
		if e.Seq < since {
			continue
		}
		if len(out.Entries) == limit {
			out.NextSeq = e.Seq
			break
		}
		out.Entries = append(out.Entries, e)
	}
	return out
}

func (r *consoleRing) close() {
	r.mu.Lock()
	r.entries, r.closed = nil, true
	r.mu.Unlock()
}

// clipUTF8 cuts s to at most n bytes on a rune boundary, marking the cut. The
// result does not share memory with s.
func clipUTF8(s string, n int) string {
	if len(s) <= n {
		return strings.ToValidUTF8(s, "\uFFFD")
	}
	const mark = "…"
	cut := n - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.Clone(s[:cut]) + mark
}

func consoleTime(ms float64) string {
	t := time.Now()
	if ms > 0 {
		t = time.UnixMilli(int64(ms))
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}
