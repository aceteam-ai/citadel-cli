//go:build linux

package status

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	cgroupTreeLimit      = 256
	// Control files do not consume the cgroup budget, but enumeration stays bounded.
	cgroupTreeEntryLimit = 4096
	cgroupFileLimit      = 4096
	journalLimit         = 64 << 10
)

func readCgroupFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, cgroupFileLimit+1))
	if err != nil || len(data) > cgroupFileLimit {
		return nil, fmt.Errorf("cgroup source exceeds limit")
	}
	return data, nil
}

func parseCgroupNumber(raw []byte) (uint64, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || strings.ContainsAny(text, " \t\r\n") {
		return 0, errors.New("invalid cgroup number")
	}
	return strconv.ParseUint(text, 10, 64)
}

func parseCgroupValues(raw []byte, wanted ...string) map[string]uint64 {
	result := make(map[string]uint64)
	seen := make(map[string]bool)
	if len(raw) > cgroupFileLimit {
		return result
	}
	allowed := make(map[string]bool, len(wanted))
	for _, key := range wanted {
		allowed[key] = true
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !allowed[fields[0]] {
			continue
		}
		if seen[fields[0]] {
			delete(result, fields[0])
			continue
		}
		seen[fields[0]] = true
		if number, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			result[fields[0]] = number
		}
	}
	return result
}

func memoryCgroupRoot() (string, error) {
	raw, err := readCgroupFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	return userMemoryCgroupRoot(raw, strconv.Itoa(os.Getuid()))
}

func userMemoryCgroupRoot(raw []byte, uid string) (string, error) {
	prefix := []string{"user.slice", "user-" + uid + ".slice", "user@" + uid + ".service"}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "0::/") {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(line, "0::/"), "/")
		if len(parts) < len(prefix) {
			break
		}
		for i := range prefix {
			if parts[i] != prefix[i] {
				return "", errors.New("not in the owning user manager")
			}
		}
		for _, part := range parts {
			if !safeCgroupUnit(part) {
				return "", errors.New("invalid worker cgroup path")
			}
		}
		return filepath.Join(append([]string{"/sys/fs/cgroup"}, parts...)...), nil
	}
	return "", errors.New("cgroup v2 user manager unavailable")
}

func safeCgroupUnit(name string) bool {
	if name == "" || len(name) > 64 || name == "." || name == ".." {
		return false
	}
	for _, ch := range name {
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' ||
			ch >= '0' && ch <= '9' || strings.ContainsRune("-_.@:", ch) {
			continue
		}
		return false
	}
	return true
}

func memoryCgroupKind(relative string) string {
	name := filepath.Base(relative)
	switch {
	case strings.Contains("/"+filepath.ToSlash(relative)+"/", "/lanes.slice/"):
		return "lane"
	case strings.Contains(name, "holder") || strings.Contains(name, "tmux"):
		return "holder"
	case strings.HasSuffix(name, ".service"):
		return "service"
	case strings.HasSuffix(name, ".scope"):
		return "session"
	default:
		return "other"
	}
}

func readMemoryCgroup(root, relative string) (memoryCgroupSample, bool) {
	dir := filepath.Join(root, relative)
	current, err := readCgroupFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return memoryCgroupSample{}, false
	}
	bytes, err := parseCgroupNumber(current)
	if err != nil {
		return memoryCgroupSample{}, false
	}
	name := filepath.Base(relative)
	if relative == "" {
		name = filepath.Base(root)
	}
	if !safeCgroupUnit(name) {
		return memoryCgroupSample{}, false
	}
	kindPath := relative
	if kindPath == "" {
		kindPath = name
	}
	key := filepath.ToSlash(relative)
	if key == "" {
		key = "."
	}
	sample := memoryCgroupSample{row: MemoryCgroupRow{Name: name, Kind: memoryCgroupKind(kindPath), CurrentMB: bytes / 1_000_000}, key: key, currentBytes: bytes}
	info, err := os.Lstat(dir)
	if err != nil {
		return memoryCgroupSample{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || stat.Ino == 0 {
		return memoryCgroupSample{}, false
	}
	sample.identity = stat.Ino
	if raw, err := readCgroupFile(filepath.Join(dir, "memory.stat")); err == nil {
		stats := parseCgroupValues(raw, "anon", "file")
		if value, ok := stats["anon"]; ok {
			sample.anonBytes, sample.anonKnown = value, true
			mb := value / 1_000_000
			sample.row.AnonMB = &mb
		}
		if value, ok := stats["file"]; ok {
			mb := value / 1_000_000
			sample.row.FileMB = &mb
		}
	}
	if raw, err := readCgroupFile(filepath.Join(dir, "memory.swap.current")); err == nil {
		if value, err := parseCgroupNumber(raw); err == nil {
			mb := value / 1_000_000
			sample.row.SwapMB = &mb
		}
	}
	if raw, err := readCgroupFile(filepath.Join(dir, "memory.max")); err == nil && strings.TrimSpace(string(raw)) != "max" {
		if value, err := parseCgroupNumber(raw); err == nil && value > 0 {
			sample.maxBytes = value
			mb := value / 1_000_000
			sample.row.MaxMB = &mb
		}
	}
	if raw, err := readCgroupFile(filepath.Join(dir, "memory.pressure")); err == nil {
		some, _ := parseHostMemoryPSI(raw)
		sample.row.PSISomeAvg10 = some
		sample.pressureKnown = some != nil
	}
	if raw, err := readCgroupFile(filepath.Join(dir, "memory.events.local")); err == nil {
		counts := parseCgroupValues(raw, "max", "oom_kill")
		if maxEvents, ok := counts["max"]; ok {
			if oomKills, ok := counts["oom_kill"]; ok {
				sample.maxEvents, sample.oomKills, sample.eventsKnown = maxEvents, oomKills, true
			}
		}
	}
	return sample, true
}

// scanMemoryCgroupTree walks a fixed local root incrementally. It never reads
// all directory entries into memory and refuses an oversized tree.
func scanMemoryCgroupTree(root string) (*memoryCgroupObservation, error) {
	// A leaf can have an empty cgroup.controllers even while memory accounting
	// is active. Require the actual memory source at the worker's cgroup.
	if raw, err := readCgroupFile(filepath.Join(root, "memory.current")); err != nil {
		return nil, err
	} else if _, err := parseCgroupNumber(raw); err != nil {
		return nil, err
	}
	result := &memoryCgroupObservation{}
	if raw, err := readCgroupFile(filepath.Join(root, "memory.pressure")); err == nil {
		if some, _ := parseCapacityPressure(raw); some != nil {
			result.rootPressure, result.rootPressureOK = *some, true
		}
	}
	type queued struct {
		relative string
		depth    int
	}
	queue := []queued{{"", 0}}
	visited := 0
	inspected := 0
	entries := 0
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		visited++
		if visited > cgroupTreeLimit {
			return nil, errors.New("cgroup tree exceeds limit")
		}
		if sample, ok := readMemoryCgroup(root, item.relative); ok {
			result.rows = append(result.rows, sample)
		}
		if item.depth >= 6 {
			continue
		}
		dir, err := os.Open(filepath.Join(root, item.relative))
		if err != nil {
			return nil, err
		}
		for {
			names, err := dir.Readdirnames(1)
			if len(names) == 0 {
				if err != io.EOF {
					dir.Close()
					return nil, err
				}
				break
			}
			name := names[0]
			entries++
			if entries > cgroupTreeEntryLimit {
				dir.Close()
				return nil, errors.New("cgroup directory entries exceed limit")
			}
			path := filepath.Join(root, item.relative, name)
			info, statErr := os.Lstat(path)
			if statErr == nil && info.IsDir() {
				inspected++
				if inspected > cgroupTreeLimit {
					dir.Close()
					return nil, errors.New("cgroup tree exceeds limit")
				}
				if safeCgroupUnit(name) {
					queue = append(queue, queued{filepath.Join(item.relative, name), item.depth + 1})
				}
			}
			if len(queue)+visited > cgroupTreeLimit {
				dir.Close()
				return nil, errors.New("cgroup tree exceeds limit")
			}
			if err != nil {
				if err != io.EOF {
					dir.Close()
					return nil, err
				}
				break
			}
		}
		dir.Close()
	}
	return result, nil
}

type cappedJournalBuffer struct{ bytes.Buffer }

var oomdJournalCache struct {
	sync.Mutex
	at    time.Time
	root  string
	kills []memoryJournalKill
}

func (b *cappedJournalBuffer) Write(data []byte) (int, error) {
	if b.Len()+len(data) > journalLimit {
		return 0, errors.New("journal output exceeds limit")
	}
	return b.Buffer.Write(data)
}

func readOOMDJournal(root string) []memoryJournalKill {
	oomdJournalCache.Lock()
	defer oomdJournalCache.Unlock()
	if oomdJournalCache.root == root && time.Since(oomdJournalCache.at) < 30*time.Second {
		return append([]memoryJournalKill(nil), oomdJournalCache.kills...)
	}
	oomdJournalCache.at = time.Now()
	oomdJournalCache.root = root
	oomdJournalCache.kills = nil
	binary := "/usr/bin/journalctl"
	if _, err := os.Stat(binary); err != nil {
		binary = "/bin/journalctl"
		if _, err := os.Stat(binary); err != nil {
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "-u", "systemd-oomd", "--output=json", "--since=-2min", "-n", "32", "--no-pager")
	var output cappedJournalBuffer
	command.Stdout = &output
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return nil
	}
	oomdJournalCache.kills = parseOOMDJournal(output.Bytes(), root)
	return append([]memoryJournalKill(nil), oomdJournalCache.kills...)
}

func parseOOMDJournal(raw []byte, root string) []memoryJournalKill {
	var kills []memoryJournalKill
	prefix := strings.TrimPrefix(root, "/sys/fs/cgroup")
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), 8192)
	for scanner.Scan() {
		var entry struct {
			Cursor  string `json:"__CURSOR"`
			Message string `json:"MESSAGE"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry.Cursor == "" || len(entry.Cursor) > 256 ||
			!strings.Contains(strings.ToLower(entry.Message), "killed") {
			continue
		}
		name := ""
		for _, field := range strings.Fields(entry.Message) {
			field = strings.Trim(field, "\"'.,:;()[]")
			if field != prefix && !strings.HasPrefix(field, prefix+"/") {
				continue
			}
			candidate := filepath.Base(field)
			if safeCgroupUnit(candidate) && (strings.HasSuffix(candidate, ".scope") || strings.HasSuffix(candidate, ".service")) {
				name = candidate
				break
			}
		}
		if name == "" {
			continue
		}
		cause := "systemd-oomd kill"
		if strings.Contains(strings.ToLower(entry.Message), "swap") {
			cause = "systemd-oomd swap pressure"
		} else if strings.Contains(strings.ToLower(entry.Message), "memory") {
			cause = "systemd-oomd memory pressure"
		}
		kills = append(kills, memoryJournalKill{id: entry.Cursor, name: name, cause: cause})
	}
	return kills
}

func nativeMemoryCgroupObservation() (*memoryCgroupObservation, error) {
	root, err := memoryCgroupRoot()
	if err != nil {
		return nil, err
	}
	result, err := scanMemoryCgroupTree(root)
	if err != nil {
		return nil, err
	}
	result.journal = readOOMDJournal(root)
	return result, nil
}
