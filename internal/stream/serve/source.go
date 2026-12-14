package serve

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Loss classes. A lossless source stops reading when its queue is full, so
// the file or the TCP sender is the buffer. A lossy source drops the newest
// item and counts it.
const (
	LossLossless = "lossless"
	LossLossy    = "lossy"
)

// Drop and gap reasons are fixed strings shown in status.
const (
	DropParseError    = "parse_error"
	DropOversize      = "oversize"
	DropEvaluateError = "evaluate_error"
	DropUDPOverflow   = "udp_overflow"
	DropSourceRefused = "source_refused"
	DropConnRefused   = "connection_refused"
	DropFramingError  = "framing_error"

	GapStartedAtEOF        = "started_at_eof"
	GapRotatedWhileStopped = "rotated_while_stopped"
	GapTruncated           = "truncated"
	GapRotated             = "rotated"
	GapUDPSinceCheckpoint  = "udp_unreplayable_restart"
)

// item is one raw record handed from a source to its stream's evaluator.
// pos is where the source resumes once this item has been evaluated.
type item struct {
	source   int
	line     string
	oversize bool
	pos      Position
	ref      string
	at       time.Time // when the source read it
	// positionOnly carries a file source's starting position and no line,
	// so where a fresh tail began is durable before any line arrives.
	positionOnly bool
}

// sourceStats is shared by a source goroutine and the status reader.
type sourceStats struct {
	mu       sync.Mutex
	read     uint64
	drops    map[string]uint64
	gaps     map[string]uint64
	lagBytes int64
	err      string
}

func newSourceStats() *sourceStats {
	return &sourceStats{drops: map[string]uint64{}, gaps: map[string]uint64{}}
}

func (s *sourceStats) drop(reason string) {
	s.mu.Lock()
	s.drops[reason]++
	s.mu.Unlock()
}

func (s *sourceStats) gap(reason string) {
	s.mu.Lock()
	s.gaps[reason]++
	s.mu.Unlock()
}

func (s *sourceStats) readOne() {
	s.mu.Lock()
	s.read++
	s.mu.Unlock()
}

func (s *sourceStats) setLag(n int64) {
	s.mu.Lock()
	s.lagBytes = n
	s.mu.Unlock()
}

func (s *sourceStats) setErr(text string) {
	s.mu.Lock()
	s.err = text
	s.mu.Unlock()
}

// SourceStatus is the status view of one source.
type SourceStatus struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	LossClass  string            `json:"loss_class"`
	Read       uint64            `json:"read"`
	Evaluated  uint64            `json:"evaluated"`
	QueueLen   int               `json:"queue_len"`
	QueueCap   int               `json:"queue_cap"`
	LagBytes   int64             `json:"lag_bytes"`
	Drops      map[string]uint64 `json:"drops"`
	Gaps       map[string]uint64 `json:"gaps"`
	Error      string            `json:"error,omitempty"`
	Resume     *Position         `json:"resume,omitempty"`
	Listening  string            `json:"listening,omitempty"`
	Connection int               `json:"connections,omitempty"`
}

func (s *sourceStats) view() (uint64, map[string]uint64, map[string]uint64, int64, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read, copyCounts(s.drops), copyCounts(s.gaps), s.lagBytes, s.err
}

func copyCounts(m map[string]uint64) map[string]uint64 {
	out := make(map[string]uint64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func sortedKeys(m map[string]uint64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// send blocks until the evaluator accepts it: backpressure for lossless sources.
func send(ctx context.Context, out chan<- item, it item) error {
	select {
	case out <- it:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
