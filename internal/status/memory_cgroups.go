package status

import (
	"encoding/json"
	"sort"
	"sync"
	"time"
)

const (
	memoryCgroupTopLimit   = 12
	memoryCgroupEventLimit = 16
	memoryCgroupBlockLimit = 4096
)

// MemoryCgroups is optional read-only telemetry from the local cgroup v2 tree.
// An absent block means the source is unavailable, not that pressure is zero.
type MemoryCgroups struct {
	Top    []MemoryCgroupRow   `json:"top,omitempty"`
	Events []MemoryCgroupEvent `json:"events,omitempty"`
}

type MemoryCgroupRow struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	CurrentMB    uint64   `json:"current_mb"`
	AnonMB       *uint64  `json:"anon_mb,omitempty"`
	FileMB       *uint64  `json:"file_mb,omitempty"`
	SwapMB       *uint64  `json:"swap_mb,omitempty"`
	MaxMB        *uint64  `json:"max_mb,omitempty"`
	PSISomeAvg10 *float64 `json:"psi_some_avg10,omitempty"`
	AtCap        bool     `json:"at_cap,omitempty"`
}

type MemoryCgroupEvent struct {
	Seq   uint64    `json:"seq"`
	At    time.Time `json:"at"`
	Kind  string    `json:"kind"`
	Name  string    `json:"name"`
	Cause string    `json:"cause"`
	Value uint64    `json:"value,omitempty"`
}

type memoryCgroupSample struct {
	row           MemoryCgroupRow
	currentBytes  uint64
	maxBytes      uint64
	maxEvents     uint64
	oomKills      uint64
	eventsKnown   bool
	pressureKnown bool
}

type memoryJournalKill struct {
	id, name, cause string
}

type memoryCgroupObservation struct {
	rows           []memoryCgroupSample
	rootPressure   float64
	rootPressureOK bool
	journal        []memoryJournalKill
}

type memoryCgroupPrevious struct {
	maxEvents   uint64
	oomKills    uint64
	atCap       bool
	eventsKnown bool
}

type memoryCgroupSampler struct {
	mu           sync.Mutex
	probe        func() (*memoryCgroupObservation, error)
	now          func() time.Time
	previous     map[string]memoryCgroupPrevious
	journalSeen  map[string]bool
	journalOrder []string
	hostPressure bool
	seq          uint64
	events       []MemoryCgroupEvent
}

func newMemoryCgroupSampler(probe func() (*memoryCgroupObservation, error)) *memoryCgroupSampler {
	return &memoryCgroupSampler{probe: probe, now: time.Now, previous: make(map[string]memoryCgroupPrevious), journalSeen: make(map[string]bool)}
}

func (s *memoryCgroupSampler) appendEvent(kind, name, cause string, value uint64) {
	s.seq++
	s.events = append(s.events, MemoryCgroupEvent{
		Seq: s.seq, At: s.now().UTC(), Kind: kind, Name: name, Cause: cause, Value: value,
	})
	if len(s.events) > memoryCgroupEventLimit {
		s.events = append([]MemoryCgroupEvent(nil), s.events[len(s.events)-memoryCgroupEventLimit:]...)
	}
}

// collect uses a fresh bounded observation on each heartbeat. A failed read
// never reuses an old healthy snapshot or advances the event baseline.
func (s *memoryCgroupSampler) collect(availableGB float64) *MemoryCgroups {
	if s == nil || s.probe == nil {
		return nil
	}
	observation, err := s.probe()
	if err != nil || observation == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	next := make(map[string]memoryCgroupPrevious, len(observation.rows))
	for _, sample := range observation.rows {
		name := sample.row.Name
		if name == "" || len(name) > 64 {
			continue
		}
		prior, known := s.previous[name]
		if known && prior.eventsKnown && sample.eventsKnown && sample.oomKills > prior.oomKills {
			s.appendEvent("kernel_oom_kill", name, "memory.events oom_kill increased", sample.oomKills-prior.oomKills)
		}
		atCap := sample.row.Kind == "lane" && sample.maxBytes > 0 &&
			sample.currentBytes >= sample.maxBytes-sample.maxBytes/20 && availableGB >= 4 &&
			(sample.pressureKnown && sample.row.PSISomeAvg10 != nil && *sample.row.PSISomeAvg10 >= 5 ||
				known && prior.eventsKnown && sample.eventsKnown && sample.maxEvents > prior.maxEvents)
		if atCap && !prior.atCap {
			s.appendEvent("lane_at_cap", name, "scope memory limit with host headroom", sample.maxEvents)
		}
		sample.row.AtCap = atCap
		if sample.eventsKnown {
			next[name] = memoryCgroupPrevious{sample.maxEvents, sample.oomKills, atCap, true}
		} else {
			next[name] = memoryCgroupPrevious{prior.maxEvents, prior.oomKills, atCap, prior.eventsKnown}
		}
	}
	s.previous = next
	pressure := observation.rootPressureOK && observation.rootPressure >= 20 && availableGB > 0 && availableGB < 4
	if pressure && !s.hostPressure {
		s.appendEvent("host_pressure", "user.slice", "user memory PSI with low host headroom", 0)
	}
	s.hostPressure = pressure
	for _, kill := range observation.journal {
		if kill.id == "" || kill.name == "" || len(kill.name) > 64 || s.journalSeen[kill.id] {
			continue
		}
		s.journalSeen[kill.id] = true
		s.journalOrder = append(s.journalOrder, kill.id)
		s.appendEvent("oomd_kill", kill.name, kill.cause, 0)
		if len(s.journalOrder) > 128 {
			delete(s.journalSeen, s.journalOrder[0])
			s.journalOrder = s.journalOrder[1:]
		}
	}
	rows := make([]MemoryCgroupRow, 0, len(next))
	sort.Slice(observation.rows, func(i, j int) bool {
		if observation.rows[i].currentBytes != observation.rows[j].currentBytes {
			return observation.rows[i].currentBytes > observation.rows[j].currentBytes
		}
		return observation.rows[i].row.Name < observation.rows[j].row.Name
	})
	for _, sample := range observation.rows {
		if len(rows) == memoryCgroupTopLimit {
			break
		}
		if state, ok := next[sample.row.Name]; ok {
			sample.row.AtCap = state.atCap
			rows = append(rows, sample.row)
		}
	}
	result := &MemoryCgroups{Top: rows, Events: append([]MemoryCgroupEvent(nil), s.events...)}
	if len(result.Top) == 0 && len(result.Events) == 0 {
		return nil
	}
	for {
		encoded, err := json.Marshal(result)
		if err == nil && len(encoded) <= memoryCgroupBlockLimit {
			return result
		}
		if len(result.Events) > 0 {
			result.Events = result.Events[1:]
		} else if len(result.Top) > 0 {
			result.Top = result.Top[:len(result.Top)-1]
		} else {
			return nil
		}
	}
}
