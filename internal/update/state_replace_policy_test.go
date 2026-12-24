package update

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStateOwnerReplacementAllowed(t *testing.T) {
	const user = "S-1-5-21-1-2-3-1001"
	const other = "S-1-5-21-1-2-3-1002"
	const system = "S-1-5-18"
	admins := windowsAdministratorsSID
	cases := []struct {
		name                         string
		existing, replacement, token string
		want                         bool
	}{
		{"same owner", user, user, user, true},
		{"same owner without token", user, user, "", true},
		{"created elevated, written plain", admins, user, user, true},
		{"created plain, written elevated", user, admins, user, true},
		{"another user's state", other, user, user, false},
		{"another user's replacement", user, other, user, false},
		{"service writes user's state", user, admins, system, false},
		{"service owns state", system, user, user, false},
		{"admins pair without token", admins, user, "", false},
		{"empty existing", "", user, user, false},
		{"empty replacement", user, "", user, false},
	}
	for _, tc := range cases {
		if got := stateOwnerReplacementAllowed(tc.existing, tc.replacement, tc.token); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestStateOwnerErrorNamesStateNotExecutable(t *testing.T) {
	msg := stateOwnerError("S-1-5-32-544", "S-1-5-21-1-2-3-1001").Error()
	if strings.Contains(msg, "executable") || !strings.Contains(msg, "update state owner") {
		t.Fatalf("misleading owner error: %q", msg)
	}
}

func TestRetryStateReplace(t *testing.T) {
	busy := errors.New("busy")
	fatal := errors.New("fatal")
	retryable := func(err error) bool { return errors.Is(err, busy) }
	delays := []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond}

	run := func(results ...error) (error, int, []time.Duration) {
		calls := 0
		var slept []time.Duration
		err := retryStateReplace(func() error {
			err := results[min(calls, len(results)-1)]
			calls++
			return err
		}, retryable, delays, func(d time.Duration) { slept = append(slept, d) })
		return err, calls, slept
	}

	if err, calls, slept := run(nil); err != nil || calls != 1 || len(slept) != 0 {
		t.Fatalf("success: err=%v calls=%d slept=%v", err, calls, slept)
	}
	if err, calls, _ := run(busy, busy, nil); err != nil || calls != 3 {
		t.Fatalf("transient: err=%v calls=%d", err, calls)
	}
	if err, calls, _ := run(fatal); !errors.Is(err, fatal) || calls != 1 {
		t.Fatalf("non-retryable retried: err=%v calls=%d", err, calls)
	}
	err, calls, slept := run(busy)
	if !errors.Is(err, busy) || calls != len(delays)+1 || len(slept) != len(delays) {
		t.Fatalf("not bounded: err=%v calls=%d slept=%v", err, calls, slept)
	}
	var total time.Duration
	for _, d := range stateReplaceDelays {
		total += d
	}
	if total >= stateLockTimeout/2 {
		t.Fatalf("replace backoff %v too close to the lock timeout", total)
	}
}
