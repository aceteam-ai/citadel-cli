package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDecidePersistenceOffer(t *testing.T) {
	const sys = "SYSTEM-CMD"
	cases := []struct {
		name      string
		goos      string
		root      bool
		tier      enrollmentTier
		installed bool
		want      persistenceOfferAction
		wantCmd   string
	}{
		{name: "mesh-only node has nothing a unit could run", goos: "linux", tier: enrollmentMesh, want: persistenceSkip},
		{name: "unenrolled", goos: "linux", tier: enrollmentUnenrolled, want: persistenceSkip},
		{name: "already installed is never re-offered", goos: "linux", tier: enrollmentPlatform, installed: true, want: persistenceSkip},
		{name: "linux user asks for the user unit", goos: "linux", tier: enrollmentPlatform, want: persistenceAskUserUnit},
		{name: "linux root prints the system command", goos: "linux", root: true, tier: enrollmentPlatform, want: persistencePrintCommand, wantCmd: sys},
		{name: "macOS user asks for the agent and names the daemon command", goos: "darwin", tier: enrollmentPlatform, want: persistenceAskUserUnit, wantCmd: sys},
		{name: "macOS root prints the daemon command", goos: "darwin", root: true, tier: enrollmentPlatform, want: persistencePrintCommand, wantCmd: sys},
		{name: "windows always prints the admin command", goos: "windows", tier: enrollmentPlatform, want: persistencePrintCommand, wantCmd: sys},
		{name: "windows admin still prints, never installs", goos: "windows", root: true, tier: enrollmentPlatform, want: persistencePrintCommand, wantCmd: sys},
		{name: "unsupported platform", goos: "plan9", tier: enrollmentPlatform, want: persistenceSkip},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decidePersistenceOffer(tc.goos, tc.root, tc.tier, tc.installed, sys)
			if got.action != tc.want || got.command != tc.wantCmd {
				t.Fatalf("got %+v, want action %q command %q", got, tc.want, tc.wantCmd)
			}
		})
	}
}

func TestSystemInstallCommandForWindowsNamesAdminTerminal(t *testing.T) {
	got := systemInstallCommandFor("windows", `C:\Tools\citadel.exe`)
	if !strings.Contains(got, `"C:\Tools\citadel.exe" service install`) || !strings.Contains(got, "Run as administrator") {
		t.Fatalf("windows command = %q", got)
	}
	if strings.Contains(got, "sudo") {
		t.Fatalf("windows command must not use sudo: %q", got)
	}
}

func TestPersistenceAnswerIsYes(t *testing.T) {
	for in, want := range map[string]bool{
		"y\n": true, "YES\n": true, " yes \n": true, "y": true,
		"\n": false, "": false, "n\n": false, "sure\n": false, "yes please\n": false,
	} {
		if got := persistenceAnswerIsYes(strings.NewReader(in)); got != want {
			t.Errorf("answer %q = %v, want %v", in, got, want)
		}
	}
}

type persistenceHarness struct {
	out       bytes.Buffer
	installed int
	waited    int
}

func newPersistenceHarness(t *testing.T, goos string, root bool, answer string) *persistenceHarness {
	t.Helper()
	h := &persistenceHarness{}
	origGOOS, origRoot, origInstalled := persistenceGOOSFn, persistenceIsRootFn, persistenceInstalledFn
	origCmd, origInstall, origWait := persistenceSystemCmdFn, persistenceInstallFn, persistenceWaitLockFn
	origIn, origOut := persistenceStdin, persistenceStdout
	t.Cleanup(func() {
		persistenceGOOSFn, persistenceIsRootFn, persistenceInstalledFn = origGOOS, origRoot, origInstalled
		persistenceSystemCmdFn, persistenceInstallFn, persistenceWaitLockFn = origCmd, origInstall, origWait
		persistenceStdin, persistenceStdout = origIn, origOut
	})
	persistenceGOOSFn = func() string { return goos }
	persistenceIsRootFn = func() bool { return root }
	persistenceInstalledFn = func() bool { return false }
	persistenceSystemCmdFn = func(string) string { return "ELEVATED-INSTALL" }
	persistenceInstallFn = func() error { h.installed++; return nil }
	persistenceWaitLockFn = func(time.Duration) bool { h.waited++; return true }
	persistenceStdin = strings.NewReader(answer)
	persistenceStdout = &h.out
	return h
}

func TestOfferBootPersistenceInstallsUserUnitOnlyOnYes(t *testing.T) {
	h := newPersistenceHarness(t, "linux", false, "y\n")
	offerBootPersistence(enrollmentPlatform)
	if h.installed != 1 || h.waited != 1 {
		t.Fatalf("installed=%d waited=%d, want 1/1; output %q", h.installed, h.waited, h.out.String())
	}
	if !strings.Contains(h.out.String(), "[y/N]") {
		t.Fatalf("offer must ask with a default of no: %q", h.out.String())
	}
}

func TestOfferBootPersistenceDefaultIsNo(t *testing.T) {
	for _, answer := range []string{"\n", "", "n\n"} {
		h := newPersistenceHarness(t, "darwin", false, answer)
		offerBootPersistence(enrollmentPlatform)
		if h.installed != 0 {
			t.Fatalf("answer %q installed a unit; the offer must never install without an explicit yes", answer)
		}
		if !strings.Contains(h.out.String(), "citadel service install") {
			t.Fatalf("declined offer must name the later command: %q", h.out.String())
		}
	}
}

func TestOfferBootPersistenceSystemScopeOnlyPrints(t *testing.T) {
	for _, tc := range []struct {
		goos string
		root bool
	}{{"linux", true}, {"darwin", true}, {"windows", false}, {"windows", true}} {
		h := newPersistenceHarness(t, tc.goos, tc.root, "y\n")
		offerBootPersistence(enrollmentPlatform)
		if h.installed != 0 {
			t.Fatalf("%s root=%v installed a system unit; it must only print the command", tc.goos, tc.root)
		}
		if !strings.Contains(h.out.String(), "ELEVATED-INSTALL") {
			t.Fatalf("%s root=%v output %q missing the elevated command", tc.goos, tc.root, h.out.String())
		}
		if strings.Contains(h.out.String(), "[y/N]") {
			t.Fatalf("%s root=%v must not prompt: %q", tc.goos, tc.root, h.out.String())
		}
	}
}

func TestOfferBootPersistenceSilentWhenNothingToOffer(t *testing.T) {
	h := newPersistenceHarness(t, "linux", false, "y\n")
	persistenceInstalledFn = func() bool { return true }
	offerBootPersistence(enrollmentPlatform)
	offerBootPersistence(enrollmentMesh)
	if h.installed != 0 || h.out.Len() != 0 {
		t.Fatalf("installed=%d output=%q, want no offer", h.installed, h.out.String())
	}
}

func TestOfferBootPersistenceReportsInstallFailure(t *testing.T) {
	h := newPersistenceHarness(t, "linux", false, "yes\n")
	persistenceInstallFn = func() error { return errors.New("competing unit") }
	offerBootPersistence(enrollmentPlatform)
	if h.waited != 0 || !strings.Contains(h.out.String(), "Could not install the service: competing unit") {
		t.Fatalf("waited=%d output=%q", h.waited, h.out.String())
	}
}
