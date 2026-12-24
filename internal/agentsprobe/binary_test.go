package agentsprobe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestProbeBinaryRefusesPathsAndShellNames(t *testing.T) {
	for _, name := range []string{"", "/bin/sh", "../x", "a b", "a;b", "-x", "dir/claude"} {
		if _, err := ProbeBinary(context.Background(), name, Options{}); err == nil {
			t.Errorf("ProbeBinary(%q) accepted a non-bare name", name)
		}
	}
}

func TestProbeBinaryMissingIsNotAnError(t *testing.T) {
	res, err := ProbeBinary(context.Background(), "harness-test-no-such-binary", Options{PathEnv: t.TempDir()})
	if err != nil || res.Installed || res.Version != "" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestOptionsForUIDNonRootUsesOwnEnvironmentAndNeverResolves(t *testing.T) {
	called := false
	opts, err := OptionsForUID(1000, func() (Target, error) { called = true; return Target{}, nil })
	if err != nil || called {
		t.Fatalf("err=%v resolveCalled=%v", err, called)
	}
	if opts.DropTo != nil || opts.HomeDir != "" || opts.PathEnv != "" || opts.HomeUnknown {
		t.Fatalf("non-root options = %+v, want zero", opts)
	}
}

func TestOptionsForUIDRootDropsToTargetUser(t *testing.T) {
	target := Target{Username: "owner", UID: 1234, GID: 5678, HomeDir: "/home/owner", PathEnv: "/home/owner/.npm-global/bin:/usr/bin", Signal: SignalNodeDirOwner}
	opts, err := OptionsForUID(0, func() (Target, error) { return target, nil })
	if err != nil {
		t.Fatal(err)
	}
	if opts.DropTo == nil || opts.DropTo.UID != 1234 || opts.DropTo.GID != 5678 || opts.DropTo.Username != "owner" {
		t.Fatalf("root probing a different user must drop to it, got %+v", opts.DropTo)
	}
	if opts.HomeDir != target.HomeDir || opts.PathEnv != target.PathEnv {
		t.Fatalf("options = %+v", opts)
	}
}

func TestOptionsForUIDRootTargetingRootDoesNotDrop(t *testing.T) {
	opts, err := OptionsForUID(0, func() (Target, error) { return Target{UID: 0, HomeDir: "/root"}, nil })
	if err != nil || opts.DropTo != nil {
		t.Fatalf("opts=%+v err=%v", opts, err)
	}
}

func TestOptionsForUIDRootWithUnresolvedTargetRefuses(t *testing.T) {
	_, err := OptionsForUID(0, func() (Target, error) { return Target{}, errors.New("no such user") })
	if !errors.Is(err, ErrTargetUnresolved) {
		t.Fatalf("err = %v, want ErrTargetUnresolved", err)
	}
}

// On Windows the PATH is passed through untouched (exec.LookPath applies PATHEXT
// and refuses a relative match itself); elsewhere empty and relative entries are
// dropped. Runs on every OS: the selection is a pure function of its inputs.
func TestAbsolutePathEnvForWindowsKeepsPathUnchanged(t *testing.T) {
	for _, in := range []string{``, `C:\a;;rel`, `C:\a;`, `.;C:\a`} {
		if got := absolutePathEnvFor("windows", in, `C:\proc;;rel`); got != in {
			t.Errorf("windows: absolutePathEnvFor(%q) = %q, want it unchanged", in, got)
		}
	}
}

func TestAbsolutePathEnvForUnixDropsEmptyAndRelative(t *testing.T) {
	sep := string(os.PathListSeparator)
	// The goos argument only selects the policy; IsAbs still uses the host's
	// rules, so the absolute entries come from a real host temp directory (a
	// bare leading separator is not absolute on Windows).
	base := t.TempDir()
	abs1, abs2 := filepath.Join(base, "abs1"), filepath.Join(base, "abs2")
	for _, goos := range []string{"linux", "darwin"} {
		if got := absolutePathEnvFor(goos, abs1+sep+abs2, ""); got != abs1+sep+abs2 {
			t.Errorf("%s: clean list changed: %q", goos, got)
		}
		if got := absolutePathEnvFor(goos, "rel"+sep+abs1+sep+sep+"./x", ""); got != abs1 {
			t.Errorf("%s: got %q, want %q", goos, got, abs1)
		}
		if got := absolutePathEnvFor(goos, "rel", ""); got != sep {
			t.Errorf("%s: all-relative list = %q, want a separator-only list", goos, got)
		}
		if got := absolutePathEnvFor(goos, "", "rel"+sep+abs2); got != abs2 {
			t.Errorf("%s: process PATH not filtered: %q", goos, got)
		}
		if got := absolutePathEnvFor(goos, "", ""); got != "" {
			t.Errorf("%s: empty stays empty, got %q", goos, got)
		}
	}
}
