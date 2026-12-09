package status

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	memoryCgroupStateLimit         = 256 << 10
	memoryCgroupStateRowsLimit     = 256
	memoryCgroupStateWriteInterval = 30 * time.Second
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
	previous := make(map[string]memoryCgroupPrevious, len(disk.Previous))
	for key, prior := range disk.Previous {
		if len(key) == 0 || len(key) > 512 {
			return
		}
		previous[key] = memoryCgroupPrevious{
			identity: prior.Identity, maxEvents: prior.MaxEvents, oomKills: prior.OOMKills,
			anonBytes: prior.AnonBytes, anonKnown: prior.AnonKnown,
			atCap: prior.AtCap, eventsKnown: prior.EventsKnown,
		}
	}
	seen := make(map[string]bool, len(disk.JournalOrder))
	for _, id := range disk.JournalOrder {
		if id == "" || len(id) > 256 || seen[id] {
			return
		}
		seen[id] = true
	}
	for _, event := range disk.Events {
		if event.Seq == 0 || event.Seq > disk.Seq || event.Kind == "" || len(event.Kind) > 32 ||
			event.Name == "" || len(event.Name) > 64 || len(event.Cause) > 128 {
			return
		}
	}
	s.previous = previous
	s.journalSeen = seen
	s.journalOrder = append([]string(nil), disk.JournalOrder...)
	s.seq = disk.Seq
	s.events = append([]MemoryCgroupEvent(nil), disk.Events...)
	s.lastPersisted = append([]byte(nil), raw...)
	s.lastPersistSeq = disk.Seq
	s.lastPersistAt = s.now()
}

// memoryCgroupStatePermissionFailure reports whether err means the state
// directory is not writable for this process, e.g. it was created by root
// and the worker now runs unprivileged. Other filesystem errors (ENOTDIR,
// ENOSPC, ...) must not trigger the re-own guidance.
func memoryCgroupStatePermissionFailure(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// markStateWriteFailure records a failed watermark write. Only permission
// failures mark the directory unwritable so telemetry can report a reason
// instead of silently dropping the block; the fix is to re-own the directory
// to the worker user.
func (s *memoryCgroupSampler) markStateWriteFailure(err error) bool {
	s.lastWriteOK = false
	if memoryCgroupStatePermissionFailure(err) {
		s.stateUnwritable = true
	}
	return false
}

// persistState writes the watermark snapshot to disk, at most once per
// memoryCgroupStateWriteInterval unless force is set. force is used to
// persist a watermark before reporting a new kernel OOM kill, so a restart
// inside the write window cannot repeat the delta. Only permission failures
// mark the state directory unwritable; other failures just fail the write.
func (s *memoryCgroupSampler) persistState(force bool) bool {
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
	if bytes.Equal(raw, s.lastPersisted) {
		// The disk already holds the desired content; only clear a stale
		// unwritable flag when a write has succeeded since the last failure.
		if s.lastWriteOK {
			s.stateUnwritable = false
		}
		return true
	}
	now := s.now()
	if !force && s.seq == s.lastPersistSeq && !s.lastPersistAt.IsZero() &&
		!now.Before(s.lastPersistAt) && now.Sub(s.lastPersistAt) < memoryCgroupStateWriteInterval {
		return true
	}
	dir := filepath.Dir(s.statePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return s.markStateWriteFailure(err)
	}
	f, err := os.CreateTemp(dir, ".memory-cgroups-state-")
	if err != nil {
		return s.markStateWriteFailure(err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return s.markStateWriteFailure(err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return s.markStateWriteFailure(err)
	}
	if err := f.Close(); err != nil {
		return s.markStateWriteFailure(err)
	}
	if err := os.Rename(f.Name(), s.statePath); err != nil {
		return s.markStateWriteFailure(err)
	}
	s.stateUnwritable = false
	s.lastWriteOK = true
	s.lastPersisted = raw
	s.lastPersistSeq = s.seq
	s.lastPersistAt = now
	return true
}
