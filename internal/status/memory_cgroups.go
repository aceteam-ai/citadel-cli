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
	// memoryCgroupStateUnwritableReason is reported in the block when the
	// watermark state directory cannot be written, for example when it was
	// created by root and the worker now runs unprivileged. The fix is to
	// re-own the directory to the worker user.
	memoryCgroupStateUnwritableReason = "memory telemetry state directory is not writable; re-own the directory to the worker user to restore persistence"
)

// MemoryCgroups is optional read-only telemetry from the local cgroup v2 tree.
// An absent block means the source is unavailable, not that pressure is zero.
// Reason, when set, explains a degraded state (e.g. an unwritable watermark
// directory) that would otherwise silently drop persisted telemetry.
type MemoryCgroups struct {
	Top    []MemoryCgroupRow   `json:"top,omitempty"`
	Events []MemoryCgroupEvent `json:"events,omitempty"`
	Reason string              `json:"reason,omitempty"`
}

type memoryCgroupKillDelta struct {
	name  string
	kills uint64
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
	key           string
	identity      uint64
	currentBytes  uint64
	anonBytes     uint64
	anonKnown     bool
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
	identity    uint64
	maxEvents   uint64
	oomKills    uint64
	anonBytes   uint64
	anonKnown   bool
	atCap       bool
	eventsKnown bool
}

type memoryPressureContributor struct {
	name   string
	growth uint64
}

type memoryCgroupSampler struct {
	mu              sync.Mutex
	probe           func() (*memoryCgroupObservation, error)
	now             func() time.Time
	previous        map[string]memoryCgroupPrevious
	journalSeen     map[string]bool
	journalOrder    []string
	hostPressure    bool
	pressureSince   time.Time
	pressureGrowth  map[string]memoryPressureContributor
	seq             uint64
	events          []MemoryCgroupEvent
	statePath       string
	lastPersisted   []byte
	lastPersistSeq  uint64
	lastPersistAt   time.Time
	stateUnwritable bool
	// lastWriteOK is true only after a write succeeded and no failure has
	// happened since, so a no-op persist may clear a stale unwritable flag.
	lastWriteOK bool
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

func memorySampleKey(sample memoryCgroupSample) string {
	if sample.key != "" {
		return sample.key
	}
	return sample.row.Name
}

// collect uses a fresh bounded observation on each heartbeat. A failed read
// never reuses an old healthy snapshot or advances the event baseline.
func (s *memoryCgroupSampler) collect(availableGB float64) *MemoryCgroups {
	if s == nil || s.probe == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	observation, err := s.probe()
	if err != nil || observation == nil {
		s.hostPressure = false
		s.pressureSince = time.Time{}
		s.pressureGrowth = nil
		return nil
	}

	pressure := observation.rootPressureOK && observation.rootPressure >= 20 && availableGB > 0 && availableGB < 4
	if pressure && s.pressureSince.IsZero() {
		s.pressureSince = s.now()
		s.pressureGrowth = make(map[string]memoryPressureContributor)
	}
	next := make(map[string]memoryCgroupPrevious, len(observation.rows))
	pending := make(map[string]memoryCgroupKillDelta)
	heldBaseline := make(map[string]uint64)
	for _, sample := range observation.rows {
		name := sample.row.Name
		if name == "" || len(name) > 64 {
			continue
		}
		key := memorySampleKey(sample)
		prior, known := s.previous[key]
		if pressure && known && prior.identity == sample.identity && prior.anonKnown && sample.anonKnown && sample.anonBytes > prior.anonBytes {
			contributor := s.pressureGrowth[key]
			contributor.name = name
			contributor.growth += sample.anonBytes - prior.anonBytes
			s.pressureGrowth[key] = contributor
		}
		counterReset := known && (sample.identity != prior.identity || sample.oomKills < prior.oomKills || sample.maxEvents < prior.maxEvents)
		if known && prior.eventsKnown && sample.eventsKnown {
			var kills uint64
			if counterReset {
				kills = sample.oomKills
			} else if sample.oomKills > prior.oomKills {
				kills = sample.oomKills - prior.oomKills
			}
			if kills > 0 {
				pending[key] = memoryCgroupKillDelta{name: name, kills: kills}
				heldBaseline[key] = prior.oomKills
			}
		}
		maxAdvanced := known && prior.eventsKnown && sample.eventsKnown &&
			(counterReset && sample.maxEvents > 0 || !counterReset && sample.maxEvents > prior.maxEvents)
		atCap := sample.row.Kind == "lane" && sample.maxBytes > 0 &&
			sample.currentBytes >= sample.maxBytes-sample.maxBytes/20 && availableGB >= 4 &&
			(sample.pressureKnown && sample.row.PSISomeAvg10 != nil && *sample.row.PSISomeAvg10 >= 5 ||
				maxAdvanced)
		if atCap && (!prior.atCap || counterReset) {
			s.appendEvent("lane_at_cap", name, "scope memory limit with host headroom", sample.maxEvents)
		}
		sample.row.AtCap = atCap
		state := memoryCgroupPrevious{
			identity:  sample.identity,
			anonBytes: sample.anonBytes, anonKnown: sample.anonKnown, atCap: atCap,
			maxEvents: prior.maxEvents, oomKills: prior.oomKills, eventsKnown: prior.eventsKnown,
		}
		if sample.eventsKnown {
			state.maxEvents, state.oomKills, state.eventsKnown = sample.maxEvents, sample.oomKills, true
		}
		next[key] = state
	}
	s.previous = next
	// Report a kernel OOM delta only after its watermark is persisted, so a
	// restart inside the write window cannot repeat one delta. When the
	// persist fails, keep the old oom_kill baseline so the delta is
	// recomputed and retried on the next heartbeat instead of being lost.
	if len(pending) > 0 {
		if !s.persistState(true) {
			for key, baseline := range heldBaseline {
				if state, ok := s.previous[key]; ok {
					state.oomKills = baseline
					s.previous[key] = state
				}
			}
		} else {
			for _, kill := range pending {
				s.appendEvent("kernel_oom_kill", kill.name, "memory.events oom_kill increased", kill.kills)
			}
		}
	}
	if pressure && !s.hostPressure && s.now().Sub(s.pressureSince) >= time.Minute {
		name := "user.slice"
		var largest uint64
		for _, contributor := range s.pressureGrowth {
			if contributor.growth > largest {
				name, largest = contributor.name, contributor.growth
			}
		}
		s.appendEvent("host_pressure", name, "user memory PSI with low host headroom", largest)
		s.hostPressure = true
	}
	if !pressure {
		s.hostPressure = false
		s.pressureSince = time.Time{}
		s.pressureGrowth = nil
	}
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
	if !s.persistState(false) && !s.stateUnwritable {
		return nil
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
		if state, ok := next[memorySampleKey(sample)]; ok {
			sample.row.AtCap = state.atCap
			rows = append(rows, sample.row)
		}
	}
	result := &MemoryCgroups{Top: rows, Events: append([]MemoryCgroupEvent(nil), s.events...)}
	if s.stateUnwritable {
		result.Reason = memoryCgroupStateUnwritableReason
	}
	if len(result.Top) == 0 && len(result.Events) == 0 && result.Reason == "" {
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
