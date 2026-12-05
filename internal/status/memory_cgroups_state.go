package status

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
)

const (
	memoryCgroupStateLimit     = 256 << 10
	memoryCgroupStateRowsLimit = 256
)

type memoryCgroupDiskPrevious struct {
	Identity    uint64 `json:"identity"`
	MaxEvents   uint64 `json:"max_events"`
	OOMKills    uint64 `json:"oom_kills"`
	AnonBytes   uint64 `json:"anon_bytes"`
	AnonKnown   bool   `json:"anon_known"`
	AtCap       bool   `json:"at_cap"`
	EventsKnown bool   `json:"events_known"`
}

type memoryCgroupDiskState struct {
	Previous     map[string]memoryCgroupDiskPrevious `json:"previous"`
	JournalOrder []string                            `json:"journal_order"`
	Seq          uint64                              `json:"seq"`
	Events       []MemoryCgroupEvent                 `json:"events"`
}

func (s *memoryCgroupSampler) setStateDir(dir string) {
	if s == nil || dir == "" {
		return
	}
	s.statePath = filepath.Join(dir, "memory-cgroups-state.json")
	info, err := os.Lstat(s.statePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > memoryCgroupStateLimit {
		return
	}
	f, err := os.Open(s.statePath)
	if err != nil {
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, memoryCgroupStateLimit+1))
	if err != nil || len(raw) > memoryCgroupStateLimit {
		return
	}
	var disk memoryCgroupDiskState
	if json.Unmarshal(raw, &disk) != nil || len(disk.Previous) > memoryCgroupStateRowsLimit ||
		len(disk.JournalOrder) > 128 || len(disk.Events) > memoryCgroupEventLimit {
		return
	}
	for key, prior := range disk.Previous {
		if len(key) == 0 || len(key) > 512 {
			return
		}
		s.previous[key] = memoryCgroupPrevious{
			identity: prior.Identity, maxEvents: prior.MaxEvents, oomKills: prior.OOMKills,
			anonBytes: prior.AnonBytes, anonKnown: prior.AnonKnown,
			atCap: prior.AtCap, eventsKnown: prior.EventsKnown,
		}
	}
	for _, id := range disk.JournalOrder {
		if id == "" || len(id) > 256 {
			return
		}
		s.journalSeen[id] = true
	}
	s.journalOrder = disk.JournalOrder
	s.seq = disk.Seq
	s.events = disk.Events
}

func (s *memoryCgroupSampler) persistState() bool {
	if s.statePath == "" {
		return true
	}
	disk := memoryCgroupDiskState{
		Previous:     make(map[string]memoryCgroupDiskPrevious, len(s.previous)),
		JournalOrder: s.journalOrder, Seq: s.seq, Events: s.events,
	}
	for key, prior := range s.previous {
		disk.Previous[key] = memoryCgroupDiskPrevious{
			Identity: prior.identity, MaxEvents: prior.maxEvents, OOMKills: prior.oomKills,
			AnonBytes: prior.anonBytes, AnonKnown: prior.anonKnown,
			AtCap: prior.atCap, EventsKnown: prior.eventsKnown,
		}
	}
	raw, err := json.Marshal(disk)
	if err != nil || len(raw) > memoryCgroupStateLimit {
		return false
	}
	dir := filepath.Dir(s.statePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".memory-cgroups-state-")
	if err != nil {
		return false
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return false
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return false
	}
	if err := f.Close(); err != nil {
		return false
	}
	return os.Rename(f.Name(), s.statePath) == nil
}
