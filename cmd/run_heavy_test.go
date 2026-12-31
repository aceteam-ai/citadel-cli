//go:build unix

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/heavyslot"
)

func noEnv(string) string { return "" }

func ctxTimeout(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestCheckHeavyRunInvocation(t *testing.T) {
	cases := []struct {
		name       string
		class      string
		atDash     int
		args       []string
		excl, rest bool
		ok         bool
	}{
		{"valid", "heavy", 0, []string{"fake-check"}, false, false, true},
		{"unknown class", "light", 0, []string{"fake-check"}, false, false, false},
		{"no dash", "heavy", -1, []string{"fake-check"}, false, false, false},
		{"args before dash", "heavy", 1, []string{"x", "fake-check"}, false, false, false},
		{"no command", "heavy", 0, nil, false, false, false},
		{"with exclusive", "heavy", 0, []string{"fake-check"}, true, false, false},
		{"with restart", "heavy", 0, []string{"fake-check"}, false, true, false},
	}
	for _, tc := range cases {
		err := checkHeavyRunInvocation(tc.class, tc.atDash, tc.args, tc.excl, tc.rest)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.name, err)
		}
	}
}

// Two heavy commands started together run one after the other, and each
// caller gets its own command's exit code.
func TestRunHeavyCommandQueuesAndPassesExitCodes(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	codes := make([]int, 2)
	stderrs := make([]*bytes.Buffer, 2)
	scripts := []string{"sleep 0.4; exit 7", "exit 9"}
	for i := range scripts {
		stderrs[i] = &bytes.Buffer{}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		codes[0] = runHeavyCommand(dir, noEnv, []string{"/bin/sh", "-c", scripts[0]}, nil, io.Discard, stderrs[0])
	}()
	// Wait until the first run holds the slot.
	deadline := time.Now().Add(3 * time.Second)
	for {
		runsSlotHeld := func() bool {
			held, err := (heavyslot.Slots{Dir: dir, Count: 1}).Acquire(ctxTimeout(t, 5*time.Millisecond), nil)
			if err != nil {
				return true
			}
			held.Release()
			return false
		}()
		if runsSlotHeld {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first heavy run never took the slot")
		}
		time.Sleep(5 * time.Millisecond)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		codes[1] = runHeavyCommand(dir, noEnv, []string{"/bin/sh", "-c", scripts[1]}, nil, io.Discard, stderrs[1])
	}()
	wg.Wait()

	if codes[0] != 7 || codes[1] != 9 {
		t.Fatalf("exit codes = %v, want [7 9]", codes)
	}
	if !strings.Contains(stderrs[1].String(), "queued") {
		t.Fatalf("second run did not report queueing: %q", stderrs[1].String())
	}
	for i, buf := range stderrs {
		if !strings.Contains(buf.String(), "peak_memory=") {
			t.Fatalf("run %d did not report peak memory: %q", i, buf.String())
		}
	}

	activity := heavyRunActivityAt(dir, noEnv)
	if activity.Slots != 1 || activity.Reason != "" || len(activity.Recent) != 2 {
		t.Fatalf("activity = %+v", activity)
	}
	first, second := activity.Recent[0], activity.Recent[1]
	if first.ExitCode != 7 || second.ExitCode != 9 {
		t.Fatalf("recorded exit codes %d, %d", first.ExitCode, second.ExitCode)
	}
	if second.WaitMS <= 0 {
		t.Fatalf("second wait = %dms, want > 0", second.WaitMS)
	}
	if second.StartedAt.Before(first.EndedAt) {
		t.Fatal("heavy runs overlapped")
	}
	for _, r := range activity.Recent {
		if r.PeakMemoryMB == nil || *r.PeakMemoryMB == 0 {
			t.Fatalf("missing peak memory: %+v", r)
		}
	}
	// The heartbeat projection carries no argv.
	data, err := json.Marshal(activity)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "sleep") {
		t.Fatalf("heartbeat carries command text: %s", data)
	}
}

func TestRunHeavyCommandRefusesBadSlotCount(t *testing.T) {
	var stderr bytes.Buffer
	env := func(string) string { return "zero" }
	if code := runHeavyCommand(t.TempDir(), env, []string{"/bin/true"}, nil, io.Discard, &stderr); code != 125 {
		t.Fatalf("code = %d, want 125", code)
	}
	if !strings.Contains(stderr.String(), heavyslot.CountEnv) {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestHeavyRunActivityEmptyAndMisconfigured(t *testing.T) {
	a := heavyRunActivityAt(t.TempDir(), noEnv)
	if a.Slots != 1 || a.Reason != "" || len(a.Recent) != 0 {
		t.Fatalf("empty activity = %+v", a)
	}
	a = heavyRunActivityAt(t.TempDir(), func(string) string { return "4" })
	if a.Slots != 4 {
		t.Fatalf("slots = %d", a.Slots)
	}
	a = heavyRunActivityAt(t.TempDir(), func(string) string { return "-2" })
	if a.Reason == "" {
		t.Fatal("misconfigured count not reported")
	}
}
