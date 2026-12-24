//go:build unix

package heavyslot

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func testOpts(dir string, count int, script string) ExecOptions {
	return ExecOptions{
		Slots:   Slots{Dir: dir, Count: count, Poll: 10 * time.Millisecond},
		Journal: Journal{Dir: dir},
		Argv:    []string{"/bin/sh", "-c", script},
		Stdout:  io.Discard,
		Stderr:  io.Discard,
	}
}

type result struct {
	code int
	run  Run
	err  error
}

func TestTwoHeavyRunsRunOneAfterTheOther(t *testing.T) {
	dir := t.TempDir()
	first := testOpts(dir, 1, "sleep 0.4; exit 3")
	queued := make(chan struct{})
	second := testOpts(dir, 1, "exit 5")
	second.OnWait = func() { close(queued) }

	var wg sync.WaitGroup
	results := make([]result, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		code, run, err := Execute(context.Background(), first)
		results[0] = result{code, run, err}
	}()
	// Start the second run only once the first holds the slot.
	deadline := time.Now().Add(2 * time.Second)
	for {
		h, err := first.Slots.Acquire(ctxWithTimeout(t, 5*time.Millisecond), nil)
		if err != nil {
			break
		}
		h.Release()
		if time.Now().After(deadline) {
			t.Fatal("first run never took the slot")
		}
		time.Sleep(5 * time.Millisecond)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		code, run, err := Execute(context.Background(), second)
		results[1] = result{code, run, err}
	}()
	wg.Wait()

	for i, r := range results {
		if r.err != nil {
			t.Fatalf("run %d: %v", i, r.err)
		}
	}
	select {
	case <-queued:
	default:
		t.Fatal("second run was never queued")
	}
	if results[0].code != 3 || results[1].code != 5 {
		t.Fatalf("exit codes = %d, %d; want 3, 5", results[0].code, results[1].code)
	}
	if results[1].run.StartedAt.Before(results[0].run.EndedAt) {
		t.Fatalf("runs overlapped: second started %v before first ended %v", results[1].run.StartedAt, results[0].run.EndedAt)
	}
	if results[1].run.WaitMS <= 0 {
		t.Fatalf("second wait = %dms, want > 0", results[1].run.WaitMS)
	}

	runs, err := Journal{Dir: dir}.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("journal has %d runs, want 2", len(runs))
	}
	for _, r := range runs {
		if r.PeakMemoryMB == nil || *r.PeakMemoryMB == 0 || r.PeakMemorySource != peakMemorySource {
			t.Fatalf("run without peak memory: %+v", r)
		}
		if r.Program != "sh" || r.Class != ClassHeavy {
			t.Fatalf("unexpected record: %+v", r)
		}
	}
}

func ctxWithTimeout(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestSlotCountTwoRunsConcurrently(t *testing.T) {
	dir := t.TempDir()
	slots := Slots{Dir: dir, Count: 2, Poll: 10 * time.Millisecond}
	a, err := slots.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	b, err := slots.Acquire(ctxWithTimeout(t, time.Second), func() { t.Error("second slot should be free") })
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	if a.Slot == b.Slot {
		t.Fatalf("both holders got slot %d", a.Slot)
	}
	if _, err := slots.Acquire(ctxWithTimeout(t, 50*time.Millisecond), nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third acquire err = %v, want deadline", err)
	}
}

func TestQueuedRunCancelledRunsNothing(t *testing.T) {
	dir := t.TempDir()
	opts := testOpts(dir, 1, "exit 0")
	held, err := opts.Slots.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	_, _, err = Execute(ctxWithTimeout(t, 50*time.Millisecond), opts)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline", err)
	}
	runs, _ := Journal{Dir: dir}.Read()
	if len(runs) != 0 {
		t.Fatalf("a cancelled queued run was recorded: %+v", runs)
	}
}

func TestSignalledRunReturnsShellStyleCode(t *testing.T) {
	code, _, err := Execute(context.Background(), testOpts(t.TempDir(), 1, "kill -TERM $$"))
	if err != nil {
		t.Fatal(err)
	}
	if code != 128+15 {
		t.Fatalf("code = %d, want %d", code, 128+15)
	}
}

func TestSlotReleasedWhenHolderDies(t *testing.T) {
	dir := t.TempDir()
	slots := Slots{Dir: dir, Count: 1, Poll: 10 * time.Millisecond}
	held, err := slots.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	held.Release()
	held.Release() // idempotent
	again, err := slots.Acquire(ctxWithTimeout(t, time.Second), nil)
	if err != nil {
		t.Fatal(err)
	}
	again.Release()
}

func TestJournalIsBounded(t *testing.T) {
	j := Journal{Dir: t.TempDir()}
	for i := 0; i < JournalLimit+5; i++ {
		if err := j.Append(Run{Class: ClassHeavy, ExitCode: i}); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := j.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != JournalLimit || runs[0].ExitCode != 5 || runs[len(runs)-1].ExitCode != JournalLimit+4 {
		t.Fatalf("journal = %d runs, first %d", len(runs), runs[0].ExitCode)
	}
}

func TestResolveCount(t *testing.T) {
	env := func(v string) func(string) string { return func(string) string { return v } }
	if n, err := ResolveCount(env("")); err != nil || n != DefaultCount {
		t.Fatalf("unset: %d, %v", n, err)
	}
	if n, err := ResolveCount(env(" 3 ")); err != nil || n != 3 {
		t.Fatalf("3: %d, %v", n, err)
	}
	for _, bad := range []string{"0", "-1", "x", "65"} {
		if _, err := ResolveCount(env(bad)); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestProgramNameKeepsOnlyABoundedBaseName(t *testing.T) {
	if got := ProgramName("/opt/tools/bin/fake-check"); got != "fake-check" {
		t.Fatalf("got %q", got)
	}
	if got := ProgramName("a\x1b[31mb"); strings.ContainsRune(got, 0x1b) {
		t.Fatalf("control character kept: %q", got)
	}
	if got := ProgramName(strings.Repeat("x", 200)); len(got) != programMaxLen {
		t.Fatalf("len = %d", len(got))
	}
}
