package sessiontranscript

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const (
	testID      = "11111111-2222-4333-8444-555555555555"
	testOtherID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

// memSource is a growable in-memory file.
type memSource struct {
	mu   sync.Mutex
	b    []byte
	read int64
}

func (m *memSource) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off >= int64(len(m.b)) {
		return 0, io.EOF
	}
	n := copy(p, m.b[off:])
	m.read += int64(n)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (m *memSource) Size() (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.b)), nil
}
func (m *memSource) append(s string) {
	m.mu.Lock()
	m.b = append(m.b, s...)
	m.mu.Unlock()
}

// layoutSource is a huge virtual file: zeros except for placed segments. It
// counts bytes handed out so tests can bound what a read touched.
type layoutSource struct {
	size int64
	segs []layoutSeg
	read int64
	max  int
}
type layoutSeg struct {
	at   int64
	data []byte
}

func (l *layoutSource) ReadAt(p []byte, off int64) (int, error) {
	if off >= l.size {
		return 0, io.EOF
	}
	n := len(p)
	if off+int64(n) > l.size {
		n = int(l.size - off)
	}
	if n > l.max {
		l.max = n
	}
	for i := range p[:n] {
		p[i] = 0
	}
	for _, s := range l.segs {
		lo, hi := max64(off, s.at), min64(off+int64(n), s.at+int64(len(s.data)))
		if lo < hi {
			copy(p[lo-off:hi-off], s.data[lo-s.at:hi-s.at])
		}
	}
	l.read += int64(n)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
func (l *layoutSource) Size() (int64, error) { return l.size, nil }
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func stamp(i int) string {
	return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second).Format(time.RFC3339)
}

func jsonLine(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw) + "\n"
}

type m = map[string]any

func claudeText(i int, role, text string) string {
	return jsonLine(m{"type": role, "uuid": fmt.Sprintf("uuid-%d", i), "timestamp": stamp(i), "version": "2.1.332",
		"message": m{"id": fmt.Sprintf("msg-%d", i), "role": role, "content": []m{{"type": "text", "text": text}}}})
}

func codexMsg(i int, role, text string) string {
	kind := "input_text"
	if role == "assistant" {
		kind = "output_text"
	}
	return jsonLine(m{"timestamp": stamp(i), "type": "response_item",
		"payload": m{"type": "message", "role": role, "id": fmt.Sprintf("item-%d", i), "content": []m{{"type": kind, "text": text}}}})
}

func codexHead(version string) string {
	return jsonLine(m{"timestamp": stamp(0), "type": "session_meta", "payload": m{"id": testID, "cli_version": version}})
}

func turnsOf(p Page) []string {
	out := make([]string, len(p.Turns))
	for i, t := range p.Turns {
		out[i] = t.Text
	}
	return out
}

func repeat(s string, n int) string { return strings.Repeat(s, n) }
