package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func fakeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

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

func TestWindowsDockerInstallDirsTrustsMachineWideAndDedupes(t *testing.T) {
	dirs := windowsDockerInstallDirs(fakeEnv(map[string]string{
		"ProgramFiles": `C:\Program Files\`,
		"ProgramW6432": `C:\PROGRAM FILES`,
		"LOCALAPPDATA": `C:\Users\u\AppData\Local`,
	}))
	want := []string{
		`C:\Program Files\Docker\Docker`,
	}
	if strings.Join(dirs, "|") != strings.Join(want, "|") {
		t.Fatalf("dirs = %q, want %q", dirs, want)
	}
}

func TestWindowsDockerInstallDirsRequiresRootedLocalDrive(t *testing.T) {
	for _, base := range []string{`\`, `/`, `\\server\share`, `Docker`, `C:relative`, `C:`} {
		t.Run(base, func(t *testing.T) {
			dirs := windowsDockerInstallDirs(fakeEnv(map[string]string{
				"ProgramFiles": base,
				"ProgramW6432": base,
			}))
			want := []string{`C:\Program Files\Docker\Docker`}
			if strings.Join(dirs, "|") != strings.Join(want, "|") {
				t.Fatalf("dirs = %q, want %q", dirs, want)
			}
		})
	}
	dirs := windowsDockerInstallDirs(fakeEnv(map[string]string{
		"ProgramFiles": "  D:/Apps/  ",
	}))
	want := []string{`D:\Apps\Docker\Docker`, `C:\Program Files\Docker\Docker`}
	if strings.Join(dirs, "|") != strings.Join(want, "|") {
		t.Fatalf("dirs = %q, want %q", dirs, want)
	}
}

func TestFindWindowsDockerCLIDirPrefersFirstExisting(t *testing.T) {
	env := fakeEnv(map[string]string{
		"ProgramFiles": `D:\Apps`,
		"LOCALAPPDATA": `C:\Users\u\AppData\Local`,
	})
	present := map[string]bool{
		`C:\Users\u\AppData\Local\Programs\DockerDesktop\resources\bin\docker.exe`: true,
		`C:\Program Files\Docker\Docker\resources\bin\docker.exe`:                  true,
	}
	exists := func(p string) bool { return present[p] }
	if got := findWindowsDockerCLIDir(env, exists); got != `C:\Program Files\Docker\Docker\resources\bin` {
		t.Fatalf("got %q", got)
	}
	if got := findWindowsDockerCLIDir(env, func(string) bool { return false }); got != "" {
		t.Fatalf("no install: got %q, want empty", got)
	}
	present[`D:\Apps\Docker\Docker\Docker Desktop.exe`] = true
	if got := findWindowsDockerDesktopExe(env, exists); got != `D:\Apps\Docker\Docker\Docker Desktop.exe` {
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
