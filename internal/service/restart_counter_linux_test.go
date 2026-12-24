//go:build linux

package service

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"testing"
)

func TestOwnServiceUnit(t *testing.T) {
	cases := []struct {
		name     string
		cgroup   string
		unit     string
		userMode bool
		ok       bool
	}{
		{"system unit", "0::/system.slice/citadel-worker.service\n", "citadel-worker.service", false, true},
		{"user unit", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/citadel.service\n", "citadel.service", true, true},
		{"delegated subgroup", "0::/system.slice/citadel-worker.service/payload\n", "citadel-worker.service", false, true},
		{"terminal scope under user manager", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/vte-spawn-1.scope\n", "", false, false},
		{"login session", "0::/user.slice/user-1000.slice/session-3.scope\n", "", false, false},
		{"root cgroup", "0::/\n", "", false, false},
		{"hybrid name=systemd", "12:cpu:/\n1:name=systemd:/system.slice/citadel.service\n", "citadel.service", false, true},
		{"unsafe name", "0::/system.slice/-bad.service\n", "", false, false},
		{"empty", "", "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit, userMode, ok := ownServiceUnit(tc.cgroup)
			if unit != tc.unit || userMode != tc.userMode || ok != tc.ok {
				t.Fatalf("ownServiceUnit = (%q, %v, %v), want (%q, %v, %v)", unit, userMode, ok, tc.unit, tc.userMode, tc.ok)
			}
		})
	}
}

func stubRestartCounter(t *testing.T, cgroup string, euid int) *[][]string {
	t.Helper()
	origRead, origEUID, origRun := readOwnCgroup, restartCounterEUID, runResetFailed
	t.Cleanup(func() { readOwnCgroup, restartCounterEUID, runResetFailed = origRead, origEUID, origRun })
	readOwnCgroup = func() ([]byte, error) { return []byte(cgroup), nil }
	restartCounterEUID = func() int { return euid }
	var ran [][]string
	runResetFailed = func(cmd *exec.Cmd) error { ran = append(ran, cmd.Args[1:]); return nil }
	return &ran
}

func TestResetOwnRestartCounterSystemUnitAsRoot(t *testing.T) {
	t.Setenv("INVOCATION_ID", "synthetic")
	ran := stubRestartCounter(t, "0::/system.slice/citadel-worker.service\n", 0)
	if err := ResetOwnRestartCounter(context.Background()); err != nil {
		t.Fatalf("ResetOwnRestartCounter: %v", err)
	}
	want := [][]string{{"reset-failed", "--", "citadel-worker.service"}}
	if !reflect.DeepEqual(*ran, want) {
		t.Fatalf("systemctl argv = %v, want %v", *ran, want)
	}
}

func TestResetOwnRestartCounterUserUnit(t *testing.T) {
	t.Setenv("INVOCATION_ID", "synthetic")
	ran := stubRestartCounter(t, "0::/user.slice/user-1000.slice/user@1000.service/app.slice/citadel.service\n", 1000)
	if err := ResetOwnRestartCounter(context.Background()); err != nil {
		t.Fatalf("ResetOwnRestartCounter: %v", err)
	}
	want := [][]string{{"--user", "reset-failed", "--", "citadel.service"}}
	if !reflect.DeepEqual(*ran, want) {
		t.Fatalf("systemctl argv = %v, want %v", *ran, want)
	}
}

func TestResetOwnRestartCounterRefusals(t *testing.T) {
	t.Run("not service managed", func(t *testing.T) {
		t.Setenv("INVOCATION_ID", "")
		ran := stubRestartCounter(t, "0::/system.slice/citadel-worker.service\n", 0)
		if err := ResetOwnRestartCounter(context.Background()); !errors.Is(err, errNoOwnServiceUnit) {
			t.Fatalf("err = %v, want errNoOwnServiceUnit", err)
		}
		if len(*ran) != 0 {
			t.Fatalf("systemctl ran: %v", *ran)
		}
	})
	t.Run("non-root in system unit", func(t *testing.T) {
		t.Setenv("INVOCATION_ID", "synthetic")
		ran := stubRestartCounter(t, "0::/system.slice/citadel-worker.service\n", 1000)
		if err := ResetOwnRestartCounter(context.Background()); !errors.Is(err, errSystemUnitNonRoot) {
			t.Fatalf("err = %v, want errSystemUnitNonRoot", err)
		}
		if len(*ran) != 0 {
			t.Fatalf("systemctl ran: %v", *ran)
		}
	})
	t.Run("in a scope", func(t *testing.T) {
		t.Setenv("INVOCATION_ID", "synthetic")
		ran := stubRestartCounter(t, "0::/user.slice/user-1000.slice/session-3.scope\n", 0)
		if err := ResetOwnRestartCounter(context.Background()); !errors.Is(err, errNoOwnServiceUnit) {
			t.Fatalf("err = %v, want errNoOwnServiceUnit", err)
		}
		if len(*ran) != 0 {
			t.Fatalf("systemctl ran: %v", *ran)
		}
	})
	t.Run("systemctl failure is returned", func(t *testing.T) {
		t.Setenv("INVOCATION_ID", "synthetic")
		stubRestartCounter(t, "0::/system.slice/citadel-worker.service\n", 0)
		runResetFailed = func(*exec.Cmd) error { return errors.New("exit status 1") }
		if err := ResetOwnRestartCounter(context.Background()); err == nil {
			t.Fatal("want an error from a failed systemctl")
		}
	})
}
