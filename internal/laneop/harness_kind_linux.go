//go:build linux

package laneop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const (
	harnessKindsFileName  = "lane-harness-kinds.json"
	harnessKindsLockName  = "lane-harness-kinds.lock"
	maxHarnessKindRecords = 256
	maxHarnessKindBytes   = 256 << 10
)

// fileID names one file by device and inode. os.FileInfo cannot be persisted.
type fileID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

func statID(path string) (fileID, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return fileID{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)}, true
}

// kindRecord is one positive identification: this process incarnation (pid and
// start time) was the named harness kind, running this executable and, for an
// interpreted entrypoint, this script.
type kindRecord struct {
	PID    string  `json:"pid"`
	Start  string  `json:"start"`
	Kind   string  `json:"kind"`
	Exe    fileID  `json:"exe"`
	Script *fileID `json:"script,omitempty"`
}

func (r kindRecord) sameProcess(pid, start string) bool { return r.PID == pid && r.Start == start }

type kindFile struct {
	Version int          `json:"version"`
	Boot    string       `json:"boot"`
	Records []kindRecord `json:"records"`
}

// kindStore remembers positive identifications. A process is identified from
// the installs the worker pinned, but a harness updates itself while its old
// process keeps running, so the pin can stop matching a live, bound harness.
// The record lets the same incarnation keep its kind while its executable and
// script are unchanged, and the file next to the lane ledger carries it over
// a worker restart. A missing, damaged or unwritable file is only a miss.
type kindStore struct {
	dir  string
	mu   sync.Mutex
	mem  []kindRecord
	boot string
}

func newKindStore(dir string) *kindStore {
	boot, _ := readBoundedFile("/proc/sys/kernel/random/boot_id", 64)
	if !filepath.IsAbs(dir) {
		dir = ""
	}
	return &kindStore{dir: dir, boot: strings.TrimSpace(string(boot))}
}

func (s *kindStore) readFile() []kindRecord {
	if s.dir == "" {
		return nil
	}
	raw, ok := readBoundedFile(filepath.Join(s.dir, harnessKindsFileName), maxHarnessKindBytes)
	var file kindFile
	if !ok || json.Unmarshal(raw, &file) != nil || file.Version != 1 || file.Boot != s.boot {
		return nil
	}
	return file.Records
}

func (s *kindStore) findLocked(pid, start string) (kindRecord, bool) {
	for _, record := range s.mem {
		if record.sameProcess(pid, start) {
			return record, true
		}
	}
	return kindRecord{}, false
}

// get returns the record for this incarnation. A miss re-reads the file, so a
// record written by another worker process or an earlier run is found too.
func (s *kindStore) get(pid, start string, identityAt func(int) (procIdentity, bool)) (kindRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if record, ok := s.findLocked(pid, start); ok {
		return record, true
	}
	s.mem = s.prune(append(s.mem, s.readFile()...), identityAt)
	return s.findLocked(pid, start)
}

// prune keeps one record per live incarnation, newest last and bounded.
func (s *kindStore) prune(records []kindRecord, identityAt func(int) (procIdentity, bool)) []kindRecord {
	kept := make([]kindRecord, 0, len(records))
	seen := map[string]int{}
	for _, record := range records {
		pid, err := strconv.Atoi(record.PID)
		if err != nil || !panePIDExpr.MatchString(record.PID) || !processStartPattern.MatchString(record.Start) || record.Kind == "" {
			continue
		}
		if live, ok := identityAt(pid); !ok || live.start != record.Start {
			continue
		}
		key := record.PID + "/" + record.Start
		if at, dup := seen[key]; dup {
			kept[at] = record
			continue
		}
		seen[key] = len(kept)
		kept = append(kept, record)
	}
	if len(kept) > maxHarnessKindRecords {
		kept = kept[len(kept)-maxHarnessKindRecords:]
	}
	return kept
}

func (s *kindStore) put(record kindRecord, identityAt func(int) (procIdentity, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mem = s.prune(append(s.mem, record), identityAt)
	if s.dir == "" || os.MkdirAll(s.dir, 0o700) != nil {
		return
	}
	unlock, err := lockFile(filepath.Join(s.dir, harnessKindsLockName))
	if err != nil {
		return
	}
	defer unlock()
	// Merge with what another process wrote; this process's records win.
	merged := s.prune(append(s.readFile(), s.mem...), identityAt)
	encoded, err := json.Marshal(kindFile{Version: 1, Boot: s.boot, Records: merged})
	if err != nil || len(encoded) > maxHarnessKindBytes {
		return
	}
	if err := writeAtomic(filepath.Join(s.dir, harnessKindsFileName), encoded); err != nil {
		return
	}
	s.mem = merged
}

// scriptPathAt returns the script an interpreted harness was started with.
func scriptPathAt(pid int) (string, bool) {
	proc := "/proc/" + strconv.Itoa(pid)
	raw, ok := readBoundedFile(proc+"/cmdline", maxProcCmdlineBytes)
	if !ok || len(raw) == 0 || raw[len(raw)-1] != 0 {
		return "", false
	}
	args := strings.Split(string(raw[:len(raw)-1]), "\x00")
	if len(args) < 2 || args[1] == "" {
		return "", false
	}
	if filepath.IsAbs(args[1]) {
		return args[1], true
	}
	return filepath.Join(proc, "cwd", args[1]), true
}

// kindResolver names the harness kind of an attested process from the node's
// own process table, never from the job.
type kindResolver struct {
	startup    map[string][]installedHarness
	repin      func() map[string][]installedHarness
	identityAt func(int) (procIdentity, bool)
	store      *kindStore
}

// NewHarnessKindResolver names which harness a bound process is. dir is where
// positive identifications are kept so they outlive a worker restart; "" keeps
// them in memory only. A process it cannot positively identify as exactly one
// kind has no kind, so a send to it refuses.
func NewHarnessKindResolver(dir string) func(context.Context, BoundIdentity) string {
	return (&kindResolver{
		startup:    pinnedTargets(installedTarget),
		repin:      func() map[string][]installedHarness { return pinnedTargets(installedTarget) },
		identityAt: procIdentityAt,
		store:      newKindStore(dir),
	}).resolve
}

// RecordBoundKinds wraps a bind prover so a harness it proves is recorded
// while its install is still the pinned one. A lane bound before its harness
// updates then keeps sending afterwards.
func RecordBoundKinds(prove func(context.Context, int) (BindFacts, error), dir string) func(context.Context, int) (BindFacts, error) {
	return recordKinds(prove, NewHarnessKindResolver(dir))
}

func recordKinds(prove func(context.Context, int) (BindFacts, error), resolve func(context.Context, BoundIdentity) string) func(context.Context, int) (BindFacts, error) {
	return func(ctx context.Context, peer int) (BindFacts, error) {
		facts, err := prove(ctx, peer)
		if err == nil {
			resolve(ctx, BoundIdentity{HarnessPID: facts.HarnessPID, HarnessStart: facts.HarnessStart})
		}
		return facts, err
	}
}

// identify runs the pinned-install check over both the startup pins and the
// installs as they are now. Two different kinds, or none, identify nothing.
func (r *kindResolver) identify(pid int, uid uint32) (kind string, interpreted bool) {
	pinsets := []map[string][]installedHarness{r.startup}
	if r.repin != nil {
		pinsets = append(pinsets, r.repin())
	}
	for _, pins := range pinsets {
		for harness, allowed := range pins {
			for _, target := range allowed {
				if !harnessProcessAt("/proc", pid, target, uid) {
					continue
				}
				if kind != "" && kind != harness {
					return "", false
				}
				kind = harness
				interpreted = interpreted || target.interpreter != ""
			}
		}
	}
	return kind, interpreted
}

func (r *kindResolver) imageMatches(pid int, record kindRecord) bool {
	exe, ok := statID("/proc/" + strconv.Itoa(pid) + "/exe")
	if !ok || exe != record.Exe {
		return false
	}
	if record.Script == nil {
		return true
	}
	script, ok := scriptPathAt(pid)
	if !ok {
		return false
	}
	current, ok := statID(script)
	return ok && current == *record.Script
}

func (r *kindResolver) resolve(ctx context.Context, identity BoundIdentity) string {
	if ctx.Err() != nil || !panePIDExpr.MatchString(identity.HarnessPID) || !processStartPattern.MatchString(identity.HarnessStart) {
		return ""
	}
	pid, err := strconv.Atoi(identity.HarnessPID)
	if err != nil {
		return ""
	}
	uid := uint32(os.Getuid())
	owner, ok := procOwner("/proc", pid)
	before, observed := r.identityAt(pid)
	if !ok || owner != uid || !observed || before.start != identity.HarnessStart {
		return ""
	}
	var found kindRecord
	fresh := false
	// A record only ever accepts the incarnation it was made for: the same
	// executable and the same script file. An exec, or a script replaced in
	// place, is a miss and falls through to the pinned-install check.
	if record, hit := r.store.get(identity.HarnessPID, identity.HarnessStart, r.identityAt); hit && r.imageMatches(pid, record) {
		found = record
	} else {
		fresh = true
		kind, interpreted := r.identify(pid, uid)
		if kind == "" {
			return ""
		}
		exe, exeOK := statID("/proc/" + identity.HarnessPID + "/exe")
		found = kindRecord{PID: identity.HarnessPID, Start: identity.HarnessStart, Kind: kind, Exe: exe}
		if interpreted {
			script, scriptOK := scriptPathAt(pid)
			id, idOK := statID(script)
			if !scriptOK || !idOK {
				return ""
			}
			found.Script = &id
		}
		if !exeOK {
			return ""
		}
	}
	after, again := r.identityAt(pid)
	if !again || after != before || ctx.Err() != nil {
		return ""
	}
	if fresh {
		r.store.put(found, r.identityAt)
	}
	return found.Kind
}
