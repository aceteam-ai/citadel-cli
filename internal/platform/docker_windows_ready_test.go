package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestResolveDockerReadyTimeout(t *testing.T) {
	cases := map[string]time.Duration{
		"":                    defaultDockerReadyTimeout,
		"abc":                 defaultDockerReadyTimeout,
		"0":                   defaultDockerReadyTimeout,
		"-5":                  defaultDockerReadyTimeout,
		" 90 ":                90 * time.Second,
		"600":                 10 * time.Minute,
		"86401":               defaultDockerReadyTimeout,
		"9223372036854775807": defaultDockerReadyTimeout,
	}
	for raw, want := range cases {
		if got := resolveDockerReadyTimeout(raw); got != want {
			t.Errorf("resolveDockerReadyTimeout(%q) = %s, want %s", raw, got, want)
		}
	}
	if defaultDockerReadyTimeout <= 60*time.Second {
		t.Errorf("default budget %s must exceed the old 60s give-up", defaultDockerReadyTimeout)
	}
}

func TestWindowsDockerInstallDirsIgnoreEnvironment(t *testing.T) {
	t.Setenv("ProgramFiles", `C:\Users\Public\Docker`)
	t.Setenv("ProgramW6432", `D:\Writable`)
	t.Setenv("LOCALAPPDATA", `C:\Users\Public`)
	dirs := windowsDockerInstallDirs()
	want := []string{`C:\Program Files\Docker\Docker`}
	if strings.Join(dirs, "|") != strings.Join(want, "|") {
		t.Fatalf("dirs = %q, want %q", dirs, want)
	}
}

func TestFindWindowsDockerExecutablesRejectsInjectedRoots(t *testing.T) {
	t.Setenv("ProgramFiles", `D:\Writable`)
	t.Setenv("ProgramW6432", `D:\Writable`)
	present := map[string]bool{
		`D:\Writable\Docker\Docker\resources\bin\docker.exe`: true,
		`D:\Writable\Docker\Docker\Docker Desktop.exe`:       true,
	}
	exists := func(p string) bool { return present[p] }
	if got := findWindowsDockerCLIDir(exists); got != "" {
		t.Fatalf("injected CLI = %q", got)
	}
	if got := findWindowsDockerDesktopExe(exists); got != "" {
		t.Fatalf("injected Desktop = %q", got)
	}
	present[`C:\Program Files\Docker\Docker\resources\bin\docker.exe`] = true
	present[`C:\Program Files\Docker\Docker\Docker Desktop.exe`] = true
	if got := findWindowsDockerCLIDir(exists); got != `C:\Program Files\Docker\Docker\resources\bin` {
		t.Fatalf("CLI = %q", got)
	}
	if got := findWindowsDockerDesktopExe(exists); got != `C:\Program Files\Docker\Docker\Docker Desktop.exe` {
		t.Fatalf("exe = %q", got)
	}
}

func TestAppendPathDir(t *testing.T) {
	bin := `C:\Program Files\Docker\Docker\resources\bin`
	if got := appendPathDir(`C:\Windows;C:\Tools`, bin, ";"); got != `C:\Windows;C:\Tools;`+bin {
		t.Fatalf("got %q", got)
	}
	already := `C:\Windows;c:\program files\docker\docker\resources\bin\`
	if got := appendPathDir(already, bin, ";"); got != already {
		t.Fatalf("duplicate added: %q", got)
	}
	if got := appendPathDir("", bin, ";"); got != bin {
		t.Fatalf("empty PATH: %q", got)
	}
}

func TestClassifyDockerInfo(t *testing.T) {
	if err := classifyDockerInfo("linux\n", nil); err != nil {
		t.Fatalf("linux engine: %v", err)
	}
	err := classifyDockerInfo("windows", nil)
	if !errors.Is(err, errDockerWrongBackend) {
		t.Fatalf("windows engine: %v", err)
	}
	err = classifyDockerInfo("warning\nerror during connect: pipe not found\n", errors.New("exit status 1"))
	if err == nil || errors.Is(err, errDockerWrongBackend) || !strings.Contains(err.Error(), "pipe not found") || strings.Contains(err.Error(), "warning") {
		t.Fatalf("not ready: %v", err)
	}
}

func TestWaitForDockerReadyEventuallyReady(t *testing.T) {
	calls := 0
	probe := func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("not yet")
		}
		return nil
	}
	if err := waitForDockerReady(context.Background(), probe, time.Second, time.Millisecond); err != nil {
		t.Fatalf("err = %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestWaitForDockerReadyTimeoutIsAnErrorWithLastDiagnostic(t *testing.T) {
	probe := func(context.Context) error { return errors.New("engine starting") }
	err := waitForDockerReady(context.Background(), probe, 30*time.Millisecond, 5*time.Millisecond)
	if err == nil {
		t.Fatal("timeout must not report ready")
	}
	if !strings.Contains(err.Error(), "engine starting") {
		t.Fatalf("missing last diagnostic: %v", err)
	}
}

func TestWaitForDockerReadyStopsOnWrongBackend(t *testing.T) {
	calls := 0
	probe := func(context.Context) error {
		calls++
		return classifyDockerInfo("windows", nil)
	}
	err := waitForDockerReady(context.Background(), probe, time.Minute, time.Millisecond)
	if !errors.Is(err, errDockerWrongBackend) || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}
