package rules

import (
	"bytes"
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"

	"github.com/aceteam-ai/citadel-cli/internal/stream/event"
	"github.com/aceteam-ai/citadel-cli/internal/stream/ops"
)

// SnapshotFormat versions EngineSnapshot. A different value is never decoded.
const SnapshotFormat = "stream.engine-state.v1"

// MaxSnapshotBytes bounds a stored engine checkpoint before it is decoded.
const MaxSnapshotBytes = 256 << 20

// EngineSnapshot is the complete keyed state of an ingest-time engine, bound
// to the pack digest it was built from. Raw lines are never part of it: window
// values are hashed, and clock entries keep only group-by fields.
type EngineSnapshot struct {
	Format     string                  `json:"format"`
	PackDigest string                  `json:"pack_digest"`
	LastAt     int64                   `json:"last_at,string"`
	Watermark  int64                   `json:"watermark,string"`
	Last       event.Envelope          `json:"last"`
	Stats      EngineStats             `json:"stats"`
	Rules      map[string]RuleSnapshot `json:"rules"`
}

// RuleSnapshot holds the operators one compiled rule owns.
type RuleSnapshot struct {
	Window   *ops.StateSnapshot `json:"window,omitempty"`
	Sequence *ops.StateSnapshot `json:"sequence,omitempty"`
	Dedup    *ops.StateSnapshot `json:"dedup,omitempty"`
	Rate     *ops.StateSnapshot `json:"rate,omitempty"`
	Absence  *ops.StateSnapshot `json:"absence,omitempty"`
	Clocks   []ClockSnapshot    `json:"clocks,omitempty"`
}

// ClockSnapshot is one absence timer's retained metadata, in LRU order.
type ClockSnapshot struct {
	Key         string                `json:"key"`
	Envelope    event.Envelope        `json:"envelope"`
	Fields      map[string]TypedValue `json:"fields"`
	At          int64                 `json:"at,string"`
	Fired       bool                  `json:"fired,omitempty"`
	Approximate bool                  `json:"approximate,omitempty"`
}

// TypedValue keeps a field's Go type across JSON, so a restored group key and
// condition see exactly the value the live engine saw.
type TypedValue struct {
	Type  string `json:"t"`
	Value string `json:"v"`
}

// Failed reports a permanent engine failure. Once set, every call refuses.
func (e *Engine) Failed() error { return e.failure }

// Snapshot serializes the engine. Only ingest-time engines are checkpointed:
// an event-time engine keeps raw pending events, which must not be persisted.
func (e *Engine) Snapshot() ([]byte, error) {
	if e.failure != nil {
		return nil, e.failure
	}
	if e.options.TimeMode != "ingest" || len(e.pending) != 0 {
		return nil, errors.New("only ingest-time engine state can be checkpointed")
	}
	stats := e.Stats()
	stats.State = nil
	last := e.lastEvent.Envelope
	out := EngineSnapshot{Format: SnapshotFormat, PackDigest: e.pack.Digest, LastAt: e.lastAt, Watermark: e.watermark, Last: last, Stats: stats, Rules: map[string]RuleSnapshot{}}
	for _, r := range e.pack.rules {
		s := e.states[r.ID]
		var rs RuleSnapshot
		if s.window != nil {
			v := s.window.Snapshot()
			rs.Window = &v
		}
		if s.sequence != nil {
			v := s.sequence.Snapshot()
			rs.Sequence = &v
		}
		if s.dedup != nil {
			v := s.dedup.Snapshot()
			rs.Dedup = &v
		}
		if s.rate != nil {
			v := s.rate.Snapshot()
			rs.Rate = &v
		}
		if s.absence != nil {
			v := s.absence.Snapshot()
			rs.Absence = &v
			for el := s.clocks.lru.Front(); el != nil; el = el.Next() {
				c := el.Value.(clockEntry)
				fields := make(map[string]TypedValue, len(c.event.Fields))
				for k, v := range c.event.Fields {
					tv, err := encodeTyped(v)
					if err != nil {
						return nil, err
					}
					fields[k] = tv
				}
				rs.Clocks = append(rs.Clocks, ClockSnapshot{Key: c.key, Envelope: c.event.Envelope, Fields: fields, At: c.at, Fired: c.fired, Approximate: c.approximate})
			}
		}
		out.Rules[r.ID] = rs
	}
	return json.Marshal(out)
}

// RestoreEngine builds a fresh engine for pack and loads a snapshot into it.
// A snapshot for another pack digest, format or rule shape is refused whole;
// the caller then starts with empty windows and records the reset.
func RestoreEngine(pack *Pack, options Options, data []byte) (*Engine, error) {
	e, err := NewEngine(pack, options)
	if err != nil {
		return nil, err
	}
	if e.options.TimeMode != "ingest" {
		return nil, errors.New("only ingest-time engine state can be restored")
	}
	if len(data) == 0 || len(data) > MaxSnapshotBytes {
		return nil, errors.New("engine snapshot size is invalid")
	}
	var snap EngineSnapshot
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&snap); err != nil {
		return nil, fmt.Errorf("engine snapshot: %w", err)
	}
	if snap.Format != SnapshotFormat {
		return nil, errors.New("engine snapshot format is not supported")
	}
	if snap.PackDigest != pack.Digest {
		return nil, errors.New("engine snapshot belongs to another pack")
	}
	if snap.LastAt < 0 || snap.Watermark < 0 || snap.Watermark > snap.LastAt || len(snap.Rules) != len(pack.rules) {
		return nil, errors.New("engine snapshot is inconsistent")
	}
	for _, r := range pack.rules {
		rs, ok := snap.Rules[r.ID]
		if !ok {
			return nil, errors.New("engine snapshot is missing a rule")
		}
		s := e.states[r.ID]
		if err := restoreOp(s.window != nil, rs.Window, func(v ops.StateSnapshot) error { return s.window.Restore(v) }); err != nil {
			return nil, err
		}
		if err := restoreOp(s.sequence != nil, rs.Sequence, func(v ops.StateSnapshot) error { return s.sequence.Restore(v) }); err != nil {
			return nil, err
		}
		if err := restoreOp(s.dedup != nil, rs.Dedup, func(v ops.StateSnapshot) error { return s.dedup.Restore(v) }); err != nil {
			return nil, err
		}
		if err := restoreOp(s.rate != nil, rs.Rate, func(v ops.StateSnapshot) error { return s.rate.Restore(v) }); err != nil {
			return nil, err
		}
		if err := restoreOp(s.absence != nil, rs.Absence, func(v ops.StateSnapshot) error { return s.absence.Restore(v) }); err != nil {
			return nil, err
		}
		if s.clocks == nil {
			if len(rs.Clocks) != 0 {
				return nil, errors.New("engine snapshot has clocks for a rule without absence")
			}
			continue
		}
		if len(rs.Clocks) > s.clocks.limit {
			return nil, errors.New("engine snapshot exceeds the clock limit")
		}
		s.clocks.lru.Init()
		s.clocks.entries = make(map[string]*list.Element, len(rs.Clocks))
		for _, c := range rs.Clocks {
			if s.clocks.entries[c.Key] != nil || c.At < 0 || c.At > snap.LastAt || len(c.Fields) > len(s.clocks.fields) {
				return nil, errors.New("engine snapshot has an invalid clock")
			}
			fields := make(map[string]any, len(c.Fields))
			for k, tv := range c.Fields {
				if !containsString(s.clocks.fields, k) {
					return nil, errors.New("engine snapshot clock carries an unexpected field")
				}
				v, err := decodeTyped(tv)
				if err != nil {
					return nil, err
				}
				fields[k] = v
			}
			entry := clockEntry{key: c.Key, event: event.Event{Envelope: c.Envelope, Fields: fields}, at: c.At, fired: c.Fired, approximate: c.Approximate}
			s.clocks.entries[c.Key] = s.clocks.lru.PushBack(entry)
		}
	}
	matches := map[string]uint64{}
	for id, n := range snap.Stats.Matches {
		if _, ok := snap.Rules[id]; !ok {
			return nil, errors.New("engine snapshot counts an unknown rule")
		}
		matches[id] = n
	}
	e.stats = snap.Stats
	e.stats.Matches = matches
	e.stats.State = map[string]ops.Stats{}
	e.lastAt = snap.LastAt
	e.watermark = snap.Watermark
	e.lastEvent = event.Event{Envelope: snap.Last}
	return e, nil
}

func restoreOp(present bool, snap *ops.StateSnapshot, restore func(ops.StateSnapshot) error) error {
	if present != (snap != nil) {
		return errors.New("engine snapshot does not match the compiled rule")
	}
	if snap == nil {
		return nil
	}
	return restore(*snap)
}

func containsString(values []string, want string) bool {
	i := sort.SearchStrings(values, want)
	return i < len(values) && values[i] == want
}

func encodeTyped(value any) (TypedValue, error) {
	switch v := value.(type) {
	case string:
		return TypedValue{"string", v}, nil
	case bool:
		return TypedValue{"bool", strconv.FormatBool(v)}, nil
	// Every numeric kind detectionNumber accepts. Narrow kinds widen; group
	// keys and conditions compare numbers by exact rational value.
	case int:
		return TypedValue{"int64", strconv.FormatInt(int64(v), 10)}, nil
	case int8:
		return TypedValue{"int64", strconv.FormatInt(int64(v), 10)}, nil
	case int16:
		return TypedValue{"int64", strconv.FormatInt(int64(v), 10)}, nil
	case int32:
		return TypedValue{"int64", strconv.FormatInt(int64(v), 10)}, nil
	case int64:
		return TypedValue{"int64", strconv.FormatInt(v, 10)}, nil
	case uint:
		return TypedValue{"uint64", strconv.FormatUint(uint64(v), 10)}, nil
	case uint8:
		return TypedValue{"uint64", strconv.FormatUint(uint64(v), 10)}, nil
	case uint16:
		return TypedValue{"uint64", strconv.FormatUint(uint64(v), 10)}, nil
	case uint32:
		return TypedValue{"uint64", strconv.FormatUint(uint64(v), 10)}, nil
	case uint64:
		return TypedValue{"uint64", strconv.FormatUint(v, 10)}, nil
	case float32:
		return encodeTyped(float64(v))
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return TypedValue{}, errors.New("engine snapshot cannot hold a non-finite number")
		}
		return TypedValue{"float64", strconv.FormatUint(math.Float64bits(v), 10)}, nil
	case json.Number:
		return TypedValue{"number", v.String()}, nil
	}
	return TypedValue{}, errors.New("engine snapshot cannot hold this field type")
}

func decodeTyped(tv TypedValue) (any, error) {
	bad := errors.New("engine snapshot has an invalid field value")
	switch tv.Type {
	case "string":
		return tv.Value, nil
	case "bool":
		b, err := strconv.ParseBool(tv.Value)
		if err != nil || strconv.FormatBool(b) != tv.Value {
			return nil, bad
		}
		return b, nil
	case "int64":
		n, err := strconv.ParseInt(tv.Value, 10, 64)
		if err != nil || strconv.FormatInt(n, 10) != tv.Value {
			return nil, bad
		}
		return n, nil
	case "uint64":
		n, err := strconv.ParseUint(tv.Value, 10, 64)
		if err != nil || strconv.FormatUint(n, 10) != tv.Value {
			return nil, bad
		}
		return n, nil
	case "float64":
		bits, err := strconv.ParseUint(tv.Value, 10, 64)
		f := math.Float64frombits(bits)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, bad
		}
		return f, nil
	case "number":
		var n json.Number
		if err := json.Unmarshal([]byte(tv.Value), &n); err != nil || n.String() != tv.Value {
			return nil, bad
		}
		return n, nil
	}
	return nil, bad
}
