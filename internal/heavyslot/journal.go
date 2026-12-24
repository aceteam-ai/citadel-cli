package heavyslot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const (
	// JournalLimit bounds how many finished runs the journal keeps.
	JournalLimit = 16
	journalFile  = "runs.json"
	journalLock  = "runs.lock"
	// journalMaxBytes bounds a journal read, so a damaged or hostile file
	// cannot make the heartbeat read without limit.
	journalMaxBytes = 64 << 10
	programMaxLen   = 64
)

// Run is one finished heavy run. Program is the base name of the command
// only. PeakMemoryMB is nil when the platform reported no figure;
// PeakMemorySource names how it was measured.
type Run struct {
	Class            string    `json:"class"`
	Program          string    `json:"program,omitempty"`
	Slot             int       `json:"slot"`
	QueuedAt         time.Time `json:"queued_at"`
	StartedAt        time.Time `json:"started_at"`
	EndedAt          time.Time `json:"ended_at"`
	WaitMS           int64     `json:"wait_ms"`
	ExitCode         int       `json:"exit_code"`
	PeakMemoryMB     *uint64   `json:"peak_memory_mb,omitempty"`
	PeakMemorySource string    `json:"peak_memory_source,omitempty"`
}

// ProgramName reduces argv[0] to a bounded base name with no control
// characters, the only part of a command a record may carry.
func ProgramName(argv0 string) string {
	base := filepath.Base(strings.ReplaceAll(argv0, "\\", "/"))
	if base == "." || base == "/" {
		return ""
	}
	base = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, base)
	if len(base) > programMaxLen {
		base = base[:programMaxLen]
	}
	return base
}

// Journal is the bounded record of finished runs in the slot directory.
type Journal struct {
	Dir string
}

// Append records run, keeping the newest JournalLimit records. Writers are
// serialized by a lock file and the journal is replaced atomically, so a
// reader never sees a partial file.
func (j Journal) Append(run Run) error {
	if err := os.MkdirAll(j.Dir, 0o755); err != nil {
		return err
	}
	release, err := lockBlocking(filepath.Join(j.Dir, journalLock))
	if err != nil {
		return fmt.Errorf("lock heavy run journal: %w", err)
	}
	defer release()
	runs, err := j.Read()
	if err != nil {
		// A damaged journal is replaced, not appended to: it is telemetry,
		// and the new record is worth more than the unreadable ones.
		runs = nil
	}
	runs = append(runs, run)
	if len(runs) > JournalLimit {
		runs = runs[len(runs)-JournalLimit:]
	}
	data, err := json.Marshal(runs)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(j.Dir, journalFile+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(j.Dir, journalFile))
}

// Read returns the recorded runs, oldest first. A missing journal is no
// runs and no error.
func (j Journal) Read() ([]Run, error) {
	f, err := os.Open(filepath.Join(j.Dir, journalFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, journalMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > journalMaxBytes {
		return nil, errors.New("heavy run journal exceeds its size bound")
	}
	var runs []Run
	if err := json.Unmarshal(data, &runs); err != nil {
		return nil, fmt.Errorf("heavy run journal: %w", err)
	}
	if len(runs) > JournalLimit {
		runs = runs[len(runs)-JournalLimit:]
	}
	return runs, nil
}
