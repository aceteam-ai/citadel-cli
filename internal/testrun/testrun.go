// Package testrun runs an agent session's verification command (a test suite,
// a mutation loop) and reports what happened as a receipt (citadel-cli#1785).
//
// This first slice is the issue's local fallback only: the command runs on
// this machine under a CPU cap (a lowered scheduling priority plus a
// cross-process concurrency limit) and the receipt says it ran locally and why.
// Remote placement on another node is not built yet, so every receipt from this
// package carries Placement "local" with a fallback reason.
//
// The exit code in a receipt always comes from the process state, never from
// parsing output. The receipt never carries the command line or its output,
// only a digest of the argv, so a token on the command line is not recorded.
package testrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

// Closed vocabularies used in receipts.
const (
	PlacementLocal = "local"

	// FallbackNoRemotePlacement: no remote placement exists in this build, so
	// the command ran locally under the cap.
	FallbackNoRemotePlacement = "no_remote_placement"

	ReceiptVersion = "1"
)

// Bounds on a spec. MaxTimeout keeps a forgotten run from holding a slot for
// longer than a working day; MaxSlots keeps the slot directory small.
const (
	MaxTimeout = 8 * time.Hour
	MaxSlots   = 64
	MaxNice    = 19
)

// ErrNoSlot reports that every local slot stayed busy for the whole slot wait.
var ErrNoSlot = errors.New("testrun: no local run slot became free")

// Spec is one command to run.
type Spec struct {
	// Argv is the command and its arguments; Argv[0] is resolved on PATH.
	Argv []string
	// Dir is the working directory; empty means the caller's.
	Dir string
	// Timeout bounds the command itself, counted after a slot is held.
	Timeout time.Duration
}

// Cap is the local CPU cap.
type Cap struct {
	// SlotDir holds one lock file per slot. Runs that share a SlotDir share
	// the concurrency limit, across processes.
	SlotDir string
	// Slots is how many capped runs may execute at once.
	Slots int
	// Nice is the scheduling niceness given to the command's process group
	// (Unix) or a below-normal priority class (Windows) when above zero.
	Nice int
	// SlotWait bounds the wait for a free slot.
	SlotWait time.Duration
	// Poll is the slot poll interval; zero means 250ms.
	Poll time.Duration
}

// Receipt is what a run reports. It names no path, argv or output.
type Receipt struct {
	Version        string    `json:"receipt_version"`
	Placement      string    `json:"placement"`
	FallbackReason string    `json:"fallback_reason,omitempty"`
	Node           string    `json:"node"`
	CommandSHA256  string    `json:"command_sha256"`
	StartedAt      time.Time `json:"started_at"`
	QueueMS        int64     `json:"queue_ms"`
	WallMS         int64     `json:"wall_ms"`
	ExitCode       int       `json:"exit_code"`
	Signaled       bool      `json:"signaled,omitempty"`
	TimedOut       bool      `json:"timed_out,omitempty"`
	CapSlots       int       `json:"cap_slots"`
	CapNice        int       `json:"cap_nice"`
}

// Validate refuses a spec that cannot run.
func (s Spec) Validate() error {
	if len(s.Argv) == 0 || s.Argv[0] == "" {
		return errors.New("testrun: empty command")
	}
	if s.Timeout <= 0 || s.Timeout > MaxTimeout {
		return fmt.Errorf("testrun: timeout must be in (0, %s]", MaxTimeout)
	}
	return nil
}

// Validate refuses a cap that cannot be enforced.
func (c Cap) Validate() error {
	if c.SlotDir == "" || !filepath.IsAbs(c.SlotDir) {
		return errors.New("testrun: slot dir must be an absolute path")
	}
	if c.Slots < 1 || c.Slots > MaxSlots {
		return fmt.Errorf("testrun: slots must be in [1, %d]", MaxSlots)
	}
	if c.Nice < 0 || c.Nice > MaxNice {
		return fmt.Errorf("testrun: nice must be in [0, %d]", MaxNice)
	}
	if c.SlotWait < 0 {
		return errors.New("testrun: slot wait must not be negative")
	}
	return nil
}

// CommandDigest is the receipt's command binding: sha256 over the argv, each
// element length-prefixed so element boundaries cannot shift.
func CommandDigest(argv []string) string {
	h := sha256.New()
	for _, a := range argv {
		_, _ = io.WriteString(h, strconv.Itoa(len(a)))
		_, _ = io.WriteString(h, ":")
		_, _ = io.WriteString(h, a)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// RunLocal waits for a slot under c, runs spec with the cap applied, streams
// its output to stdout and stderr, and returns the receipt. An error means the
// command did not run (bad spec, no slot, could not start); a command that ran
// and failed is a nil error with its real exit code in the receipt.
func RunLocal(ctx context.Context, spec Spec, c Cap, node string, stdout, stderr io.Writer) (Receipt, error) {
	if err := spec.Validate(); err != nil {
		return Receipt{}, err
	}
	if err := c.Validate(); err != nil {
		return Receipt{}, err
	}
	queued := time.Now()
	slot, err := acquireSlot(ctx, c)
	if err != nil {
		return Receipt{}, err
	}
	defer slot.Release()

	r := Receipt{
		Version:        ReceiptVersion,
		Placement:      PlacementLocal,
		FallbackReason: FallbackNoRemotePlacement,
		Node:           node,
		CommandSHA256:  CommandDigest(spec.Argv),
		CapSlots:       c.Slots,
		CapNice:        c.Nice,
	}
	runCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
	prepareCapped(cmd, c.Nice)

	r.StartedAt = time.Now().UTC()
	r.QueueMS = r.StartedAt.Sub(queued.UTC()).Milliseconds()
	if err := cmd.Start(); err != nil {
		return Receipt{}, fmt.Errorf("testrun: start command: %w", err)
	}
	applyNice(cmd, c.Nice)
	waitErr := cmd.Wait()
	r.WallMS = time.Since(r.StartedAt).Milliseconds()
	r.TimedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)

	st := cmd.ProcessState
	if st == nil {
		return Receipt{}, fmt.Errorf("testrun: command state unavailable: %w", waitErr)
	}
	r.ExitCode = st.ExitCode()
	if r.ExitCode < 0 {
		r.Signaled = true
	}
	return r, nil
}

// acquireSlot takes the first free slot lock in c.SlotDir, polling until
// c.SlotWait elapses or ctx ends.
func acquireSlot(ctx context.Context, c Cap) (*worklock.Lock, error) {
	if err := os.MkdirAll(c.SlotDir, 0o700); err != nil {
		return nil, fmt.Errorf("testrun: create slot dir: %w", err)
	}
	poll := c.Poll
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	deadline := time.Now().Add(c.SlotWait)
	for {
		for i := 0; i < c.Slots; i++ {
			path := filepath.Join(c.SlotDir, fmt.Sprintf("slot-%d.lock", i))
			l, err := worklock.AcquireFile(path, "", nil)
			if err == nil {
				return l, nil
			}
			var held *worklock.ErrAlreadyRunning
			if !errors.As(err, &held) {
				return nil, fmt.Errorf("testrun: slot lock: %w", err)
			}
		}
		if !time.Now().Before(deadline) {
			return nil, ErrNoSlot
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}
