// Package heavyslot owns the per-host heavy slot (citadel-cli#2181): an
// exclusive resource that heavy commands (a full typecheck or test run) take
// before they start, so several of them started together on one host run one
// after the other instead of stacking and pushing the host into memory
// pressure kills.
//
// Slots.Acquire decides who runs: each slot is an OS file lock in the slot
// directory, and a caller that finds every slot held waits, polling, until one
// is free or its context ends. A lock held by a process that died is released
// by the kernel, so a crashed run never strands a slot. Journal owns the
// bounded record of finished runs (wait time, peak memory, exit code) that the
// worker heartbeat reports. A record never carries argv, environment or a
// path: only the program's base name.
package heavyslot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultCount is the slot count when nothing configures one.
	DefaultCount = 1
	// MaxCount bounds a configured slot count.
	MaxCount = 64
	// CountEnv configures the slot count for this host.
	CountEnv = "CITADEL_HEAVY_SLOTS"
	// DefaultPoll is how often a waiting caller retries the slots.
	DefaultPoll = 250 * time.Millisecond
	// ClassHeavy is the only run class today.
	ClassHeavy = "heavy"
)

// ErrUnsupported is returned where the platform has no file lock this
// package can use.
var ErrUnsupported = errors.New("heavy slots are not supported on this platform")

// ResolveCount returns the configured slot count: the CountEnv value when set,
// else DefaultCount. A value that is not an integer in 1..MaxCount is an
// error, never a silent fallback, so a typo cannot quietly change the host's
// concurrency.
func ResolveCount(getenv func(string) string) (int, error) {
	raw := strings.TrimSpace(getenv(CountEnv))
	if raw == "" {
		return DefaultCount, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > MaxCount {
		return 0, fmt.Errorf("%s must be an integer from 1 to %d, got %q", CountEnv, MaxCount, raw)
	}
	return n, nil
}

// Slots is the heavy slot set of one host.
type Slots struct {
	Dir   string
	Count int
	Poll  time.Duration
}

// Held is one acquired slot. Release frees it; calling it again is a no-op.
type Held struct {
	Slot int
	// Wait is how long Acquire waited before the slot was free.
	Wait    time.Duration
	release func()
}

// Release frees the slot.
func (h *Held) Release() {
	if h != nil && h.release != nil {
		h.release()
		h.release = nil
	}
}

func (s Slots) slotPath(i int) string {
	return filepath.Join(s.Dir, fmt.Sprintf("slot-%d.lock", i))
}

// Acquire takes the first free slot, waiting while all are held. onWait, when
// non-nil, is called once, the first time every slot is found held, so the
// caller can say it is queued.
func (s Slots) Acquire(ctx context.Context, onWait func()) (*Held, error) {
	count := s.Count
	if count < 1 {
		count = DefaultCount
	}
	if count > MaxCount {
		return nil, fmt.Errorf("heavy slot count %d exceeds %d", count, MaxCount)
	}
	poll := s.Poll
	if poll <= 0 {
		poll = DefaultPoll
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("heavy slot directory: %w", err)
	}
	start := time.Now()
	waited := false
	for {
		for i := 0; i < count; i++ {
			release, ok, err := tryLock(s.slotPath(i))
			if err != nil {
				return nil, err
			}
			if ok {
				return &Held{Slot: i, Wait: time.Since(start), release: release}, nil
			}
		}
		if !waited {
			waited = true
			if onWait != nil {
				onWait()
			}
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
