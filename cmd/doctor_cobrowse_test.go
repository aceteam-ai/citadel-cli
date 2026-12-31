package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func fakeBrowserReadinessProbes() browserReadinessProbes {
	return browserReadinessProbes{goos: "linux", arch: "amd64", chromium: func() (string, error) { return "fixture-chrome", nil }, lookPath: func(name string) (string, error) { return name, nil }, readFile: func(path string) ([]byte, error) {
		if strings.Contains(path, "apparmor") {
			return []byte("0"), nil
		}
		return []byte("1024"), nil
	}, run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("fixture font"), nil
	}, ffmpeg: func() (string, error) { return "fixture-ffmpeg", nil }}
}

func applianceDoctorDir(t *testing.T, active bool) string {
	t.Helper()
	dir := t.TempDir()
	if active {
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("browser_appliance: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeSetupPosture(dir, t.TempDir(), "appliance"); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestApplianceDoctorReadinessRequiredOnlyWhenApplied(t *testing.T) {
	for _, active := range []bool{false, true} {
		for _, missing := range []string{"none", "browser", "Xvfb", "namespace", "egress"} {
			t.Run(strings.Join([]string{map[bool]string{true: "applied", false: "ordinary"}[active], missing}, "/"), func(t *testing.T) {
				dir := applianceDoctorDir(t, active)
				p := fakeBrowserReadinessProbes()
				switch missing {
				case "browser":
					p.chromium = func() (string, error) { return "", errors.New("missing") }
				case "Xvfb":
					p.lookPath = func(name string) (string, error) {
						if name == "Xvfb" {
							return "", errors.New("missing")
						}
						return name, nil
					}
				case "namespace":
					p.readFile = func(string) ([]byte, error) { return []byte("0"), nil }
				case "egress":
					if err := config.SavePermissions(dir, config.DefaultPermissions()); err != nil {
						t.Fatal(err)
					}
				}
				checks := cobrowseReadiness(dir, p)
				r := doctorReport{dockerHealth: platform.DockerHealth{OK: true}, doctor: healthyDoctorPayload(), browserReadiness: checks}
				wantOK := !active || missing == "none"
				if r.ok() != wantOK {
					t.Fatalf("ok=%v want %v: %+v", r.ok(), wantOK, checks)
				}
				if !wantOK && r.problem() == "unknown problem" {
					t.Fatal("missing actionable refusal")
				}
				var out bytes.Buffer
				renderDoctorReport(&out, r)
				for _, text := range []string{"CO-BROWSE READINESS", "Chromium/Chrome", "Xvfb", "host architecture", "linux/amd64", "public-only egress", "CJK fonts", "emoji fonts", "unprivileged user namespaces"} {
					if !strings.Contains(out.String(), text) {
						t.Fatalf("missing %q", text)
					}
				}
			})
		}
	}
}

func TestApplianceDoctorRefusesUnknownConfigAndRetainsPostureEvidence(t *testing.T) {
	for _, kind := range []string{"malformed", "unreadable", "missing-with-posture"} {
		t.Run(kind, func(t *testing.T) {
			dir := applianceDoctorDir(t, true)
			path := filepath.Join(dir, "config.yaml")
			switch kind {
			case "malformed":
				if err := os.WriteFile(path, []byte("[damaged:"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.Chmod(path, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				if _, err := os.ReadFile(path); err == nil {
					t.Skip("platform does not enforce POSIX read permissions")
				}
			case "missing-with-posture":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			p := fakeBrowserReadinessProbes()
			p.chromium = func() (string, error) { return "", os.ErrNotExist }
			checks := cobrowseReadiness(dir, p)
			r := doctorReport{dockerHealth: platform.DockerHealth{OK: true}, doctor: healthyDoctorPayload(), browserReadiness: checks}
			if r.ok() {
				t.Fatal("unknown configuration or known posture cannot hide missing browser")
			}
			if kind != "missing-with-posture" && (!checks[0].fatal || checks[0].status != "FAIL") {
				t.Fatalf("config read failure must be fatal: %+v", checks[0])
			}
		})
	}
}

func TestApplianceDoctorUnreadableConfigWithoutProfileIsNotFatal(t *testing.T) {
	for _, kind := range []string{"unreadable", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			if kind == "unreadable" {
				if err := os.WriteFile(path, []byte("root_worker: true\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				if _, err := os.ReadFile(path); err == nil {
					t.Skip("platform does not enforce POSIX read permissions")
				}
			} else {
				if err := os.WriteFile(path, []byte("[damaged:"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			checks := cobrowseReadiness(dir, fakeBrowserReadinessProbes())
			if checks[0].fatal || checks[0].status != "INFO" {
				t.Fatalf("a node that never applied the profile must not fail on an unreadable config: %+v", checks[0])
			}
			r := doctorReport{dockerHealth: platform.DockerHealth{OK: true}, doctor: healthyDoctorPayload(), browserReadiness: checks}
			if !r.ok() {
				t.Fatalf("doctor must pass a node that never applied the profile: %+v", checks)
			}
		})
	}
}

func TestApplianceDoctorDamagedPermissionsWithMarkerIsActive(t *testing.T) {
	for _, mode := range []string{"damaged-with-marker", "clean-without-marker"} {
		t.Run(mode, func(t *testing.T) {
			d := t.TempDir()
			if mode == "damaged-with-marker" {
				if err := os.WriteFile(filepath.Join(d, "permissions.yaml"), []byte("cobrowse_public_only: true\nsetup_posture: [damaged"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(filepath.Join(d, "permissions.yaml"), []byte("services: true\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p := fakeBrowserReadinessProbes()
			p.chromium = func() (string, error) { return "", os.ErrNotExist }
			checks := cobrowseReadiness(d, p)
			r := doctorReport{dockerHealth: platform.DockerHealth{OK: true}, doctor: healthyDoctorPayload(), browserReadiness: checks}
			wantFatal := mode == "damaged-with-marker"
			if r.ok() == wantFatal {
				t.Fatalf("ok=%v for %s: %+v", r.ok(), mode, checks)
			}
			if !wantFatal {
				return
			}
			foundChromium, foundGuard := false, false
			for _, c := range checks {
				switch c.name {
				case "Chromium/Chrome":
					foundChromium = true
					if !c.fatal || c.status != "FAIL" {
						t.Fatalf("damaged file still holding the marker must fail the browser check: %+v", c)
					}
				case "public-only egress":
					foundGuard = true
					if !c.fatal || c.status != "FAIL" {
						t.Fatalf("damaged file still holding the marker must fail the egress guard check: %+v", c)
					}
				}
			}
			if !foundChromium || !foundGuard {
				t.Fatalf("expected both checks: %+v", checks)
			}
		})
	}
}

func TestApplianceDoctorFontsAndUnknownNamespacesWarn(t *testing.T) {
	dir := applianceDoctorDir(t, true)
	p := fakeBrowserReadinessProbes()
	p.run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("missing fonts") }
	p.readFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	checks := cobrowseReadiness(dir, p)
	warnings := 0
	for _, check := range checks {
		if check.fatal {
			t.Fatalf("warnings must not be fatal: %+v", check)
		}
		if check.status == "WARN" {
			warnings++
		}
	}
	if warnings != 4 {
		t.Fatalf("need fonts, CJK, emoji and unknown namespace warnings: %+v", checks)
	}
	p = fakeBrowserReadinessProbes()
	p.readFile = func(path string) ([]byte, error) {
		if strings.Contains(path, "apparmor") {
			return []byte("1"), nil
		}
		return []byte("1024"), nil
	}
	checks = cobrowseReadiness(dir, p)
	found := false
	for _, check := range checks {
		if strings.Contains(check.detail, "AppArmor") {
			found = true
			if check.status != "WARN" || check.fatal {
				t.Fatal(check)
			}
		}
	}
	if !found {
		t.Fatal("AppArmor restriction must be explained")
	}
}

func TestApplianceDoctorNonLinuxAndProbeIsolation(t *testing.T) {
	p := fakeBrowserReadinessProbes()
	p.goos, p.arch = "darwin", "arm64"
	p.lookPath = func(name string) (string, error) {
		if name != "fc-list" {
			t.Fatal("Linux probe on another platform")
		}
		return "", os.ErrNotExist
	}
	p.readFile = func(string) ([]byte, error) { t.Fatal("Linux sysctl read on another platform"); return nil, nil }
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("Linux font probe on another platform")
		return nil, nil
	}
	checks := cobrowseReadiness(applianceDoctorDir(t, true), p)
	for _, check := range checks {
		if check.fatal {
			t.Fatal(check)
		}
	}
}

func TestApplianceDoctorNamespaceUnknownIsNotClaimedReady(t *testing.T) {
	for _, failure := range []string{"malformed", "unreadable"} {
		t.Run(failure, func(t *testing.T) {
			status, _, blocked := browserNamespaceReadiness(func(string) ([]byte, error) {
				if failure == "unreadable" {
					return nil, os.ErrPermission
				}
				return []byte("bad"), nil
			})
			if status != "WARN" || blocked {
				t.Fatalf("must report unknown, not ready or known blocked: %s %v", status, blocked)
			}
		})
	}
}

func TestApplianceDoctorNamespaceBlockOverridesUnknownOtherGate(t *testing.T) {
	paths := []string{"/proc/sys/user/max_user_namespaces", "/proc/sys/kernel/unprivileged_userns_clone"}
	for _, blockedPath := range paths {
		for _, failure := range []string{"malformed", "unreadable", "missing"} {
			t.Run(filepath.Base(blockedPath)+"/"+failure, func(t *testing.T) {
				p := fakeBrowserReadinessProbes()
				p.readFile = func(path string) ([]byte, error) {
					if path == blockedPath {
						return []byte("0"), nil
					}
					if strings.Contains(path, "apparmor") {
						return []byte("0"), nil
					}
					if failure == "unreadable" {
						return nil, os.ErrPermission
					}
					if failure == "missing" {
						return nil, os.ErrNotExist
					}
					return []byte("invalid"), nil
				}
				status, detail, blocked := browserNamespaceReadiness(p.readFile)
				if status != "WARN" || !blocked || !strings.Contains(detail, blockedPath+"=0") {
					t.Fatalf("known block must take precedence: %s %q %v", status, detail, blocked)
				}
				for _, active := range []bool{false, true} {
					checks := cobrowseReadiness(applianceDoctorDir(t, active), p)
					found := false
					for _, check := range checks {
						if check.name == "unprivileged user namespaces" {
							found = true
							if check.fatal != active || (active && check.status != "FAIL") {
								t.Fatalf("namespace readiness did not reflect appliance state: %+v", check)
							}
						}
					}
					if !found {
						t.Fatal("namespace readiness check missing")
					}
				}
			})
		}
	}
}

func TestApplianceDoctorFontProbesAreBoundedAndWarnWhenMissing(t *testing.T) {
	p := fakeBrowserReadinessProbes()
	count := 0
	p.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("font probe must have a deadline")
		}
		if name != "fc-list" || len(args) != 2 || args[1] != "family" {
			t.Fatal("unexpected command")
		}
		count++
		return []byte(""), nil
	}
	for _, check := range browserFontReadiness(p) {
		if check.status != "WARN" || check.fatal {
			t.Fatal(check)
		}
	}
	if count != 3 {
		t.Fatal(count)
	}
	p.lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	p.run = func(context.Context, string, ...string) ([]byte, error) {
		t.Fatal("ran a missing tool")
		return nil, nil
	}
	for _, check := range browserFontReadiness(p) {
		if check.status != "WARN" || check.fatal {
			t.Fatal(check)
		}
	}
}

func TestDoctorReportsFFmpegOnBothRuntimes(t *testing.T) {
	const image = "ghcr.io/aceteam-ai/browser-runtime@sha256:fixture"
	for _, tc := range []struct {
		name, goos, image, label string
		missing                  bool
		engineErr                error
		wantHost, wantImage      string
		wantText                 string
	}{
		{name: "host only", goos: "linux", wantHost: "OK", wantImage: "INFO", wantText: "fixture-ffmpeg"},
		{name: "missing on linux", goos: "linux", missing: true, wantHost: "WARN", wantImage: "INFO", wantText: "package manager"},
		{name: "missing on windows", goos: "windows", missing: true, wantHost: "WARN", wantImage: "INFO", wantText: "winget install"},
		{name: "image ships it", goos: "linux", image: image, label: "1\n", missing: true, wantHost: "WARN", wantImage: "OK", wantText: "included in the image"},
		{name: "image without label", goos: "linux", image: image, label: "\n", wantHost: "OK", wantImage: "WARN", wantText: "update Citadel"},
		{name: "image absent", goos: "linux", image: image, engineErr: errors.New("no such image"), wantHost: "OK", wantImage: "INFO", wantText: "not verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeBrowserReadinessProbes()
			p.goos, p.runtimeImage = tc.goos, tc.image
			if tc.missing {
				p.ffmpeg = func() (string, error) { return "", platform.ErrFFmpegNotFound }
			}
			p.engine = func(ctx context.Context, args ...string) ([]byte, error) {
				if tc.image == "" {
					t.Fatal("engine called without a pinned image")
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("engine probe must have a deadline")
				}
				if len(args) != 5 || args[0] != "image" || args[1] != "inspect" || args[4] != tc.image {
					t.Fatalf("doctor may only inspect the image: %v", args)
				}
				return []byte(tc.label), tc.engineErr
			}
			// An applied appliance is the strictest posture: ffmpeg must not fail it.
			checks := cobrowseReadiness(applianceDoctorDir(t, true), p)
			r := doctorReport{dockerHealth: platform.DockerHealth{OK: true}, doctor: healthyDoctorPayload(), browserReadiness: checks}
			if !r.ok() {
				t.Fatalf("ffmpeg must not affect the exit code: %s", r.problem())
			}
			got := map[string]string{}
			for _, c := range checks {
				got[c.name] = c.status
			}
			if got["ffmpeg (host)"] != tc.wantHost || got["ffmpeg (browser-runtime image)"] != tc.wantImage {
				t.Fatalf("unexpected statuses: %+v", checks)
			}
			var out bytes.Buffer
			renderDoctorReport(&out, r)
			if !strings.Contains(out.String(), tc.wantText) {
				t.Fatalf("missing %q in %s", tc.wantText, out.String())
			}
		})
	}
}
