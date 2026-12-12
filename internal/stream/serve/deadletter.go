package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/redact"
)

const (
	deadLetterFile      = "deadletter.jsonl"
	deadLetterPrevious  = "deadletter.1.jsonl"
	deadLetterMaxBytes  = 50 << 20
	deadLetterMaxAge    = 7 * 24 * time.Hour
	deadLetterPrefix    = 512
	deadLetterKeepLast  = 5
	deadLetterMaxRecord = 4096
)

// DeadLetter is one refused input: an unparseable, oversize or unevaluable
// line. It keeps the envelope and at most the first 512 bytes, redacted.
type DeadLetter struct {
	TWallNS  int64  `json:"t_wall_ns,string"`
	StreamID string `json:"stream_id"`
	SourceID string `json:"source_id"`
	Seq      uint64 `json:"seq,string"`
	RawRef   string `json:"raw_ref"`
	Reason   string `json:"reason"`
	Prefix   string `json:"prefix"`
}

// deadLetters is the rotating dead-letter file shared by every stream. It is
// capped at 50 MB per file with one previous file kept for at most 7 days.
type deadLetters struct {
	mu    sync.Mutex
	dir   string
	f     *os.File
	size  int64
	count map[string]uint64
	last  map[string][]DeadLetter
	err   error
}

func openDeadLetters(dir string) *deadLetters {
	d := &deadLetters{dir: dir, count: map[string]uint64{}, last: map[string][]DeadLetter{}}
	d.expirePrevious()
	d.open()
	return d
}

func (d *deadLetters) open() {
	f, err := os.OpenFile(filepath.Join(d.dir, deadLetterFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		d.err = err
		return
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		d.err = err
		return
	}
	d.f, d.size, d.err = f, info.Size(), nil
}

func (d *deadLetters) expirePrevious() {
	prev := filepath.Join(d.dir, deadLetterPrevious)
	if info, err := os.Stat(prev); err == nil && time.Since(info.ModTime()) > deadLetterMaxAge {
		_ = os.Remove(prev)
	}
}

// add records a refused line. A write failure is counted and reported in
// status; it never stops evaluation, because the line was already refused.
func (d *deadLetters) add(r DeadLetter, raw string) {
	r.Prefix = redactPrefix(raw, deadLetterPrefix)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.count[r.StreamID]++
	last := append(d.last[r.StreamID], r)
	if len(last) > deadLetterKeepLast {
		last = last[len(last)-deadLetterKeepLast:]
	}
	d.last[r.StreamID] = last
	line, err := json.Marshal(r)
	if err != nil || len(line) > deadLetterMaxRecord {
		return
	}
	line = append(line, '\n')
	if d.f != nil && d.size+int64(len(line)) > deadLetterMaxBytes {
		d.f.Close()
		d.f = nil
		_ = os.Rename(filepath.Join(d.dir, deadLetterFile), filepath.Join(d.dir, deadLetterPrevious))
		d.open()
	}
	if d.f == nil {
		d.expirePrevious()
		d.open()
		if d.f == nil {
			return
		}
	}
	n, err := d.f.Write(line)
	d.size += int64(n)
	if err != nil {
		d.err = err
	}
}

func (d *deadLetters) snapshot(streamID string) (uint64, []DeadLetter, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	errText := ""
	if d.err != nil {
		errText = "dead-letter file unavailable"
	}
	return d.count[streamID], append([]DeadLetter(nil), d.last[streamID]...), errText
}

func (d *deadLetters) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.f != nil {
		d.f.Close()
		d.f = nil
	}
}

// redactPrefix cuts raw to at most limit bytes on a rune boundary, then
// redacts secret-shaped spans. Invalid UTF-8 is replaced, never echoed.
func redactPrefix(raw string, limit int) string {
	raw = strings.TrimRight(raw, "\r\n")
	if len(raw) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(raw[cut]) {
			cut--
		}
		raw = raw[:cut]
	}
	return redact.Text(strings.ToValidUTF8(raw, "�"))
}
