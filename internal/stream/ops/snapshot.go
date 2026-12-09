package ops

import (
	"container/list"
	"crypto/sha256"
	"errors"
	"math"
)

// StateSnapshot is the serializable form of one operator's keyed state. It
// carries no span or limit: those come from the compiled rule, and Restore
// is only ever called on a fresh operator built from that same rule. Entries
// are in LRU order (least recently seen first), which is also chronological
// by Last, so expiry and eviction behave exactly as before the snapshot.
type StateSnapshot struct {
	Now     int64           `json:"now,string"`
	Order   uint64          `json:"order,omitempty,string"`
	Stats   Stats           `json:"stats"`
	Entries []EntrySnapshot `json:"entries"`
}

// EntrySnapshot holds one key. Only the fields of the owning operator are set.
type EntrySnapshot struct {
	Key  string `json:"key"`
	Last int64  `json:"last,string"`

	Admitted int64 `json:"admitted,omitempty,string"` // dedup

	Tokens   uint64 `json:"tokens,omitempty,string"`   // rate
	Refilled int64  `json:"refilled,omitempty,string"` // rate

	Seen    int64 `json:"seen,omitempty,string"` // absence
	Emitted bool  `json:"emitted,omitempty"`     // absence

	Starts      []int64  `json:"starts,omitempty"`      // sequence
	Orders      []uint64 `json:"orders,omitempty"`      // sequence
	Valid       []bool   `json:"valid,omitempty"`       // sequence
	Approximate []bool   `json:"approximate,omitempty"` // sequence

	Events       []ObservationSnapshot `json:"events,omitempty"`        // window
	Head         int                   `json:"head,omitempty"`          // window
	SketchActive bool                  `json:"sketch_active,omitempty"` // window
	Bucket       int64                 `json:"bucket,omitempty,string"` // window
}

// ObservationSnapshot is one retained window observation. Values are already
// hashed in memory, so a snapshot never contains a raw observed value.
type ObservationSnapshot struct {
	At          int64  `json:"at,string"`
	Hash        []byte `json:"hash"`
	Approximate bool   `json:"approximate,omitempty"`
}

var errSnapshot = errors.New("stream state snapshot is invalid for this operator")

func (c *cache[T]) export(convert func(T) EntrySnapshot) StateSnapshot {
	out := StateSnapshot{Now: c.now, Stats: c.stats, Entries: make([]EntrySnapshot, 0, len(c.entries))}
	out.Stats.ActiveKeys = 0
	for e := c.lru.Front(); e != nil; e = e.Next() {
		v := e.Value.(*keyed[T])
		entry := convert(v.value)
		entry.Key, entry.Last = v.key, v.last
		out.Entries = append(out.Entries, entry)
	}
	return out
}

// restore replaces the cache contents. It refuses anything the live operator
// could never have produced: too many keys, oversized or repeated keys, time
// beyond the recorded clock, or an LRU that is not chronological.
func (c *cache[T]) restore(s StateSnapshot, convert func(EntrySnapshot) (T, error)) error {
	if s.Now < 0 || len(s.Entries) > c.limits.MaxKeys || s.Stats.ActiveKeys != 0 {
		return errSnapshot
	}
	entries := make(map[string]*keyed[T], len(s.Entries))
	ordered := make([]*keyed[T], 0, len(s.Entries))
	previous := int64(math.MinInt64)
	for _, entry := range s.Entries {
		if len(entry.Key) > MaxKeyBytes || entry.Last < 0 || entry.Last > s.Now || entry.Last < previous || entries[entry.Key] != nil {
			return errSnapshot
		}
		previous = entry.Last
		value, err := convert(entry)
		if err != nil {
			return err
		}
		v := &keyed[T]{key: entry.Key, last: entry.Last, value: value}
		entries[entry.Key] = v
		ordered = append(ordered, v)
	}
	c.entries = make(map[string]*list.Element, len(ordered))
	c.lru.Init()
	for _, v := range ordered {
		c.entries[v.key] = c.lru.PushBack(v)
	}
	c.now = s.Now
	c.stats = s.Stats
	return nil
}

func (d *Dedup) Snapshot() StateSnapshot {
	return d.state.export(func(v int64) EntrySnapshot { return EntrySnapshot{Admitted: v} })
}

func (d *Dedup) Restore(s StateSnapshot) error {
	if s.Order != 0 {
		return errSnapshot
	}
	return d.state.restore(s, func(e EntrySnapshot) (int64, error) {
		if e.Admitted < 0 || e.Admitted > e.Last || !onlyDedup(e) {
			return 0, errSnapshot
		}
		return e.Admitted, nil
	})
}

func (r *Rate) Snapshot() StateSnapshot {
	return r.state.export(func(v bucket) EntrySnapshot { return EntrySnapshot{Tokens: v.tokens, Refilled: v.refilled} })
}

func (r *Rate) Restore(s StateSnapshot) error {
	if s.Order != 0 {
		return errSnapshot
	}
	return r.state.restore(s, func(e EntrySnapshot) (bucket, error) {
		if e.Tokens > r.capacity || e.Refilled < 0 || e.Refilled > e.Last || !onlyRate(e) {
			return bucket{}, errSnapshot
		}
		return bucket{tokens: e.Tokens, refilled: e.Refilled}, nil
	})
}

func (a *Absence) Snapshot() StateSnapshot {
	return a.state.export(func(v absent) EntrySnapshot { return EntrySnapshot{Seen: v.seen, Emitted: v.emitted} })
}

func (a *Absence) Restore(s StateSnapshot) error {
	if s.Order != 0 {
		return errSnapshot
	}
	return a.state.restore(s, func(e EntrySnapshot) (absent, error) {
		if e.Seen < 0 || e.Seen > e.Last || !onlyAbsence(e) {
			return absent{}, errSnapshot
		}
		return absent{seen: e.Seen, emitted: e.Emitted}, nil
	})
}

func (s *Sequence) Snapshot() StateSnapshot {
	out := s.state.export(func(v progress) EntrySnapshot {
		return EntrySnapshot{
			Starts:      append([]int64(nil), v.starts...),
			Orders:      append([]uint64(nil), v.orders...),
			Valid:       append([]bool(nil), v.valid...),
			Approximate: append([]bool(nil), v.approximate...),
		}
	})
	out.Order = s.order
	return out
}

func (s *Sequence) Restore(snap StateSnapshot) error {
	n := s.steps - 1
	err := s.state.restore(snap, func(e EntrySnapshot) (progress, error) {
		if len(e.Starts) != n || len(e.Orders) != n || len(e.Valid) != n || len(e.Approximate) != n || !onlySequence(e) {
			return progress{}, errSnapshot
		}
		for i := 0; i < n; i++ {
			if e.Starts[i] < 0 || e.Starts[i] > e.Last || e.Orders[i] > snap.Order {
				return progress{}, errSnapshot
			}
		}
		return progress{starts: e.Starts, orders: e.Orders, valid: e.Valid, approximate: e.Approximate}, nil
	})
	if err != nil {
		return err
	}
	s.order = snap.Order
	return nil
}

func (w *Window) Snapshot() StateSnapshot {
	return w.state.export(func(v windowState) EntrySnapshot {
		events := make([]ObservationSnapshot, len(v.events))
		for i, o := range v.events {
			events[i] = ObservationSnapshot{At: o.at, Hash: append([]byte(nil), o.hash[:]...), Approximate: o.approximate}
		}
		return EntrySnapshot{Events: events, Head: v.head, SketchActive: v.approximate, Bucket: v.bucket}
	})
}

func (w *Window) Restore(s StateSnapshot) error {
	if s.Order != 0 {
		return errSnapshot
	}
	return w.state.restore(s, func(e EntrySnapshot) (windowState, error) {
		if len(e.Events) > w.state.limits.MaxEventsPerKey || e.Head < 0 || (len(e.Events) == 0 && e.Head != 0) || (len(e.Events) > 0 && e.Head >= len(e.Events)) || e.Bucket < 0 || !onlyWindow(e) {
			return windowState{}, errSnapshot
		}
		events := make([]observation, len(e.Events))
		for i, o := range e.Events {
			if len(o.Hash) != sha256.Size || o.At < 0 || o.At > e.Last {
				return windowState{}, errSnapshot
			}
			events[i] = observation{at: o.At, approximate: o.Approximate}
			copy(events[i].hash[:], o.Hash)
		}
		return windowState{events: events, head: e.Head, approximate: e.SketchActive, bucket: e.Bucket}, nil
	})
}

func onlyDedup(e EntrySnapshot) bool {
	return e.Tokens == 0 && e.Refilled == 0 && e.Seen == 0 && !e.Emitted && noSequence(e) && noWindow(e)
}
func onlyRate(e EntrySnapshot) bool {
	return e.Admitted == 0 && e.Seen == 0 && !e.Emitted && noSequence(e) && noWindow(e)
}
func onlyAbsence(e EntrySnapshot) bool {
	return e.Admitted == 0 && e.Tokens == 0 && e.Refilled == 0 && noSequence(e) && noWindow(e)
}
func onlySequence(e EntrySnapshot) bool {
	return e.Admitted == 0 && e.Tokens == 0 && e.Refilled == 0 && e.Seen == 0 && !e.Emitted && noWindow(e)
}
func onlyWindow(e EntrySnapshot) bool {
	return e.Admitted == 0 && e.Tokens == 0 && e.Refilled == 0 && e.Seen == 0 && !e.Emitted && noSequence(e)
}
func noSequence(e EntrySnapshot) bool {
	return e.Starts == nil && e.Orders == nil && e.Valid == nil && e.Approximate == nil
}
func noWindow(e EntrySnapshot) bool {
	return e.Events == nil && e.Head == 0 && !e.SketchActive && e.Bucket == 0
}
